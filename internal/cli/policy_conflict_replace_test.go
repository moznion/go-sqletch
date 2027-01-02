package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"testing"

	sqlite3 "github.com/ncruces/go-sqlite3"
	"github.com/ncruces/go-sqlite3/ext/fts5"

	"github.com/moznion/go-sqletch/internal/cache"
	"github.com/moznion/go-sqletch/internal/diagnostics"
)

// secretKept runs a statement that collides with tenant 2's row (id 2,
// slug 'taken') and reports whether that row is still there.
func secretKept(t *testing.T, schema, sql string) bool {
	t.Helper()
	conn, err := sqlite3.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()
	if err := conn.Exec(schema + "INSERT INTO orders (id, tenant_id, slug) VALUES (1, 't1', 'own'), (2, 't2', 'taken');"); err != nil {
		t.Fatal(err)
	}
	_ = conn.Exec(sql) // a constraint may refuse it, which keeps the row
	stmt, _, err := conn.Prepare("SELECT count(*) FROM orders WHERE id = 2 AND tenant_id = 't2'")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = stmt.Close() }()
	if !stmt.Step() {
		t.Fatal(stmt.Err())
	}
	return stmt.ColumnInt(0) == 1
}

// A constraint with ON CONFLICT REPLACE deletes the row that a plain INSERT
// or UPDATE collides with, another tenant's included (design 14 §11.53). The
// engine judges every case: a refused statement deletes tenant 2's row, an
// accepted one, as sqletch renders it, does not.
func TestPolicy_SQLiteConstraintReplace(t *testing.T) {
	const (
		unique  = "CREATE TABLE orders (id INTEGER PRIMARY KEY, tenant_id TEXT NOT NULL, slug TEXT NOT NULL UNIQUE ON CONFLICT REPLACE);\n"
		table   = "CREATE TABLE orders (id INTEGER PRIMARY KEY, tenant_id TEXT NOT NULL, slug TEXT NOT NULL, UNIQUE (slug) ON CONFLICT REPLACE);\n"
		primary = "CREATE TABLE orders (id INTEGER PRIMARY KEY ON CONFLICT REPLACE, tenant_id TEXT NOT NULL, slug TEXT NOT NULL);\n"
		plain   = "CREATE TABLE orders (id INTEGER PRIMARY KEY, tenant_id TEXT NOT NULL, slug TEXT NOT NULL UNIQUE);\n"
		notNull = "CREATE TABLE orders (id INTEGER PRIMARY KEY, tenant_id TEXT NOT NULL, slug TEXT NOT NULL ON CONFLICT REPLACE DEFAULT 'x' UNIQUE);\n"

		insert   = "INSERT INTO orders (id, tenant_id, slug) VALUES (9, 't1', 'taken')"
		insertID = "INSERT INTO orders (id, tenant_id, slug) VALUES (2, 't1', 'new')"
		update   = "UPDATE orders SET slug = 'taken' WHERE id = 1"
	)
	or := func(sql, how string) string {
		sql = strings.Replace(sql, "INSERT INTO", "INSERT OR "+how+" INTO", 1)
		return strings.Replace(sql, "UPDATE orders", "UPDATE OR "+how+" orders", 1)
	}
	for _, tc := range []struct {
		name, schema, sql, kinds string
		optOut, refused          bool
	}{
		{name: "insert", schema: unique, sql: insert, refused: true},
		{name: "insert, form feed in the clause", schema: strings.Replace(unique, "CONFLICT REPLACE", "CONFLICT\fREPLACE", 1), sql: insert, refused: true},
		{name: "insert, U+FEFF in the clause", schema: strings.Replace(unique, "CONFLICT REPLACE", "CONFLICT \ufeffREPLACE", 1), sql: insert, refused: true},
		{name: "insert, vertical tab in the clause", schema: strings.Replace(unique, "CONFLICT REPLACE", "CONFLICT \vREPLACE", 1), sql: insert, refused: true},
		{name: "insert, table constraint", schema: table, sql: insert, refused: true},
		{name: "insert, primary key", schema: primary, sql: insertID, refused: true},
		{name: "insert select", schema: unique, sql: "INSERT INTO orders (id, tenant_id, slug) SELECT 9, 't1', 'taken'", refused: true},
		{name: "insert, compound select", schema: unique, sql: "INSERT INTO orders (id, tenant_id, slug) SELECT 9, 't1', 'taken' UNION ALL SELECT 10, 't1', 'free'", refused: true},
		{name: "insert, several rows", schema: unique, sql: insert + ", (10, 't1', 'free')", refused: true},
		{name: "insert after with", schema: unique, sql: "WITH n AS (SELECT 'taken' AS s) INSERT INTO main.ORDERS (id, tenant_id, slug) SELECT 9, 't1', n.s FROM n", refused: true},
		{name: "insert, do nothing last", schema: unique, sql: insert + " ON CONFLICT (id) DO NOTHING ON CONFLICT DO NOTHING"},
		{name: "insert or abort, another key", schema: unique, sql: or(insert, "ABORT") + " ON CONFLICT (id) DO NOTHING"},
		{name: "update", schema: unique, sql: update, refused: true},
		{name: "update from", schema: unique, sql: "UPDATE orders SET slug = f.s FROM (SELECT 'taken' AS s) AS f WHERE orders.id = 1", refused: true},
		{name: "insert, update only", schema: unique, sql: insert, kinds: "update", refused: true},
		{name: "update, delete only", schema: unique, sql: update, kinds: "delete", refused: true},
		{name: "do nothing for another key", schema: unique, sql: insert + " ON CONFLICT (id) DO NOTHING", refused: true},
		{name: "do nothing", schema: unique, sql: insert + " ON CONFLICT DO NOTHING"},
		{name: "insert or abort", schema: unique, sql: or(insert, "ABORT")},
		{name: "insert or fail", schema: unique, sql: or(insert, "FAIL")},
		{name: "insert or ignore", schema: unique, sql: or(insert, "IGNORE")},
		{name: "insert or rollback", schema: unique, sql: or(insert, "ROLLBACK")},
		{name: "update or abort", schema: unique, sql: or(update, "ABORT")},
		{name: "update or fail", schema: unique, sql: or(update, "FAIL")},
		{name: "update or ignore", schema: unique, sql: or(update, "IGNORE")},
		{name: "update or rollback", schema: unique, sql: or(update, "ROLLBACK")},
		{name: "insert, no clause", schema: plain, sql: insert},
		{name: "update, no clause", schema: plain, sql: update},
		{name: "insert, not null clause", schema: notNull, sql: insert},
		// A policy for select alone does not govern writes, and an opt-out
		// is honored: both keep the deletion.
		{name: "insert, select only", schema: unique, sql: insert, kinds: "select"},
		{name: "insert, opted out", schema: unique, sql: insert, optOut: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ungoverned := tc.optOut || tc.kinds == "select"
			if kept := secretKept(t, tc.schema, tc.sql); kept == (tc.refused || ungoverned) {
				t.Fatalf("the engine kept tenant 2's row: %v; the case shows nothing", kept)
			}
			yaml := sqliteDollarYAML + "policies:\n  - name: tenant_scope\n    tables: [orders]\n    predicate: \"{}.tenant_id = 't1'\"\n"
			if tc.kinds != "" {
				yaml += "    applies_to: [" + tc.kinds + "]\n"
			}
			head := "-- name: Write :exec\n"
			if tc.optOut {
				head += "-- @policy-optout: tenant_scope (test)\n"
			}
			cfg := writeOfflineProject(t, map[string]string{
				"sqletch.yaml": yaml, "db/schema.sql": tc.schema, "queries/q.sql": head + tc.sql + ";\n",
			})
			res, err := Run(context.Background(), cfg, ModeGenerate, RunOptions{})
			if err != nil {
				t.Fatal(err)
			}
			refused := false
			for _, d := range res.Diags {
				if d.Code == diagnostics.CodePolicyUnweavable {
					refused = true
				} else if d.Severity == diagnostics.Error {
					t.Errorf("unexpected: %+v", d)
				}
			}
			if refused != tc.refused {
				t.Fatalf("refused %v, want %v: %+v", refused, tc.refused, res.Diags)
			}
			if refused || ungoverned {
				return
			}
			checked := 0
			err = cache.NewStore(cfg.Abs(cfg.Cache.Path)).Walk(func(_ cache.OracleRef, path string) error {
				raw, err := os.ReadFile(path)
				if err != nil {
					return err
				}
				var e cache.OracleEntry
				if err := json.Unmarshal(raw, &e); err != nil {
					return err
				}
				checked++
				if !secretKept(t, tc.schema, e.RenderedSQL) {
					t.Errorf("deletes tenant 2's row: %s", e.RenderedSQL)
				}
				return nil
			})
			if err != nil || checked == 0 {
				t.Errorf("%d statements checked, %v", checked, err)
			}
		})
	}
}

// SQLite takes a user's own table for a shadow table when its name is that
// of an FTS5 table plus a suffix the module uses, here the one a contentless
// table leaves free. Its constraints act like those of any other table.
func TestPolicy_SQLiteConstraintReplace_ShadowTable(t *testing.T) {
	const schema = `CREATE VIRTUAL TABLE f USING fts5(body, content='');
CREATE TABLE f_content (id INTEGER PRIMARY KEY, tenant_id TEXT NOT NULL, slug TEXT NOT NULL UNIQUE%s);
`
	for _, tc := range []struct {
		name, clause, sql string
		refused           bool
	}{
		{"insert", " ON CONFLICT REPLACE", "INSERT INTO f_content (id, tenant_id, slug) VALUES (9, 't1', 'taken')", true},
		{"update", " ON CONFLICT REPLACE", "UPDATE f_content SET slug = 'taken' WHERE id = 1", true},
		{"insert or abort", " ON CONFLICT REPLACE", "INSERT OR ABORT INTO f_content (id, tenant_id, slug) VALUES (9, 't1', 'taken')", false},
		{"insert, no clause", "", "INSERT INTO f_content (id, tenant_id, slug) VALUES (9, 't1', 'taken')", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ddl := fmt.Sprintf(schema, tc.clause)
			conn, err := sqlite3.Open(":memory:")
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = conn.Close() }()
			if err := fts5.Register(conn); err != nil {
				t.Fatal(err)
			}
			if err := conn.Exec(ddl + "INSERT INTO f_content (id, tenant_id, slug) VALUES (1, 't1', 'own'), (2, 't2', 'taken');"); err != nil {
				t.Fatal(err)
			}
			_ = conn.Exec(tc.sql) // a constraint may refuse it, which keeps the row
			one := func(sql string) string {
				stmt, _, err := conn.Prepare(sql)
				if err != nil {
					t.Fatal(err)
				}
				defer func() { _ = stmt.Close() }()
				if !stmt.Step() {
					t.Fatal(stmt.Err())
				}
				return stmt.ColumnText(0)
			}
			if kind := one("SELECT type FROM pragma_table_list WHERE name = 'f_content'"); kind != "shadow" {
				t.Fatalf("the engine calls the table %q; the case shows nothing", kind)
			}
			if kept := one("SELECT count(*) FROM f_content WHERE id = 2 AND tenant_id = 't2'") == "1"; kept == tc.refused {
				t.Fatalf("the engine kept tenant 2's row: %v; the case shows nothing", kept)
			}
			cfg := writeOfflineProject(t, map[string]string{
				"sqletch.yaml":  sqliteDollarYAML + "policies:\n  - name: tenant_scope\n    tables: [f_content]\n    predicate: \"{}.tenant_id = 't1'\"\n",
				"db/schema.sql": ddl, "queries/q.sql": "-- name: Write :exec\n" + tc.sql + ";\n",
			})
			res, err := Run(context.Background(), cfg, ModeGenerate, RunOptions{})
			if err != nil {
				t.Fatal(err)
			}
			refused := false
			for _, d := range res.Diags {
				if d.Code == diagnostics.CodePolicyUnweavable {
					refused = true
				} else if d.Severity == diagnostics.Error {
					t.Errorf("unexpected: %+v", d)
				}
			}
			if refused != tc.refused {
				t.Errorf("refused %v, want %v: %+v", refused, tc.refused, res.Diags)
			}
		})
	}
}
