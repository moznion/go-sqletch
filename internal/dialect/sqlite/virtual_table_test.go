package sqlite

import (
	"context"
	"fmt"
	"reflect"
	"testing"

	"github.com/ncruces/go-sqlite3/ext/fts5"

	"github.com/moznion/go-sqletch/internal/cache"
)

// What a virtual table reads, and the tables it keeps its data in. Every
// statement is accepted by the engine; what the parser cannot tell is
// unknown, never empty.
func TestOracle_Snapshot_VirtualTables(t *testing.T) {
	conn := testConn(t)
	if err := fts5.Register(conn); err != nil {
		t.Fatal(err)
	}
	if err := conn.Exec(`
CREATE TABLE notes (id INTEGER PRIMARY KEY, body TEXT);
CREATE TABLE plain (body TEXT);
CREATE TABLE named (id INTEGER PRIMARY KEY, rowid TEXT, body TEXT);
CREATE TABLE generated (id INTEGER PRIMARY KEY, body TEXT, rowid TEXT AS (body));
CREATE VIEW v_notes AS SELECT n.id, n.body FROM notes AS n;
CREATE VIRTUAL TABLE own USING fts5(body, tokenize = 'porter ascii', prefix='2 3');
CREATE VIRTUAL TABLE contentless USING fts5(body, content='');
CREATE VIRTUAL TABLE ext USING fts5(body, content='NOTES', content_rowid='ID');
CREATE VIRTUAL TABLE ext_bare USING FTS5(body, CONTENT = notes);
CREATE VIRTUAL TABLE ext_dq USING "fts5"(body, content="notes", content_rowid=[id]);
CREATE VIRTUAL TABLE ext_plain USING fts5(body, content='plain');
CREATE VIRTUAL TABLE ext_named USING fts5(body, content='named', content_rowid='id');
CREATE VIRTUAL TABLE ext_named_rowid USING fts5(body, content='named');
CREATE VIRTUAL TABLE ext_generated USING fts5(body, content='generated');
CREATE VIRTUAL TABLE ext_other USING fts5(body, content='notes', content_rowid='body');
CREATE VIRTUAL TABLE ext_view USING fts5(body, content='v_notes', content_rowid='id');
CREATE VIRTUAL TABLE short USING fts5(body, c=notes);
CREATE VIRTUAL TABLE commented USING fts5(body /* x */, content='notes');
CREATE VIRTUAL TABLE absent USING fts5(body, content='nowhere');
CREATE VIRTUAL TABLE marked USING fts5(body, content=` + byteOrderMark + `notes);
CREATE VIRTUAL TABLE internal USING fts5(name, content='sqlite_schema');
CREATE VIRTUAL TABLE vocab USING fts5vocab(ext, 'row');
CREATE VIEW v_ext AS SELECT e.body FROM ext AS e;
CREATE TABLE own_x (id INTEGER PRIMARY KEY);
`); err != nil {
		t.Fatal(err)
	}
	cat, err := NewOracle(conn).Snapshot(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, reads, rowid string
		unknown            bool
	}{
		{name: "notes", reads: "[]"},
		{name: "own", reads: "[]"},
		{name: "own_content", reads: "[{main own}]"},
		{name: "own_data", reads: "[{main own}]"},
		{name: "own_x", reads: "[]"},
		{name: "contentless", reads: "[]"},
		{name: "ext", reads: "[{main notes}]", rowid: "{{main notes} [id rowid]}"},
		{name: "ext_data", reads: "[{main ext} {main notes}]"},
		{name: "ext_bare", reads: "[{main notes}]", rowid: "{{main notes} [id rowid]}"},
		{name: "ext_dq", reads: "[{main notes}]", rowid: "{{main notes} [id rowid]}"},
		{name: "ext_plain", reads: "[{main plain}]", rowid: "{{main plain} [rowid]}"},
		{name: "ext_named", reads: "[{main named}]", rowid: "{{main named} [id]}"},
		{name: "ext_named_rowid", reads: "[{main named}]"},
		{name: "ext_generated", reads: "[{main generated}]"},
		{name: "ext_other", reads: "[{main notes}]"},
		{name: "ext_view", reads: "[{main notes} {main v_notes}]"},
		{name: "short", reads: "[]", unknown: true},
		{name: "short_data", reads: "[{main short}]", unknown: true},
		{name: "commented", reads: "[]", unknown: true},
		{name: "absent", reads: "[]", unknown: true},
		{name: "marked", reads: "[]", unknown: true}, // content "\ufeffnotes"
		{name: "internal", reads: "[]", unknown: true},
		{name: "vocab", reads: "[{main ext} {main notes}]"},
		{name: "v_ext", reads: "[{main ext} {main notes}]"},
	} {
		tbl := cat.Lookup(tc.name)
		if tbl == nil {
			t.Errorf("%s is not in the catalog", tc.name)
			continue
		}
		rowid := ""
		if tbl.ContentRowid != nil {
			rowid = fmt.Sprint(*tbl.ContentRowid)
		}
		if got := fmt.Sprint(tbl.Reads); got != tc.reads || rowid != tc.rowid || tbl.ReadsUnknown != tc.unknown {
			t.Errorf("%s reads %s, rowid %q, unknown %v; want %s, %q, %v", tc.name, got, rowid, tbl.ReadsUnknown, tc.reads, tc.rowid, tc.unknown)
		}
	}
	if cat.Inheritance != (Profile{}).RelationsVersion() {
		t.Errorf("relations version %d", cat.Inheritance)
	}
}

// A table of the schema that is named like a table-valued pragma takes its
// place in a query, also in the function form when it is a virtual table.
// None changes the snapshot.
func TestOracle_Snapshot_PragmaNames(t *testing.T) {
	snapshot := func(more string) *cache.Catalog {
		t.Helper()
		conn := testConn(t)
		if err := fts5.Register(conn); err != nil {
			t.Fatal(err)
		}
		if err := conn.Exec(more + `
CREATE TABLE notes (id INTEGER PRIMARY KEY DESC, body TEXT NOT NULL DEFAULT '', rowid TEXT);
CREATE TABLE "it's" (id INTEGER PRIMARY KEY);
CREATE VIRTUAL TABLE docs USING fts5(body, content='it''s', content_rowid='id');`); err != nil {
			t.Fatal(err)
		}
		cat, err := NewOracle(conn).Snapshot(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		return cat
	}
	plain := snapshot("")
	if n := plain.Lookup("notes"); n == nil || n.Cols[0].NotNull {
		t.Fatalf("notes: %+v", n)
	}
	shadowed := snapshot(`
CREATE TABLE pragma_table_list (schema TEXT, name TEXT, type TEXT, wr INTEGER);
CREATE VIRTUAL TABLE pragma_table_xinfo USING fts5(name);
CREATE VIRTUAL TABLE pragma_table_info USING fts5(name, type, "notnull", dflt_value, pk);
CREATE VIRTUAL TABLE pragma_index_list USING fts5(origin);`)
	for _, name := range []string{"notes", "it's", "docs", "docs_data"} {
		want, got := plain.Lookup(name), shadowed.Lookup(name)
		if want == nil || got == nil {
			t.Fatalf("%s: %v, %v", name, want, got)
		}
		got.OID = want.OID // the position among the names
		if !reflect.DeepEqual(want, got) {
			t.Errorf("%s is %+v, want %+v", name, got, want)
		}
	}
}

// The engine accepts an empty table name: the snapshot holds its columns and
// its rowid like those of any other table.
func TestOracle_Snapshot_EmptyTableName(t *testing.T) {
	conn := testConn(t)
	if err := conn.Exec(`CREATE TABLE "" (id INTEGER PRIMARY KEY, body TEXT NOT NULL);
CREATE TABLE named (id INTEGER PRIMARY KEY, body TEXT NOT NULL);`); err != nil {
		t.Fatal(err)
	}
	cat, err := NewOracle(conn).Snapshot(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	empty, named := cat.Lookup(""), cat.Lookup("named")
	if empty == nil || named == nil {
		t.Fatalf("%v, %v", empty, named)
	}
	if !reflect.DeepEqual(empty.Cols, named.Cols) {
		t.Errorf("the table with the empty name has columns %+v, want %+v", empty.Cols, named.Cols)
	}
}

// Statements the engine does not store that way, or that no bundled module
// accepts, are unknown.
func TestParseVirtualTable_Unknown(t *testing.T) {
	for _, sql := range []string{
		"",
		"CREATE TABLE t (a)",
		"CREATE VIRTUAL TABLE t USING rtree(id, a, b)",
		"CREATE VIRTUAL TABLE t USING fts4(content='notes', body)",
		"CREATE VIRTUAL TABLE t USING fts5",
		"CREATE VIRTUAL TABLE t USING fts5(body, unheard_of=1)",
		"CREATE VIRTUAL TABLE t USING fts5(body, 'content'='notes')",
		"CREATE VIRTUAL TABLE t USING fts5(body, content=notes n)",
		"CREATE VIRTUAL TABLE t USING fts5(body, content=(notes))",
		"CREATE VIRTUAL TABLE t USING fts5(body content='notes')",
		"CREATE VIRTUAL TABLE t USING fts5(body, content='notes' -- x\n)",
		"CREATE VIRTUAL TABLE t USING fts5vocab(temp, docs, 'row')",
		"CREATE VIRTUAL TABLE t USING fts5vocab(docs)",
	} {
		if vt, ok := parseVirtualTable(sql); ok {
			t.Errorf("%s: accepted as %+v", sql, vt)
		}
	}
}

// A record that is absent keeps the bytes of a catalog without virtual
// tables.
func TestOracle_Snapshot_NoVirtualTableNoRecord(t *testing.T) {
	cat, err := NewOracle(testConn(t)).Snapshot(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	for _, tbl := range cat.Tables {
		if tbl.Reads != nil || tbl.ReadsUnknown || tbl.ContentRowid != (*cache.ContentRowid)(nil) {
			t.Errorf("%s carries the record: %+v", tbl.Name, tbl)
		}
	}
}
