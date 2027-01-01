package sqlite

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/ncruces/go-sqlite3/ext/fts5"

	"github.com/moznion/go-sqletch/internal/cache"
)

// The snapshot records what each view reads (cache.Table.Reads): the
// policy pass needs it to see a designated table behind a view.
func TestOracle_Snapshot_ViewReads(t *testing.T) {
	conn := testConn(t)
	if err := conn.Exec(`
CREATE TABLE seq (id INTEGER PRIMARY KEY AUTOINCREMENT);
CREATE VIEW direct AS SELECT id, tenant_id FROM AUDIT_LOGS;
CREATE VIEW via_view AS SELECT d.id FROM "direct" AS d JOIN users AS u ON u.id = d.id;
CREATE VIEW in_subquery AS SELECT u.id FROM users AS u WHERE u.id IN (SELECT a.id FROM main.audit_logs AS a);
CREATE VIEW in_table AS SELECT u.id FROM users AS u WHERE u.id IN audit_logs;
CREATE VIEW in_cte AS WITH c AS (SELECT id FROM audit_logs) SELECT c.id FROM c;
CREATE VIEW no_table AS SELECT 1 AS one;
CREATE VIEW unparsed AS SELECT u.id FROM users AS u RIGHT JOIN audit_logs AS a ON a.id = u.id;
CREATE VIEW over_unparsed AS SELECT id FROM unparsed;
CREATE VIEW sqliteX AS SELECT id, tenant_id FROM audit_logs;
CREATE VIEW over_sqlitex AS SELECT id FROM sqliteX;
CREATE TABLE SQLITE9t (id INTEGER);
CREATE VIEW over_sqlite9t AS SELECT id FROM sqlite9t;
`); err != nil {
		t.Fatal(err)
	}
	cat, err := NewOracle(conn).Snapshot(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if !cat.ViewReads {
		t.Fatal("catalog.ViewReads not set")
	}
	names := func(tbl *cache.Table) string {
		s := ""
		for _, r := range tbl.Reads {
			s += fmt.Sprintf("%s.%s ", r.Schema, r.Name)
		}
		return s
	}
	for _, tc := range []struct {
		view, reads string
		unknown     bool
	}{
		{"direct", "main.audit_logs ", false},
		{"via_view", "main.audit_logs main.direct main.users ", false},
		{"in_subquery", "main.audit_logs main.users ", false},
		{"in_table", "main.audit_logs main.users ", false},
		{"in_cte", ".c main.audit_logs ", false},
		{"no_table", "", false},
		{"unparsed", "", true},
		{"over_unparsed", "main.unparsed ", true},
		// Names that only resemble the reserved "sqlite_" prefix are
		// ordinary relations: the chain through them must not break.
		{"sqliteX", "main.audit_logs ", false},
		{"over_sqlitex", "main.audit_logs main.sqliteX ", false},
		{"over_sqlite9t", "main.SQLITE9t ", false},
	} {
		tbl := cat.Lookup(tc.view)
		if tbl == nil || !tbl.IsView {
			t.Fatalf("%s: not a view in the catalog: %+v", tc.view, tbl)
		}
		if got := names(tbl); got != tc.reads || tbl.ReadsUnknown != tc.unknown {
			t.Errorf("%s reads %q (unknown %v), want %q (unknown %v)", tc.view, got, tbl.ReadsUnknown, tc.reads, tc.unknown)
		}
	}
	if tbl := cat.Lookup("SQLITE9t"); tbl == nil || tbl.IsView {
		t.Errorf("table SQLITE9t missing from the catalog: %+v", tbl)
	}
	for _, tbl := range cat.Tables {
		if strings.HasPrefix(strings.ToLower(tbl.Name), "sqlite_") {
			t.Errorf("internal table %s in the catalog", tbl.Name)
		}
	}
	if tbl := cat.Lookup("users"); tbl.Reads != nil || tbl.ReadsUnknown {
		t.Errorf("base table carries view data: %+v", tbl)
	}
}

// A database without views keeps the catalog it had before the record
// existed.
func TestOracle_Snapshot_NoViewNoRecord(t *testing.T) {
	cat, err := NewOracle(testConn(t)).Snapshot(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if cat.ViewReads {
		t.Error("ViewReads set on a view-free catalog")
	}
}

// A name in function form is recorded where it is a relation (a virtual
// table). A table-valued function is none: a view that calls json_each
// keeps the record it has without that name.
func TestOracle_Snapshot_ViewReadsFunctionForm(t *testing.T) {
	conn := testConn(t)
	if err := fts5.Register(conn); err != nil {
		t.Fatal(err)
	}
	if err := conn.Exec(`
CREATE VIRTUAL TABLE docs USING fts5(tenant_id, body);
CREATE VIEW v_docs AS SELECT d.body FROM DOCS('x') AS d;
CREATE VIEW v_json AS SELECT u.id FROM users AS u JOIN json_each('[1]') AS j ON j.value = u.id;
CREATE VIEW v_json_only AS SELECT j.value FROM json_each('[1]') AS j;
`); err != nil {
		t.Fatal(err)
	}
	cat, err := NewOracle(conn).Snapshot(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	for view, want := range map[string]string{"v_docs": "[{main docs}]", "v_json": "[{main users}]", "v_json_only": "[]"} {
		tbl := cat.Lookup(view)
		if tbl == nil {
			t.Fatalf("%s is not in the catalog", view)
		}
		if got := fmt.Sprint(tbl.Reads); got != want || tbl.ReadsUnknown {
			t.Errorf("%s reads %s (unknown %v), want %s", view, got, tbl.ReadsUnknown, want)
		}
	}
}
