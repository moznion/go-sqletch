package cli

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	sqlite3 "github.com/ncruces/go-sqlite3"
	"github.com/ncruces/go-sqlite3/ext/fts5"

	"github.com/moznion/go-sqletch/internal/diagnostics"
)

// SQLite reads a virtual table in function form: `FROM docs(:q)` is
// `FROM docs WHERE docs MATCH :q`, and `x IN docs(:q)` the same as an
// operand. Both return every tenant's rows, and neither has a place for
// the policy's conjunct, so a designated table read that way is refused
// (design 14 §11.50).

const fts5Schema = `CREATE VIRTUAL TABLE docs USING fts5(tenant_id, body);
CREATE TABLE drafts (id INTEGER PRIMARY KEY, tenant_ref TEXT NOT NULL, body TEXT NOT NULL);
`

func fts5Project(t *testing.T, tables, query string) map[string]string {
	t.Helper()
	return map[string]string{
		"sqletch.yaml": sqliteDollarYAML + "policies:\n  - name: tenant_scope\n    tables: [" + tables + "]\n" +
			"    predicate: \"{}.tenant_id = :tenant_id\"\n    param:\n      name: tenant_id\n      type: text\n",
		"db/schema.sql": fts5Schema,
		"queries/q.sql": query,
	}
}

// fts5Rows runs sql on one draft and one document of each tenant, or
// without tenant 2's document. Every parameter is the search term that
// both documents match.
func fts5Rows(t *testing.T, sql string, tenant2 bool) []string {
	t.Helper()
	conn, err := sqlite3.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()
	if err := fts5.Register(conn); err != nil {
		t.Fatal(err)
	}
	seed := "INSERT INTO docs VALUES ('t1', 'common'); INSERT INTO drafts VALUES (1, 't1', 'common'), (2, 't2', 'common');"
	if tenant2 {
		seed += "INSERT INTO docs VALUES ('t2', 'common');"
	}
	if err := conn.Exec(fts5Schema + seed); err != nil {
		t.Fatal(err)
	}
	stmt, _, err := conn.Prepare(sql)
	if err != nil {
		t.Fatalf("the engine refuses %s: %v", sql, err)
	}
	defer func() { _ = stmt.Close() }()
	for i := 1; i <= stmt.BindCount(); i++ {
		if err := stmt.BindText(i, "common"); err != nil {
			t.Fatal(err)
		}
	}
	var rows []string
	for stmt.Step() {
		rows = append(rows, stmt.ColumnText(0))
	}
	if err := stmt.Err(); err != nil {
		t.Fatalf("step %s: %v", sql, err)
	}
	return rows
}

func TestPolicy_SQLiteTableFunctionReadRefused(t *testing.T) {
	for name, q := range map[string]string{
		"from":           "SELECT d.tenant_id FROM docs(:q) AS d LIMIT 10",
		"from qualified": "SELECT d.tenant_id FROM main.docs(:q) AS d LIMIT 10",
		"join":           "SELECT d.tenant_id FROM drafts AS r JOIN docs(:q) AS d ON d.body = r.body LIMIT 10",
		"subquery":       "SELECT r.id FROM drafts AS r WHERE r.tenant_ref IN (SELECT d.tenant_id FROM docs(:q) AS d) LIMIT 10",
		"in operand":     "SELECT r.id FROM drafts AS r WHERE (r.tenant_ref, r.body) IN docs(:q) LIMIT 10",
		"not in operand": "SELECT r.id FROM drafts AS r WHERE (r.tenant_ref, r.body) NOT IN docs(:q) LIMIT 10",
		"in qualified":   "SELECT r.id FROM drafts AS r WHERE (r.tenant_ref, r.body) IN main.docs(:q) LIMIT 10",
	} {
		t.Run(name, func(t *testing.T) {
			if slices.Equal(fts5Rows(t, q, true), fts5Rows(t, q, false)) {
				t.Fatalf("tenant 2's document does not change the answer: the case shows nothing\n%s", q)
			}
			cfg := writeOfflineProject(t, fts5Project(t, "docs", "-- name: Search :many\n-- @param q: text\n"+q+";\n"))
			res, err := Run(context.Background(), cfg, ModeGenerate, RunOptions{})
			if err != nil {
				t.Fatal(err)
			}
			if !slices.ContainsFunc(res.Diags, func(d diagnostics.Diagnostic) bool { return d.Code == diagnostics.CodePolicyUnweavable }) {
				t.Errorf("want SQLETCH125, got %+v", res.Diags)
			}
		})
	}
}

// The forms that stay accepted: MATCH on the designated table, which is
// woven, and a built-in table-valued function.
func TestPolicy_SQLiteTableFunctionNeighboursAccepted(t *testing.T) {
	for name, q := range map[string]string{
		"match":          "-- @column body: text\nSELECT d.body FROM docs AS d WHERE docs MATCH :q LIMIT 10",
		"json_each":      "SELECT r.id FROM drafts AS r WHERE r.id IN (SELECT 1 FROM json_each(:q) AS j) LIMIT 10",
		"json_each from": "SELECT r.id FROM drafts AS r, json_each(:q) AS j LIMIT 10",
	} {
		t.Run(name, func(t *testing.T) {
			cfg := writeOfflineProject(t, fts5Project(t, "docs", "-- name: Search :many\n-- @param q: text\n"+q+";\n"))
			res, err := Run(context.Background(), cfg, ModeGenerate, RunOptions{})
			if err != nil {
				t.Fatal(err)
			}
			if diagnostics.HasErrors(res.Diags) {
				t.Errorf("refused: %+v", res.Diags)
			}
			out, err := os.ReadFile(filepath.Join(cfg.Dir, "gen", "search.sql.gen.go"))
			if err != nil {
				t.Fatal(err)
			}
			if name == "match" && !strings.Contains(string(out), "(d.tenant_id = :tenant_id)") {
				t.Errorf("the MATCH form is not woven:\n%s", out)
			}
		})
	}
}
