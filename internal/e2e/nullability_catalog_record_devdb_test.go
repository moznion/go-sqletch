//go:build devdb

package e2e_test

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/moznion/go-sqletch/internal/cache"
	"github.com/moznion/go-sqletch/internal/cli"
	"github.com/moznion/go-sqletch/internal/devdb"
)

// staleNullabilityRecord describes one fact of the PostgreSQL snapshot
// that the nullability analyzer narrows from and that an older release
// read differently (design 04 §3, cache.NullabilityVersion).
type staleNullabilityRecord struct {
	serverVersion string
	dsnEnv        string // the variable naming a server of that version
	schema, query string
	genFile       string
	// age rewrites the catalog's facts to what the older release
	// recorded for the same schema.
	age func(*cache.Catalog)
	// version is the record version that release wrote (0: none).
	version int
	// current reports whether the catalog holds the fact as read now.
	current func(*cache.Catalog) bool
	// narrowed matches the generated row of the older release, widened
	// the one of this release.
	narrowed, widened *regexp.Regexp
	// missingRecord: the old fact is itself a record the catalog lacks,
	// so generate replaces the catalog also when it claims the current
	// record version.
	missingRecord bool
}

// runStaleNullabilityRecord starts from a warm committed cache whose
// catalog an older release wrote: same schema fingerprint, the old fact,
// an older record version. generate must not stay offline on it: it
// takes the snapshot again once, the generated field becomes nullable,
// and the next run reuses the new snapshot offline.
func runStaleNullabilityRecord(t *testing.T, rec staleNullabilityRecord) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	dsn, cleanup, err := devdb.AcquireDSN(ctx, devdb.Config{
		DSN:              os.Getenv(rec.dsnEnv),
		AllowDestructive: true,
		ServerVersion:    rec.serverVersion,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()

	dir := t.TempDir()
	writeFile(t, dir, "db/schema.sql", rec.schema)
	writeFile(t, dir, "queries/q.sql", rec.query)
	writeFile(t, dir, "sqletch.yaml", `version: 1
dialect: postgres
server_version: "`+rec.serverVersion+`"
database:
  dsn: `+dsn+`
schema:
  files: [db/schema.sql]
targets:
  - queries: [queries/*.sql]
    output: {package: gen, path: gen}
cache:
  path: .sqletch/cache
`)
	configPath := filepath.Join(dir, "sqletch.yaml")
	catPath := filepath.Join(dir, ".sqletch", "cache", cache.CatalogFile)
	generate := func() string {
		t.Helper()
		var out, errW bytes.Buffer
		if code := cli.Generate(ctx, configPath, false, cli.RunOptions{AllowDestructive: true}, &out, &errW); code != cli.ExitOK {
			t.Fatalf("generate: exit %d\n%s%s", code, out.String(), errW.String())
		}
		return out.String()
	}
	loadCatalog := func() *cache.Catalog {
		t.Helper()
		var cat cache.Catalog
		if err := json.Unmarshal([]byte(readFile(t, dir, ".sqletch/cache/catalog.json")), &cat); err != nil {
			t.Fatal(err)
		}
		return &cat
	}
	saveCatalog := func(cat *cache.Catalog) {
		t.Helper()
		raw, err := cache.EncodeCatalog(cat)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(catPath, raw, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	row := func(what string, want *regexp.Regexp) {
		t.Helper()
		if src := readFile(t, dir, rec.genFile); !want.MatchString(src) {
			t.Fatalf("%s: the generated row does not match %s:\n%s", what, want, src)
		}
	}

	generate()
	row("cold run", rec.widened)
	fresh := loadCatalog()
	fp := fresh.SchemaFP
	if fresh.Nullability != cache.NullabilityVersion || !rec.current(fresh) {
		t.Fatalf("the cold snapshot is not a current one:\n%s", readFile(t, dir, ".sqletch/cache/catalog.json"))
	}

	// The old fact is what makes the field non-nullable: a catalog that
	// holds it and claims the current record is trusted offline (unless
	// the old fact is a missing record).
	old := loadCatalog()
	rec.age(old)
	saveCatalog(old)
	if rec.missingRecord {
		if out := generate(); !strings.Contains(out, "offline: no") {
			t.Fatalf("a catalog that lacks the record must be replaced whatever version it claims: %s", out)
		}
		row("missing record under the current version", rec.widened)
	} else {
		if out := generate(); !strings.Contains(out, "offline: yes") {
			t.Fatalf("a catalog claiming the current record must be used offline: %s", out)
		}
		row("old fact under the current record", rec.narrowed)
	}

	// The cache of the older release: the same fingerprint, the old
	// fact, its record version, its generated code.
	old.Nullability = rec.version
	saveCatalog(old)
	if got := loadCatalog(); got.SchemaFP != fp {
		t.Fatalf("schema fingerprint moved: %s != %s", got.SchemaFP, fp)
	}
	// check does not connect and does not pass: the generated code on
	// disk is the older release's, and one error at the catalog says so.
	{
		var out, errW bytes.Buffer
		code := cli.Check(ctx, configPath, false, false, cli.RunOptions{}, &out, &errW)
		text := out.String() + errW.String()
		if code != cli.ExitDiagnostics || strings.Count(text, "SQLETCH207") != 1 ||
			!strings.Contains(text, "sqletch generate") || strings.Contains(text, "SQLETCH323") {
			t.Fatalf("check on an old catalog: exit %d, want one SQLETCH207:\n%s", code, text)
		}
	}
	if out := generate(); !strings.Contains(out, "offline: no") {
		t.Fatalf("generate must take the snapshot again on an old catalog: %s", out)
	}
	row("after the refresh", rec.widened)
	got := loadCatalog()
	if got.SchemaFP != fp || got.Nullability != cache.NullabilityVersion || !rec.current(got) {
		t.Fatalf("the refreshed catalog is not a current one:\n%s", readFile(t, dir, ".sqletch/cache/catalog.json"))
	}

	// Once: the next runs reuse the new snapshot without a database.
	if out := generate(); !strings.Contains(out, "offline: yes") || !strings.Contains(out, " 0 misses") {
		t.Fatalf("the run after the refresh must be offline with every entry a hit: %s", out)
	}
	row("offline run after the refresh", rec.widened)
	var out, errW bytes.Buffer
	if code := cli.Check(ctx, configPath, false, false, cli.RunOptions{}, &out, &errW); code != cli.ExitOK ||
		!strings.Contains(out.String(), "offline: yes") {
		t.Fatalf("check after the refresh: exit %d\n%s%s", code, out.String(), errW.String())
	}
}

// A committed catalog written before the snapshot read unvalidated
// not-null constraints says not_null for such a column (PostgreSQL 18
// sets attnotnull), under the same schema fingerprint.
func TestPostgres18NotValidNotNull_OldCatalogIsRefreshed(t *testing.T) {
	column := func(cat *cache.Catalog) *cache.Column {
		tbl := cat.Lookup("nv")
		if tbl == nil || tbl.Col("c") == nil {
			t.Fatalf("no column nv.c in the catalog: %+v", cat)
		}
		return tbl.Col("c")
	}
	runStaleNullabilityRecord(t, staleNullabilityRecord{
		serverVersion: "18",
		dsnEnv:        "SQLETCH_TEST_PG18_DSN",
		schema: "CREATE TABLE nv (id bigint PRIMARY KEY, c text, d text NOT NULL);\n" +
			"ALTER TABLE nv ADD CONSTRAINT nv_c_nn NOT NULL c NOT VALID;\n",
		query:    "-- name: NotValid :many\nSELECT nv.id, nv.c, nv.d FROM nv;\n",
		genFile:  "gen/not_valid.sql.gen.go",
		age:      func(cat *cache.Catalog) { column(cat).NotNull = true },
		version:  0,
		current:  func(cat *cache.Catalog) bool { return !column(cat).NotNull },
		narrowed: regexp.MustCompile(`ID\s+int64\n\s+C\s+string\n\s+D\s+string`),
		widened:  regexp.MustCompile(`ID\s+int64\n\s+C\s+optional\.Option\[string\]\n\s+D\s+string`),
	})
}

// A committed catalog written before the snapshot recorded the user
// functions that carry a trusted builtin's name (version 1 of the
// record) has no shadowed_builtins for a schema that defines one, under
// the same schema fingerprint.
func TestNullabilityBuiltinOverload_OldCatalogIsRefreshed(t *testing.T) {
	runStaleNullabilityRecord(t, staleNullabilityRecord{
		serverVersion: "16",
		dsnEnv:        "SQLETCH_TEST_DSN",
		schema: "CREATE TABLE orgs (id bigint PRIMARY KEY);\n" +
			"CREATE FUNCTION count(bigint) RETURNS bigint LANGUAGE sql AS 'SELECT NULL::bigint';\n",
		query:    "-- name: UserCount :many\nSELECT count(o.id) AS n FROM orgs AS o GROUP BY o.id;\n",
		genFile:  "gen/user_count.sql.gen.go",
		age:      func(cat *cache.Catalog) { cat.ShadowedBuiltins = nil },
		version:  1,
		current:  func(cat *cache.Catalog) bool { return cat.ShadowsBuiltin("count") },
		narrowed: regexp.MustCompile(`\bN\s+int64\n`),
		widened:  regexp.MustCompile(`\bN\s+optional\.Option\[int64\]\n`),
	})
}

// A committed catalog written before the snapshot recorded inheritance
// (no inherits, no inheritance version) says nothing of a foreign
// partition, under the same schema fingerprint. Such a catalog also
// predates the nullability record, so generate takes the snapshot again
// without any policy declared; and the analyzer does not narrow from a
// catalog without the inheritance record whatever version it claims.
func TestNullabilityForeignPartition_OldCatalogIsRefreshed(t *testing.T) {
	fp := cache.RelName{Schema: "public", Name: "fp"}
	runStaleNullabilityRecord(t, staleNullabilityRecord{
		serverVersion: "16",
		dsnEnv:        "SQLETCH_TEST_DSN",
		schema: `CREATE EXTENSION IF NOT EXISTS file_fdw;
DROP SERVER IF EXISTS fp_files CASCADE;
CREATE SERVER fp_files FOREIGN DATA WRAPPER file_fdw;
CREATE TABLE fp (id bigint NOT NULL, k int NOT NULL) PARTITION BY LIST (k);
CREATE TABLE fp_local PARTITION OF fp FOR VALUES IN (1);
CREATE FOREIGN TABLE fp_remote PARTITION OF fp FOR VALUES IN (2)
  SERVER fp_files OPTIONS (program 'echo ,2', format 'csv');
`,
		query:   "-- name: ForeignPart :many\nSELECT p.id FROM fp AS p;\n",
		genFile: "gen/foreign_part.sql.gen.go",
		age:     func(cat *cache.Catalog) { cat.Inherits, cat.Inheritance = nil, 0 },
		version: 0,
		current: func(cat *cache.Catalog) bool {
			return cat.Inheritance == cache.InheritanceVersion && cat.ForeignDescendants()[fp]
		},
		narrowed:      regexp.MustCompile(`\bID\s+int64\n`),
		widened:       regexp.MustCompile(`\bID\s+optional\.Option\[int64\]\n`),
		missingRecord: true,
	})
}

// A committed catalog of record version 2 does not name the foreign
// tables: an unqualified name that is a foreign table on the search path
// was taken for the table of that name in another schema.
func TestNullabilityForeignTableName_OldCatalogIsRefreshed(t *testing.T) {
	runStaleNullabilityRecord(t, staleNullabilityRecord{
		serverVersion: "16",
		dsnEnv:        "SQLETCH_TEST_DSN",
		schema: `CREATE EXTENSION IF NOT EXISTS file_fdw;
DROP SERVER IF EXISTS fp_files CASCADE;
CREATE SERVER fp_files FOREIGN DATA WRAPPER file_fdw;
DROP SCHEMA IF EXISTS aux CASCADE;
CREATE SCHEMA aux;
CREATE TABLE aux.ft (id bigint NOT NULL, k int NOT NULL);
CREATE FOREIGN TABLE ft (id bigint NOT NULL, k int NOT NULL)
  SERVER fp_files OPTIONS (program 'echo ,2', format 'csv');
`,
		query:   "-- name: ForeignName :many\nSELECT max(f.id) AS m, f.k FROM ft AS f GROUP BY f.k;\n",
		genFile: "gen/foreign_name.sql.gen.go",
		age:     func(cat *cache.Catalog) { cat.ForeignTables = nil },
		version: 2,
		current: func(cat *cache.Catalog) bool {
			return len(cat.ForeignTables) == 1 && cat.ForeignTables[0] == cache.RelName{Schema: "public", Name: "ft"}
		},
		narrowed: regexp.MustCompile(`\bM\s+int64\n`),
		widened:  regexp.MustCompile(`\bM\s+optional\.Option\[int64\]\n`),
	})
}
