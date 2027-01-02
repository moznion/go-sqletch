package cli

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/moznion/go-sqletch/internal/cache"
	"github.com/moznion/go-sqletch/internal/config"
	"github.com/moznion/go-sqletch/internal/diagnostics"
	"github.com/moznion/go-sqletch/internal/dialect"
	"github.com/moznion/go-sqletch/internal/dialect/mysql"
	"github.com/moznion/go-sqletch/internal/dialect/postgres"
	"github.com/moznion/go-sqletch/internal/dialect/sqlite"
)

// languageServerDiags is everything the editor's checker reports.
func languageServerDiags(t *testing.T, cfg config.Config) []diagnostics.Diagnostic {
	t.Helper()
	ws, err := NewOfflineChecker(cfg).Check(nil)
	if err != nil {
		t.Fatal(err)
	}
	var all []diagnostics.Diagnostic
	for _, ds := range ws.Diags {
		all = append(all, ds...)
	}
	return all
}

func editCatalog(t *testing.T, cfg config.Config, edit func(*cache.Catalog)) {
	t.Helper()
	path := filepath.Join(cfg.Abs(cfg.Cache.Path), cache.CatalogFile)
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var cat cache.Catalog
	if err := json.Unmarshal(raw, &cat); err != nil {
		t.Fatal(err)
	}
	edit(&cat)
	b, err := cache.EncodeCatalog(&cat)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, b, 0o644); err != nil {
		t.Fatal(err)
	}
}

// A release whose snapshot left out the members of MERGE tables (MySQL) or
// the relations without columns (PostgreSQL) wrote a catalog in which
// nothing shows what is missing. Its version does: with a policy, check and
// the language server refuse it offline and generate connects; without one
// nothing reads the record and the cache stays warm (design 14 §17.3).
//
// No server runs here: nothing listens on port 1, so a run that connects
// fails.
func TestPolicy_OldRelationsRecord(t *testing.T) {
	const pol = "policies:\n  - name: tenant_scope\n    tables: [secrets]\n    predicate: \"{}.tenant_id = :tenant_id\"\n    param:\n      name: tenant_id\n      type: bigint\n"
	for _, d := range []struct {
		name, dsnComment, dsn string
		profile               dialect.LexerProfile
		hasPolicy             bool // the example declares policies
	}{
		{"mysql", "  # dsn: user@tcp(h)/db", "  dsn: u:p@tcp(127.0.0.1:1)/db\n", mysql.Profile{}, false},
		{"postgres", "  # dsn: postgres://", "  dsn: postgres://u:p@127.0.0.1:1/db?connect_timeout=1\n", postgres.Profile{}, true},
	} {
		current := dialect.RelationsVersion(d.profile)
		for _, tc := range []struct {
			name    string
			version int
			policy  bool
			stale   bool
		}{
			{"old, policy", current - 1, true, true},
			// The example's own policy stays in the PostgreSQL case.
			{"old, no policy", current - 1, false, d.hasPolicy},
			{"current, policy", current, true, false},
		} {
			t.Run(d.name+"/"+tc.name, func(t *testing.T) {
				dir := copyExample(t, filepath.Join("..", "..", "examples", d.name))
				path := filepath.Join(dir, "sqletch.yaml")
				raw, err := os.ReadFile(path)
				if err != nil {
					t.Fatal(err)
				}
				y := string(raw)
				if !strings.Contains(y, d.dsnComment) {
					t.Fatalf("no %q in the example's config", d.dsnComment)
				}
				y = strings.Replace(y, d.dsnComment, d.dsn+d.dsnComment, 1)
				if tc.policy && !d.hasPolicy {
					y += pol
				}
				if err := os.WriteFile(path, []byte(y), 0o644); err != nil {
					t.Fatal(err)
				}
				cfg, diags := config.Load(path)
				if diagnostics.HasErrors(diags) {
					t.Fatalf("config: %+v", diags)
				}
				editCatalog(t, cfg, func(cat *cache.Catalog) {
					cat.Inheritance = tc.version
					cat.Tables = append(cat.Tables, cache.Table{Schema: cat.Tables[0].Schema, Name: "secrets", OID: 999,
						Cols: []cache.Column{{Name: "tenant_id", Att: 1, TypeOID: 20, TypeName: "bigint", NotNull: true}}})
				})
				refusals := func(ds []diagnostics.Diagnostic) (n int) {
					for _, x := range ds {
						if x.Code == diagnostics.CodePolicyViewRead && strings.Contains(x.Message, "older sqletch") {
							n++
						} else if diagnostics.HasErrors([]diagnostics.Diagnostic{x}) {
							t.Errorf("unexpected: %+v", x)
						}
					}
					return n
				}
				check, err := Run(context.Background(), cfg, ModeCheck, RunOptions{})
				if err != nil {
					t.Fatalf("check connected: %v", err)
				}
				if n := refusals(check.Diags); !check.Offline || (n > 0) != tc.stale {
					t.Errorf("check: offline %v, %d refusals, want stale=%v", check.Offline, n, tc.stale)
				}
				if n := refusals(languageServerDiags(t, cfg)); (n > 0) != tc.stale {
					t.Errorf("language server: %d refusals, want stale=%v", n, tc.stale)
				}
				gen, err := Run(context.Background(), cfg, ModeGenerate, RunOptions{AllowDestructive: true})
				if connected := err != nil || !gen.Offline; connected != tc.stale {
					t.Errorf("generate connected=%v (err %v), want %v", connected, err, tc.stale)
				}
			})
		}
	}
}

// Releases before the relations record left every table and view whose name
// starts with "sqlite" out of the catalog, so a read through such a view
// was taken for a read of nothing known.
func TestPolicy_SQLiteOldRelationsRecord(t *testing.T) {
	const query = "-- name: Drafts :many\nSELECT v.body FROM sqliteDrafts AS v LIMIT 5;\n"
	files := fts5Project(t, "drafts", query)
	policed := files["sqletch.yaml"]
	files["sqletch.yaml"] = sqliteDollarYAML
	files["db/schema.sql"] += "CREATE VIEW sqliteDrafts AS SELECT r.body FROM drafts AS r;\n"
	cfg := writeOfflineProject(t, files)
	run := func(mode Mode) *Result {
		t.Helper()
		res, err := Run(context.Background(), cfg, mode, RunOptions{})
		if err != nil {
			t.Fatal(err)
		}
		return res
	}
	if res := run(ModeGenerate); diagnostics.HasErrors(res.Diags) {
		t.Fatalf("generate without a policy: %+v", res.Diags)
	}
	editCatalog(t, cfg, func(cat *cache.Catalog) {
		if cat.Inheritance != (sqlite.Profile{}).RelationsVersion() {
			t.Errorf("the snapshot states relations version %d", cat.Inheritance)
		}
		cat.Inheritance, cat.ViewReads, cat.ViewReadsVersion = 0, false, 0
		kept := cat.Tables[:0]
		for _, tbl := range cat.Tables {
			if tbl.Name != "sqliteDrafts" {
				kept = append(kept, tbl)
			}
		}
		cat.Tables = kept
	})
	if res := run(ModeGenerate); !res.Offline || diagnostics.HasErrors(res.Diags) {
		t.Fatalf("generate without a policy on the old catalog: offline %v, %+v", res.Offline, res.Diags)
	}
	path := filepath.Join(cfg.Dir, "sqletch.yaml")
	if err := os.WriteFile(path, []byte(policed), 0o644); err != nil {
		t.Fatal(err)
	}
	var diags []diagnostics.Diagnostic
	if cfg, diags = config.Load(path); diagnostics.HasErrors(diags) {
		t.Fatalf("config: %+v", diags)
	}
	says := func(who, text string, ds []diagnostics.Diagnostic) {
		t.Helper()
		for _, d := range ds {
			if d.Code == diagnostics.CodePolicyViewRead && strings.Contains(d.Message, text) {
				return
			}
		}
		t.Errorf("%s: want SQLETCH134 with %q, got %+v", who, text, ds)
	}
	check := run(ModeCheck)
	if !check.Offline {
		t.Error("check connected")
	}
	says("check", "older sqletch", check.Diags)
	says("language server", "older sqletch", languageServerDiags(t, cfg))
	gen := run(ModeGenerate)
	if gen.Offline {
		t.Error("generate used the old catalog")
	}
	says("generate", `view "sqliteDrafts", which reads`, gen.Diags)
}
