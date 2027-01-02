package cli

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ncruces/go-sqlite3"
	"github.com/ncruces/go-sqlite3/ext/fts5"

	"github.com/moznion/go-sqletch/internal/config"
	"github.com/moznion/go-sqletch/internal/diagnostics"
)

// A temp relation hides a table or a table function of the same name,
// and the snapshot shows neither: a policy saw a read of users or of
// json_each where the engine returns every tenant's orders.
func TestRun_SQLiteTempSchemaRefused(t *testing.T) {
	const tables = `CREATE TABLE users (id INTEGER PRIMARY KEY, status TEXT NOT NULL);
CREATE TABLE orders (id INTEGER PRIMARY KEY, tenant_id INTEGER NOT NULL, secret TEXT NOT NULL);
`
	const rows = "INSERT INTO orders VALUES (1, 1, 'own'), (2, 2, 'other tenant');\n"
	for _, tc := range []struct{ name, stmt, fill, query string }{
		{"view over a designated table",
			"CREATE TEMP VIEW users AS SELECT id, secret AS status FROM orders;\n", "",
			"SELECT u.status FROM users AS u ORDER BY u.id"},
		{"virtual table in place of a table function",
			"CREATE VIRTUAL TABLE temp.json_each USING fts5(value);\n", "INSERT INTO temp.json_each (value) SELECT secret FROM orders;\n",
			"-- @column value: text\nSELECT j.value FROM json_each('own OR tenant') AS j"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// The engine: the query returns tenant 2's row.
			conn, err := sqlite3.Open(":memory:")
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = conn.Close() }()
			if err := fts5.Register(conn); err != nil {
				t.Fatal(err)
			}
			if err := conn.Exec(tables + rows + tc.stmt + tc.fill); err != nil {
				t.Fatal(err)
			}
			stmt, _, err := conn.Prepare(tc.query)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = stmt.Close() }()
			var got []string
			for stmt.Step() {
				got = append(got, stmt.ColumnText(0))
			}
			if !strings.Contains(strings.Join(got, ","), "other tenant") {
				t.Fatalf("the query returns %q (%v): nothing to refuse", got, stmt.Err())
			}

			dir := t.TempDir()
			cfgPath := writeSQLiteProject(t, dir, "3", "dev.sqlite3")
			write := func(name, text string) {
				t.Helper()
				if err := os.WriteFile(filepath.Join(dir, name), []byte(text), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			write("db/schema.sql", tables+tc.stmt)
			write("queries/q.sql", "-- name: Q :many\n"+tc.query+";\n")
			yaml, err := os.ReadFile(cfgPath)
			if err != nil {
				t.Fatal(err)
			}
			write("sqletch.yaml", string(yaml)+`policies:
  - name: tenant
    tables: [orders]
    predicate: "{}.tenant_id = :tenant_id"
    param: { name: tenant_id, type: integer }
`)
			cfg, diags := config.Load(cfgPath)
			if diagnostics.HasErrors(diags) {
				t.Fatalf("config: %v", diags)
			}
			res, err := Run(context.Background(), cfg, ModeGenerate, RunOptions{AllowDestructive: true})
			if err != nil {
				t.Fatal(err)
			}
			d := findCode(res.Diags, diagnostics.CodeSQLiteFileAccess)
			if d == nil {
				t.Fatalf("want %s, got %v", diagnostics.CodeSQLiteFileAccess, res.Diags)
			}
			if filepath.Base(d.Span.File) != "schema.sql" || d.Span.Start != len(tables) {
				t.Errorf("span %+v, want the statement in schema.sql", d.Span)
			}
			var out, analyzed bytes.Buffer
			PrintDiags(&out, res, false)
			if code := explainAnalyze(context.Background(), cfg, nil, 1, true, &bytes.Buffer{}, &analyzed); code != ExitDiagnostics {
				t.Errorf("explain --analyze: exit %d", code)
			}
			for _, text := range []string{out.String(), analyzed.String()} {
				if !strings.Contains(text, "schema.sql:3:1: error[SQLETCH322]") || !strings.Contains(text, strings.TrimSpace(tc.stmt)) {
					t.Errorf("the report does not show the statement:\n%s", text)
				}
			}
			if !strings.Contains(d.Message, "created in the temp schema") || !strings.Contains(d.Hint, "main") {
				t.Errorf("%s\n%s", d.Message, d.Hint)
			}
		})
	}
}
