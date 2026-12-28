package cli

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"testing"

	"github.com/moznion/go-sqletch/internal/cache"
	"github.com/moznion/go-sqletch/internal/config"
	"github.com/moznion/go-sqletch/internal/diagnostics"
	"github.com/moznion/go-sqletch/internal/dialect"
	"github.com/moznion/go-sqletch/internal/template"
)

const relationsSchema = "CREATE TABLE orders (id bigint NOT NULL, tenant_id bigint NOT NULL);\n" +
	"CREATE TABLE notes (id bigint NOT NULL);\n"

const relationsQuery = "-- name: ListNotes :many\nSELECT n.id FROM notes AS n WHERE n.id > 0;\n"

// relationsYAML is a PostgreSQL project; with policies, one designates
// orders.
func relationsYAML(policies bool) string {
	y := `version: 1
dialect: postgres
server_version: "16"
schema:
  files: [db/schema.sql]
targets:
  - queries: [queries/*.sql]
    output:
      package: gen
      path: gen
`
	if policies {
		y += `policies:
  - name: tenant_scope
    tables: [orders]
    predicate: "{}.tenant_id = :tenant_id"
    param:
      name: tenant_id
      type: bigint
`
	}
	return y
}

func writeRelationsProject(tb testing.TB, policies bool, query string) config.Config {
	tb.Helper()
	dir := tb.TempDir()
	for name, content := range map[string]string{
		"sqletch.yaml":      relationsYAML(policies),
		"db/schema.sql":     relationsSchema,
		"queries/notes.sql": query,
	} {
		path := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			tb.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			tb.Fatal(err)
		}
	}
	cfg, diags := config.Load(filepath.Join(dir, "sqletch.yaml"))
	if len(diags) > 0 {
		tb.Fatalf("config: %+v", diags)
	}
	return cfg
}

// relationsCatalog is the snapshot of relationsSchema plus what the
// schema file does not show: chain tables that each inherit from the one
// before, and the parents of notes.
func relationsCatalog(chain int, notesParents ...string) *cache.Catalog {
	pub := func(name string) cache.RelName { return cache.RelName{Schema: "public", Name: name} }
	id := cache.Column{Name: "id", Att: 1, TypeOID: 20, TypeName: "int8", NotNull: true}
	cat := &cache.Catalog{Tables: []cache.Table{
		{Schema: "public", Name: "orders", OID: 101, Cols: []cache.Column{id,
			{Name: "tenant_id", Att: 2, TypeOID: 20, TypeName: "int8", NotNull: true}}},
		{Schema: "public", Name: "notes", OID: 102, Cols: []cache.Column{id}},
	}}
	direct := map[cache.RelName][]cache.RelName{}
	for _, p := range notesParents {
		direct[pub("notes")] = append(direct[pub("notes")], pub(p))
	}
	for i := range chain {
		name := fmt.Sprintf("c%03d", i)
		cat.Tables = append(cat.Tables, cache.Table{Schema: "public", Name: name, OID: uint32(1000 + i), Cols: []cache.Column{id}})
		if i > 0 {
			direct[pub(name)] = []cache.RelName{pub(fmt.Sprintf("c%03d", i-1))}
		}
	}
	cat.SetInherits(direct)
	return cat
}

var dollarParam = regexp.MustCompile(`\$\d+`)

// commitRelationsCache writes cat and, when it has none yet, the oracle
// entries of the project's query, the way a generate run commits them,
// without a database.
func commitRelationsCache(tb testing.TB, cfg config.Config, cat *cache.Catalog) {
	tb.Helper()
	fp := cache.Fingerprint(cfg.Dialect, cfg.ServerVersion, []cache.SchemaFile{{Path: "db/schema.sql", Content: []byte(relationsSchema)}})
	store := cache.NewStore(cfg.Abs(cfg.Cache.Path))
	cat.SchemaFP = fp
	if err := store.SaveCatalog(cat); err != nil {
		tb.Fatal(err)
	}
	drv := driverFor(cfg)
	pols, polDiags := compilePolicies(drv, cfg)
	if len(polDiags) > 0 {
		tb.Fatalf("policies: %+v", polDiags)
	}
	path := cfg.Abs("queries/notes.sql")
	src, err := os.ReadFile(path)
	if err != nil {
		tb.Fatal(err)
	}
	file, diags := template.NewScanner(drv.profile).ScanFile(path, src)
	if diagnostics.HasErrors(diags) || len(file.Queries) != 1 {
		tb.Fatalf("template: %+v", diags)
	}
	_, rs, diags, err := scanChecks(drv, pols, file.Queries[0], 0, false)
	if err != nil || diagnostics.HasErrors(diags) {
		tb.Fatalf("scan: %v %+v", err, diags)
	}
	resolution, _ := cfg.ResolveTargets()
	for _, r := range rs {
		desc := dialect.Desc{Columns: []dialect.ColumnDesc{
			{Name: "id", Type: dialect.TypeRef{OID: 20, Name: "int8"}, SrcRel: 102, SrcAtt: 1},
		}}
		seen := map[string]bool{}
		for _, p := range dollarParam.FindAllString(r.SQL, -1) {
			if !seen[p] {
				seen[p] = true
				desc.Params = append(desc.Params, dialect.TypeRef{OID: 20, Name: "int8"})
			}
		}
		ref := oracleRef(resolution.Targets[0].Slug(), file.Queries[0].Name, r)
		if err := store.SaveOracle(ref, dialect.EntryFromDesc(fp, r.SQL, desc)); err != nil {
			tb.Fatal(err)
		}
	}
}

// BenchmarkOfflineCheckRelations is one editor keystroke against a warm
// cache whose snapshot holds an inheritance chain of 200 tables: the
// buffer changes, the snapshot does not.
func BenchmarkOfflineCheckRelations(b *testing.B) {
	for _, bc := range []struct {
		name     string
		policies bool
	}{{"policies", true}, {"no-policies", false}} {
		b.Run(bc.name, func(b *testing.B) {
			cfg := writeRelationsProject(b, bc.policies, relationsQuery)
			commitRelationsCache(b, cfg, relationsCatalog(200))
			path := cfg.Abs("queries/notes.sql")
			c := NewOfflineChecker(cfg)
			b.ReportAllocs()
			for i := 0; b.Loop(); i++ {
				// A comment above the header changes the buffer (so no memo
				// serves it) and no rendering (so the committed entries
				// still answer).
				edited := []byte("-- edit " + strconv.Itoa(i) + "\n" + relationsQuery)
				res, err := c.Check(map[string][]byte{path: edited})
				if err != nil {
					b.Fatal(err)
				}
				if len(res.Diags[path]) != 0 {
					b.Fatalf("diagnostics: %+v", res.Diags[path])
				}
			}
			// The edited buffer must still hit the committed entries, or
			// the catalog-dependent pass was skipped and nothing was
			// measured.
			if got := c.catMemo.rel.Computed(); got != bc.policies {
				b.Fatalf("relations computed = %t, want %t", got, bc.policies)
			}
		})
	}
}
