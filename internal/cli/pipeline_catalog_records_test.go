package cli

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/moznion/go-sqletch/internal/cache"
	"github.com/moznion/go-sqletch/internal/config"
	"github.com/moznion/go-sqletch/internal/diagnostics"
	"github.com/moznion/go-sqletch/internal/dialect"
	"github.com/moznion/go-sqletch/internal/dialect/mysql"
	"github.com/moznion/go-sqletch/internal/dialect/postgres"
	"github.com/moznion/go-sqletch/internal/dialect/sqlite"
	"github.com/moznion/go-sqletch/internal/policy"
)

// secondViewReads is a dialect under its second rules for what a view
// reads (dialect.ViewReadsRecord).
type secondViewReads struct{ postgres.Profile }

func (secondViewReads) ViewReadsVersion() int { return 2 }

// A committed catalog that lacks a record the policy checks read is
// treated as missing, so that a run on a warm cache connects and takes
// the snapshot again. Without policies the catalog is used as it is.
func TestCatalogPredatesPolicyRecords(t *testing.T) {
	pols := []policy.Policy{{Name: "tenant", Tables: []string{"orders"}, Predicate: "{}.tenant_id = 1"}}
	plain := []cache.Table{{Schema: "public", Name: "orders", OID: 1}}
	withView := append([]cache.Table{{Schema: "public", Name: "v", OID: 2, IsView: true}}, plain...)
	for _, tc := range []struct {
		name string
		prof dialect.LexerProfile
		pols []policy.Policy
		cat  cache.Catalog
		want bool
	}{
		{"postgres without the inheritance record", postgres.Profile{}, pols, cache.Catalog{Tables: plain}, true},
		{"postgres with it", postgres.Profile{}, pols, cache.Catalog{Inheritance: cache.InheritanceVersion, Tables: plain}, false},
		{"postgres without policies", postgres.Profile{}, nil, cache.Catalog{Tables: plain}, false},
		{"postgres, views without their reads", postgres.Profile{}, pols, cache.Catalog{Inheritance: cache.InheritanceVersion, Tables: withView}, true},
		{"postgres, views with their reads", postgres.Profile{}, pols, cache.Catalog{Inheritance: cache.InheritanceVersion, ViewReads: true, Tables: withView}, false},
		{"postgres with an older one", postgres.Profile{}, pols, cache.Catalog{Inheritance: cache.InheritanceVersion - 1, Tables: plain}, true},
		{"mysql without the relations record", mysql.Profile{}, pols, cache.Catalog{Tables: plain}, true},
		{"mysql with it", mysql.Profile{}, pols, cache.Catalog{Inheritance: mysql.Profile{}.RelationsVersion(), Tables: plain}, false},
		{"mysql with the record from before AUTO_INCREMENT", mysql.Profile{}, pols, cache.Catalog{Inheritance: 1, Tables: plain}, true},
		{"mysql without policies", mysql.Profile{}, nil, cache.Catalog{Tables: plain}, false},
		{"sqlite without the relations record", sqlite.Profile{}, pols, cache.Catalog{Tables: plain}, true},
		{"sqlite with it", sqlite.Profile{}, pols, cache.Catalog{Inheritance: sqlite.Profile{}.RelationsVersion(), Tables: plain}, false},
		{"sqlite without policies", sqlite.Profile{}, nil, cache.Catalog{Tables: plain}, false},
		{"mysql, views without their reads", mysql.Profile{}, pols, cache.Catalog{Inheritance: mysql.Profile{}.RelationsVersion(), Tables: withView}, true},
		{"views with their reads of an older version", secondViewReads{postgres.Profile{}}, pols, cache.Catalog{Inheritance: cache.InheritanceVersion, ViewReads: true, Tables: withView}, true},
		{"the same without policies", secondViewReads{postgres.Profile{}}, nil, cache.Catalog{Inheritance: cache.InheritanceVersion, ViewReads: true, Tables: withView}, false},
		{"views with their reads of the current version", secondViewReads{postgres.Profile{}}, pols, cache.Catalog{Inheritance: cache.InheritanceVersion, ViewReads: true, ViewReadsVersion: 2, Tables: withView}, false},
		{"an older version and no view", secondViewReads{postgres.Profile{}}, pols, cache.Catalog{Inheritance: cache.InheritanceVersion, Tables: plain}, false},
		{"sqlite, views without their reads, no policies", sqlite.Profile{}, nil, cache.Catalog{Tables: withView}, false},
	} {
		if got := catalogPredatesPolicyRecords(tc.prof, len(tc.pols) > 0, &tc.cat); got != tc.want {
			t.Errorf("%s: got %v, want %v", tc.name, got, tc.want)
		}
	}
}

// A committed PostgreSQL catalog taken under an older nullability record
// (design 04 §3) is treated as missing by generate, with or without
// policies. MySQL and SQLite catalogs carry no such record.
func TestCatalogPredatesNullabilityRecord(t *testing.T) {
	plain := []cache.Table{{Schema: "public", Name: "orders", OID: 1}}
	for _, tc := range []struct {
		name string
		prof dialect.LexerProfile
		cat  cache.Catalog
		want bool
	}{
		{"postgres without the record", postgres.Profile{}, cache.Catalog{Inheritance: cache.InheritanceVersion, Tables: plain}, true},
		{"postgres from before the inheritance record", postgres.Profile{}, cache.Catalog{Tables: plain}, true},
		{"postgres with an older record", postgres.Profile{}, cache.Catalog{Nullability: cache.NullabilityVersion - 1, Tables: plain}, true},
		{"postgres with the record from before shadowed builtins", postgres.Profile{}, cache.Catalog{Nullability: 1, Tables: plain}, true},
		{"postgres with the current records", postgres.Profile{}, cache.Catalog{Nullability: cache.NullabilityVersion, Inheritance: cache.InheritanceVersion, Tables: plain}, false},
		{"postgres with the current nullability record and no inheritance record", postgres.Profile{}, cache.Catalog{Nullability: cache.NullabilityVersion, Tables: plain}, true},
		{"postgres with an older relations record, which says what the analyzer reads", postgres.Profile{}, cache.Catalog{Nullability: cache.NullabilityVersion, Inheritance: 1, Tables: plain}, false},
		{"postgres with the record from before foreign tables", postgres.Profile{}, cache.Catalog{Nullability: 2, Inheritance: cache.InheritanceVersion, Tables: plain}, true},
		{"mysql has no record", mysql.Profile{}, cache.Catalog{Tables: plain}, false},
		{"sqlite has no record", sqlite.Profile{}, cache.Catalog{Tables: plain}, false},
	} {
		if got := catalogPredatesNullabilityRecord(tc.prof, &tc.cat); got != tc.want {
			t.Errorf("%s: got %v, want %v", tc.name, got, tc.want)
		}
	}
}

// The committed PostgreSQL example cache carries the current record, so
// generate stays offline on it. Without the record, check still runs
// offline on the committed entries (it writes no code and must not start
// to need a database), and generate leaves the offline path to take the
// snapshot again: here it fails to reach the unreachable database.
func TestRun_CatalogWithoutNullabilityRecord(t *testing.T) {
	dir := copyExample(t, filepath.Join("..", "..", "examples", "postgres"))
	path := filepath.Join(dir, "sqletch.yaml")
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	const dsnLine = "  # dsn: postgres://"
	if !strings.Contains(string(raw), dsnLine) {
		t.Fatalf("examples/postgres/sqletch.yaml has no %q line; update this test", dsnLine)
	}
	// Nothing listens on port 1: a run that connects fails.
	y := strings.Replace(string(raw), dsnLine, "  dsn: postgres://u:p@127.0.0.1:1/db?connect_timeout=2\n"+dsnLine, 1)
	if err := os.WriteFile(path, []byte(y), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg, diags := config.Load(path)
	if diagnostics.HasErrors(diags) {
		t.Fatalf("config: %v", diags)
	}
	run := func(mode Mode) (*Result, error) {
		return Run(context.Background(), cfg, mode, RunOptions{AllowDestructive: true})
	}
	offline := func(what string, mode Mode) {
		t.Helper()
		res, err := run(mode)
		if err != nil {
			t.Fatalf("%s: %v", what, err)
		}
		if !res.Offline || res.OracleMiss != 0 || diagnostics.HasErrors(res.Diags) {
			t.Fatalf("%s: offline=%v misses=%d diags=%v", what, res.Offline, res.OracleMiss, res.Diags)
		}
	}
	offline("generate on the committed cache", ModeGenerate)

	catPath := filepath.Join(cfg.Abs(cfg.Cache.Path), cache.CatalogFile)
	cat, err := os.ReadFile(catPath)
	if err != nil {
		t.Fatal(err)
	}
	stripped := regexp.MustCompile(`\s*"nullability": ?\d+,`).ReplaceAll(cat, nil)
	if string(stripped) == string(cat) {
		t.Fatalf("the committed catalog has no nullability record:\n%.300s", cat)
	}
	if err := os.WriteFile(catPath, stripped, 0o644); err != nil {
		t.Fatal(err)
	}
	// check reports the catalog once, at the catalog file, without a
	// connection (the unreachable database would be an error) and
	// without judging the generated files.
	res, err := run(ModeCheck)
	if err != nil {
		t.Fatalf("check connected on a catalog without the record: %v", err)
	}
	staleCatalogOnly(t, "check", res.Diags, catPath, 0)

	// So does the language server's checker.
	ws, err := NewOfflineChecker(cfg).Check(nil)
	if err != nil {
		t.Fatal(err)
	}
	var all []diagnostics.Diagnostic
	for _, ds := range ws.Diags {
		for _, d := range ds {
			if d.Severity == diagnostics.Error {
				all = append(all, d)
			}
		}
	}
	staleCatalogOnly(t, "offline checker", all, catPath, 0)

	// A catalog of record version 1 (before the shadowed-builtins
	// lookup) is as old as one without a record.
	v1 := regexp.MustCompile(`"nullability": ?\d+,`).ReplaceAll(cat, []byte(`"nullability": 1,`))
	if err := os.WriteFile(catPath, v1, 0o644); err != nil {
		t.Fatal(err)
	}
	res, err = run(ModeCheck)
	if err != nil {
		t.Fatalf("check connected on a catalog of record version 1: %v", err)
	}
	staleCatalogOnly(t, "check, version 1", res.Diags, catPath, 1)
	if err := os.WriteFile(catPath, stripped, 0o644); err != nil {
		t.Fatal(err)
	}

	// A catalog that states the current nullability record and no
	// inheritance record: the analyzer narrows nothing from it, so the
	// bytes check computes differ from the committed files although
	// generate writes the same files after its refresh. One SQLETCH207,
	// no SQLETCH323, and generate does not stay offline on it.
	noInherit := regexp.MustCompile(`\s*"inheritance": ?\d+,`).ReplaceAll(cat, nil)
	if string(noInherit) == string(cat) {
		t.Fatalf("the committed catalog has no inheritance record:\n%.300s", cat)
	}
	if err := os.WriteFile(catPath, noInherit, 0o644); err != nil {
		t.Fatal(err)
	}
	res, err = run(ModeCheck)
	if err != nil {
		t.Fatalf("check connected on a catalog without the inheritance record: %v", err)
	}
	if len(res.Diags) != 1 || res.Diags[0].Code != diagnostics.CodeCatalogStale || res.Diags[0].Span.File != catPath ||
		!strings.Contains(res.Diags[0].Message, "inheritance record") {
		t.Fatalf("check on a catalog without the inheritance record: want one SQLETCH207 naming it, got %+v", res.Diags)
	}
	if res, err := run(ModeGenerate); err == nil && (res.Offline || !diagnostics.HasErrors(res.Diags)) {
		t.Fatalf("generate stayed offline on a catalog without the inheritance record: %+v", res)
	}
	if err := os.WriteFile(catPath, stripped, 0o644); err != nil {
		t.Fatal(err)
	}

	res, err = run(ModeGenerate)
	if err == nil && res.Offline {
		t.Fatal("generate stayed offline on a catalog without the nullability record")
	}
	if err == nil && !diagnostics.HasErrors(res.Diags) {
		t.Fatalf("generate reached a database that does not exist: %+v", res)
	}
}

// staleCatalogOnly requires diags to be exactly one SQLETCH207 at the
// catalog file whose hint names generate.
func staleCatalogOnly(t *testing.T, what string, diags []diagnostics.Diagnostic, catPath string, version int) {
	t.Helper()
	if len(diags) != 1 || diags[0].Code != diagnostics.CodeCatalogStale || diags[0].Severity != diagnostics.Error {
		t.Fatalf("%s: want exactly one SQLETCH207 error, got %+v", what, diags)
	}
	d := diags[0]
	if d.Span.File != catPath || !strings.Contains(d.Hint, "sqletch generate") ||
		!strings.Contains(d.Message, fmt.Sprintf("nullability record version %d,", version)) {
		t.Fatalf("%s: SQLETCH207 at %q, message %q, hint %q", what, d.Span.File, d.Message, d.Hint)
	}
}

// SQLETCH205 for a catalog that differs only in the version of its
// nullability record names both versions (manual 06).
func TestCatalogDifference_NullabilityRecordVersion(t *testing.T) {
	tables := []cache.Table{{Schema: "public", Name: "t", OID: 1, Cols: []cache.Column{{Name: "c", Att: 1, NotNull: true}}}}
	committed := &cache.Catalog{SchemaFP: "fp", Tables: tables}
	live := &cache.Catalog{SchemaFP: "fp", Nullability: cache.NullabilityVersion, Tables: tables}
	got := catalogDifference(committed, live)
	for _, want := range []string{"nullability record version 0", fmt.Sprintf("version %d", cache.NullabilityVersion)} {
		if !strings.Contains(got, want) {
			t.Errorf("difference %q does not name %q", got, want)
		}
	}
	// The version comes first: a column that also differs is a symptom.
	nullable := []cache.Table{{Schema: "public", Name: "t", OID: 1, Cols: []cache.Column{{Name: "c", Att: 1}}}}
	live.Tables = nullable
	if got := catalogDifference(committed, live); !strings.Contains(got, "nullability record version 0") {
		t.Errorf("difference %q names the column before the record version", got)
	}
	live.Nullability = 0
	if got := catalogDifference(committed, live); !strings.Contains(got, "column t.c differs") {
		t.Errorf("with equal versions the column is the difference: %q", got)
	}
}

// A catalog without views states no version of the view record, so the
// first view added to a schema, or the last one dropped, differs in that
// version too: SQLETCH205 names the view. With views on both sides the
// version says the snapshot rules changed.
func TestCatalogDifference_ViewRecordVersion(t *testing.T) {
	catalog := func(version int, view bool) *cache.Catalog {
		c := &cache.Catalog{SchemaFP: "fp", Inheritance: 1, Tables: []cache.Table{{Schema: "app", Name: "t", OID: 1}}}
		if view {
			c.Tables = append(c.Tables, cache.Table{Schema: "app", Name: "v", OID: 2, IsView: true})
			c.ViewReads, c.ViewReadsVersion = true, version
		}
		return c
	}
	for _, tc := range []struct {
		name            string
		committed, live *cache.Catalog
		want            string
	}{
		{"first view", catalog(0, false), catalog(2, true), "the database has relation app.v, the cache does not"},
		{"last view", catalog(2, true), catalog(0, false), "the cache lists relation app.v, the database does not"},
		{"older rules", catalog(0, true), catalog(2, true), "view reads record version 1"},
	} {
		if got := catalogDifference(tc.committed, tc.live); !strings.Contains(got, tc.want) {
			t.Errorf("%s: difference %q does not say %q", tc.name, got, tc.want)
		}
	}
}
