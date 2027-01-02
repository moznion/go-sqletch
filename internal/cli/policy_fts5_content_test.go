package cli

import (
	"context"
	"encoding/json"
	"os"
	"slices"
	"strings"
	"testing"

	sqlite3 "github.com/ncruces/go-sqlite3"
	"github.com/ncruces/go-sqlite3/ext/fts5"

	"github.com/moznion/go-sqletch/internal/cache"
	"github.com/moznion/go-sqletch/internal/diagnostics"
)

const contentSchema = `CREATE TABLE notes (id INTEGER PRIMARY KEY, tenant_id TEXT NOT NULL, body TEXT NOT NULL, peer INTEGER NOT NULL);
CREATE TABLE tags (note_id INTEGER NOT NULL, label TEXT NOT NULL);
CREATE VIRTUAL TABLE docs USING fts5(body, content='notes', content_rowid='id');
CREATE VIRTUAL TABLE terms USING fts5vocab('docs', 'row');
CREATE VIRTUAL TABLE short USING fts5(body, c=notes);
CREATE VIEW v_docs AS SELECT d.body FROM docs AS d;
`

// contentRows runs sql on notes of two tenants, or of tenant 1 alone. Each
// note names a note of the other tenant as its peer.
func contentRows(t *testing.T, sql string, tenant2 bool) []string {
	t.Helper()
	conn, err := sqlite3.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()
	if err := fts5.Register(conn); err != nil {
		t.Fatal(err)
	}
	seed := "INSERT INTO notes VALUES (1, 't1', 'common own', 2), (3, 't1', 'common third', 4); INSERT INTO tags VALUES (1, 'x'), (2, 'x'), (4, 'y');"
	if tenant2 {
		seed += "INSERT INTO notes VALUES (2, 't2', 'common secret', 1), (4, 't2', 'common other', 3);"
	}
	seed += "INSERT INTO docs(docs) VALUES ('rebuild'); INSERT INTO short(short) VALUES ('rebuild');"
	if err := conn.Exec(contentSchema + seed); err != nil {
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
		var row []string
		for i := range stmt.ColumnCount() {
			row = append(row, stmt.ColumnText(i))
		}
		rows = append(rows, strings.Join(row, "|"))
	}
	if err := stmt.Err(); err != nil {
		t.Fatalf("step %s: %v", sql, err)
	}
	slices.Sort(rows)
	return rows
}

// A table or a column can take a name of the rowid: an FTS5 table has a
// hidden column of its own name, so in one named rowid the word is the
// command column. The join exception then shows nothing. Names of the rowid
// other than rowid are never accepted for the FTS5 table. Nor does a table
// that takes the name of a table-valued pragma change what the snapshot
// reads.
func TestPolicy_SQLiteFTS5RowidNames(t *testing.T) {
	const notes = "CREATE TABLE notes (id INTEGER PRIMARY KEY, tenant_id TEXT NOT NULL, body TEXT NOT NULL);\n"
	for _, tc := range []struct {
		name, schema, query string
		refused             bool
	}{
		{"table rowid", notes + "CREATE VIRTUAL TABLE \"rowid\" USING fts5(body, content='notes', content_rowid='id');",
			"SELECT n.id FROM \"rowid\" AS d JOIN notes AS n ON n.id = d.rowid LIMIT 9", true},
		{"table RowID", notes + "CREATE VIRTUAL TABLE \"RowID\" USING fts5(body, content='notes', content_rowid='id');",
			"SELECT n.id FROM \"RowID\" AS d JOIN notes AS n ON n.id = d.rowid LIMIT 9", true},
		{"table rowid by _rowid_", notes + "CREATE VIRTUAL TABLE \"rowid\" USING fts5(body, content='notes', content_rowid='id');",
			"SELECT n.id FROM \"rowid\" AS d JOIN notes AS n ON n.id = d._rowid_ LIMIT 9", true},
		{"table _rowid_", notes + "CREATE VIRTUAL TABLE _rowid_ USING fts5(body, content='notes', content_rowid='id');",
			"SELECT n.id FROM _rowid_ AS d JOIN notes AS n ON n.id = d._rowid_ LIMIT 9", true},
		{"table oid", notes + "CREATE VIRTUAL TABLE oid USING fts5(body, content='notes', content_rowid='id');",
			"SELECT n.id FROM oid AS d JOIN notes AS n ON n.id = d.oid LIMIT 9", true},
		{"table oid by rowid", notes + "CREATE VIRTUAL TABLE oid USING fts5(body, content='notes', content_rowid='id');",
			"SELECT n.id FROM oid AS d JOIN notes AS n ON n.id = d.rowid LIMIT 9", false},
		{"column oid", notes + "CREATE VIRTUAL TABLE docs USING fts5(oid, body, content='notes', content_rowid='id');",
			"SELECT n.id FROM docs AS d JOIN notes AS n ON n.id = d.oid LIMIT 9", true},
		{"column _rowid_", notes + "CREATE VIRTUAL TABLE docs USING fts5(_rowid_, body, content='notes', content_rowid='id');",
			"SELECT n.id FROM docs AS d JOIN notes AS n ON n.id = d._rowid_ LIMIT 9", true},
		{"content column rowid", "CREATE TABLE notes (id INTEGER PRIMARY KEY, tenant_id TEXT NOT NULL, body TEXT NOT NULL, rowid INTEGER NOT NULL);\n" +
			"CREATE VIRTUAL TABLE docs USING fts5(body, content='notes', content_rowid='id');",
			"SELECT n.id FROM docs AS d JOIN notes AS n ON n.rowid = d.rowid LIMIT 9", true},
		{"content column oid", "CREATE TABLE notes (id INTEGER PRIMARY KEY, tenant_id TEXT NOT NULL, body TEXT NOT NULL, oid INTEGER NOT NULL);\n" +
			"CREATE VIRTUAL TABLE docs USING fts5(body, content='notes', content_rowid='id');",
			"SELECT n.id FROM docs AS d JOIN notes AS n ON n.oid = d.rowid LIMIT 9", true},
		{"content column _rowid_", "CREATE TABLE notes (id INTEGER PRIMARY KEY, tenant_id TEXT NOT NULL, body TEXT NOT NULL, _rowid_ INTEGER NOT NULL);\n" +
			"CREATE VIRTUAL TABLE docs USING fts5(body, content='notes', content_rowid='id');",
			"SELECT n.id FROM docs AS d JOIN notes AS n ON n._rowid_ = d.rowid LIMIT 9", true},
		{"content_rowid is that column", "CREATE TABLE notes (id INTEGER PRIMARY KEY, tenant_id TEXT NOT NULL, body TEXT NOT NULL, rowid INTEGER NOT NULL);\n" +
			"CREATE VIRTUAL TABLE docs USING fts5(body, content='notes');",
			"SELECT n.id FROM docs AS d JOIN notes AS n ON n.id = d.rowid LIMIT 9", true},
		{"content key oid", "CREATE TABLE notes (oid INTEGER PRIMARY KEY, tenant_id TEXT NOT NULL, body TEXT NOT NULL);\n" +
			"CREATE VIRTUAL TABLE docs USING fts5(body, content='notes', content_rowid='oid');",
			"SELECT n.oid FROM docs AS d JOIN notes AS n ON n.oid = d.rowid LIMIT 9", false},
		{"table pragma_table_list", notes + "CREATE TABLE pragma_table_list (schema TEXT, name TEXT, type TEXT, wr INTEGER);\n" +
			"CREATE VIRTUAL TABLE docs USING fts5(body, content='notes', content_rowid='id');",
			"-- @column body: text\nSELECT d.body FROM docs AS d LIMIT 9", true},
		{"table pragma_table_xinfo", "CREATE TABLE notes (id INTEGER PRIMARY KEY, tenant_id TEXT NOT NULL, body TEXT NOT NULL, rowid INTEGER NOT NULL);\n" +
			"CREATE VIRTUAL TABLE pragma_table_xinfo USING fts5(name);\n" +
			"CREATE VIRTUAL TABLE docs USING fts5(body, content='notes', content_rowid='id');",
			"SELECT n.id FROM docs AS d JOIN notes AS n ON n.rowid = d.rowid LIMIT 9", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := writeOfflineProject(t, map[string]string{
				"sqletch.yaml": sqliteDollarYAML + "policies:\n  - name: tenant_scope\n    tables: [notes]\n" +
					"    predicate: \"{}.tenant_id = 't1'\"\n",
				"db/schema.sql": tc.schema,
				"queries/q.sql": "-- name: Search :many\n" + tc.query + ";\n",
			})
			res, err := Run(context.Background(), cfg, ModeGenerate, RunOptions{})
			if err != nil {
				t.Fatal(err)
			}
			refused := slices.ContainsFunc(res.Diags, func(d diagnostics.Diagnostic) bool { return d.Code == diagnostics.CodePolicyViewRead })
			if refused != tc.refused || !refused && diagnostics.HasErrors(res.Diags) {
				t.Errorf("refused %v, want %v: %+v", refused, tc.refused, res.Diags)
			}
		})
	}
}

// What the exception must not accept, shown by the engine: with an FTS5
// table named rowid, d.rowid is not the document's rowid, and the equality
// with it returns other tenants' documents.
func TestSQLite_FTS5TableNamedRowid(t *testing.T) {
	conn, err := sqlite3.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()
	if err := fts5.Register(conn); err != nil {
		t.Fatal(err)
	}
	if err := conn.Exec(`CREATE TABLE notes (id INTEGER PRIMARY KEY, tenant TEXT, body TEXT);
CREATE VIRTUAL TABLE rowid USING fts5(body, content='notes', content_rowid='id');
INSERT INTO notes VALUES (1, 't1', 'own'), (2, 't2', 'secret');
`); err != nil {
		t.Fatal(err)
	}
	stmt, _, err := conn.Prepare("SELECT d.body FROM rowid AS d CROSS JOIN notes AS n ON n.id = d.rowid WHERE n.tenant = 't1'")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = stmt.Close() }()
	var rows []string
	for stmt.Step() {
		rows = append(rows, stmt.ColumnText(0))
	}
	if err := stmt.Err(); err != nil || !slices.Contains(rows, "secret") {
		t.Errorf("tenant t1's join returns %q (%v): the case shows nothing", rows, err)
	}
}

// An FTS5 table with external content returns the rows of its content
// table (design 14 §11.28). The engine judges both answers: a refused query
// gives tenant 1 something that depends on tenant 2's notes, and every
// statement of an accepted query, as sqletch renders it, does not.
func TestPolicy_SQLiteFTS5Content(t *testing.T) {
	const col = "-- @column body: text\n"
	for _, tc := range []struct {
		name, query string
		refused     bool
		// harmless: refused although this data shows no difference.
		harmless bool
	}{
		{name: "alone", query: col + "SELECT d.body FROM docs AS d WHERE docs MATCH :q LIMIT 9", refused: true},
		{name: "through a view", query: col + "SELECT v.body FROM v_docs AS v LIMIT 9", refused: true},
		{name: "its index", query: "SELECT x.sz AS n FROM docs_docsize AS x LIMIT 9", refused: true},
		{name: "its terms", query: "-- @column term: text\nSELECT x.term FROM terms AS x LIMIT 9", refused: true},
		{name: "abbreviated option", query: col + "SELECT d.body FROM short AS d LIMIT 9", refused: true},
		{name: "subquery", query: "SELECT t.label FROM tags AS t WHERE t.note_id IN (SELECT d.rowid FROM docs AS d WHERE d.body MATCH :q) LIMIT 9", refused: true},

		{name: "joined by the key", query: col + "SELECT n.id, d.body FROM docs AS d JOIN notes AS n ON n.id = d.rowid WHERE d.body MATCH :q LIMIT 9"},
		{name: "joined, other order", query: col + "SELECT n.id, d.body FROM notes AS n JOIN docs AS d ON d.rowid = n.id AND d.body MATCH :q LIMIT 9"},
		{name: "joined by rowid", query: col + "SELECT n.id, docs.body FROM docs JOIN notes AS n ON (docs.ROWID = n.rowid) WHERE docs MATCH :q LIMIT 9"},
		{name: "joined in WHERE", query: col + "SELECT n.id, d.body FROM docs AS d, notes AS n WHERE d.body MATCH :q AND n.id = d.rowid LIMIT 9"},
		{name: "joined with a third table", query: col + "SELECT t.label, d.body FROM docs AS d JOIN notes AS n ON n.id = d.rowid JOIN tags AS t ON t.note_id = n.id LIMIT 9"},
		{name: "optional search", query: "SELECT n.id FROM notes AS n\n@if-present(q)\nJOIN docs AS d ON d.rowid = n.id AND d.body MATCH :q\n@endif\nLIMIT 9"},

		{name: "joined by another column", query: col + "SELECT n.id, d.body FROM docs AS d JOIN notes AS n ON n.peer = d.rowid LIMIT 9", refused: true},
		{name: "joined by an expression", query: col + "SELECT n.id, d.body FROM docs AS d JOIN notes AS n ON n.id + 1 = d.rowid LIMIT 9", refused: true},
		{name: "joined under OR", query: col + "SELECT n.id, d.body FROM docs AS d JOIN notes AS n ON n.id = d.rowid OR d.body MATCH :q LIMIT 9", refused: true},
		{name: "joined under NOT", query: col + "SELECT n.id, d.body FROM docs AS d JOIN notes AS n ON NOT n.id = d.rowid LIMIT 9", refused: true},
		{name: "equality as an operand", query: col + "SELECT n.id, d.body FROM docs AS d JOIN notes AS n ON n.id = d.rowid = 0 LIMIT 9", refused: true},
		{name: "equality tested", query: col + "SELECT n.id, d.body FROM docs AS d JOIN notes AS n ON n.id = d.rowid IS NOT TRUE LIMIT 9", refused: true},
		{name: "equality after BETWEEN", query: col + "SELECT n.id, d.body FROM docs AS d JOIN notes AS n ON 0 BETWEEN 0 AND n.id = d.rowid LIMIT 9", refused: true, harmless: true},
		{name: "outer join", query: col + "SELECT n.id, d.body FROM docs AS d LEFT JOIN tags AS t ON t.note_id = d.rowid JOIN notes AS n ON n.id = d.rowid LIMIT 9", refused: true, harmless: true},
		{name: "a second read", query: col + "SELECT n.id, d.body FROM docs AS d JOIN notes AS n ON n.id = d.rowid JOIN docs AS e ON e.rowid = n.peer LIMIT 9", refused: true},
		{name: "a second read in a subquery", query: "SELECT n.id FROM docs AS d JOIN notes AS n ON n.id = d.rowid WHERE n.peer IN (SELECT e.rowid FROM docs AS e) LIMIT 9", refused: true},
		{name: "optional equality", query: col + "SELECT n.id, d.body FROM docs AS d JOIN notes AS n ON n.id > 0 WHERE d.body MATCH 'common'\n@when(strict = true)\nAND n.id = d.rowid\n@end\nLIMIT 9", refused: true, harmless: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if sql := strings.ReplaceAll(tc.query, ":q", "?"); tc.refused && !tc.harmless && slices.Equal(contentRows(t, sql, true), contentRows(t, sql, false)) {
				t.Fatalf("tenant 2's notes do not change the answer: the case shows nothing\n%s", sql)
			}
			hint := ""
			if strings.Contains(tc.query, ":q") {
				hint = "-- @param q: text\n"
			}
			cfg := writeOfflineProject(t, map[string]string{
				"sqletch.yaml": sqliteDollarYAML + "policies:\n  - name: tenant_scope\n    tables: [notes]\n" +
					"    predicate: \"{}.tenant_id = 't1'\"\n",
				"db/schema.sql": contentSchema,
				"queries/q.sql": "-- name: Search :many\n" + hint + tc.query + ";\n",
			})
			res, err := Run(context.Background(), cfg, ModeGenerate, RunOptions{})
			if err != nil {
				t.Fatal(err)
			}
			refused := false
			for _, d := range res.Diags {
				switch {
				case d.Code == diagnostics.CodePolicyViewRead || d.Code == diagnostics.CodePolicyUnweavable:
					refused = true
				case d.Severity == diagnostics.Error:
					t.Errorf("unexpected: %+v", d)
				}
			}
			if refused != tc.refused {
				t.Fatalf("refused %v, want %v: %+v", refused, tc.refused, res.Diags)
			}
			if refused {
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
				with, without := contentRows(t, e.RenderedSQL, true), contentRows(t, e.RenderedSQL, false)
				if !slices.Equal(with, without) || len(with) == 0 {
					t.Errorf("tenant 2's notes change the answer, or there is none: %q, %q\n%s", with, without, e.RenderedSQL)
				}
				return nil
			})
			if err != nil || checked == 0 {
				t.Errorf("%d statements checked, %v", checked, err)
			}
		})
	}
}
