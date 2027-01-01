package sqlite

import (
	"strings"
	"testing"

	"github.com/ncruces/go-sqlite3"
	"github.com/ncruces/go-sqlite3/ext/fts5"
)

// A schema script creates nothing in the temp schema, however the
// statement says so: such a relation hides a table or function of the
// same name from every query, and the snapshot does not show it.
func TestGuardExec_TempRefused(t *testing.T) {
	const setup = "CREATE TABLE m (a INTEGER); CREATE TABLE n (a INTEGER);\n"
	for _, stmt := range []string{
		"CREATE TEMP TABLE x (a)",
		"create temporary table x (a)",
		"CREATE TEMP TABLE x AS SELECT 1 AS a",
		"CREATE TEMP TABLE IF NOT EXISTS m (a)",
		"CREATE TABLE temp.m (a)",
		`CREATE TABLE "TeMp".m (a)`,
		"CREATE TABLE [temp].m AS SELECT 1 AS a",
		"CREATE TEMP VIEW n AS SELECT a FROM m",
		"CREATE VIEW temp.n AS SELECT a FROM m",
		"CREATE VIEW `temp`.n AS SELECT a FROM m",
		"CREATE TEMP TRIGGER x AFTER INSERT ON m BEGIN SELECT 1; END",
		"CREATE TRIGGER temp.x AFTER INSERT ON m BEGIN SELECT 1; END",
		"CREATE VIRTUAL TABLE temp.json_each USING fts5(a)",
		"CREATE /* a */ VIEW temp /* b */ . -- c\n n AS SELECT a FROM m",
		"CREATE VIRTUAL TABLE 'temp'.json_each USING fts5(a)",
	} {
		t.Run(stmt, func(t *testing.T) {
			g := tempGuard(t)
			err := g.Exec(setup + stmt + ";\nCREATE TABLE later (a);")
			r, ok := err.(*FileAccessError)
			if !ok || !r.Temp {
				t.Fatalf("Exec = %v, want the temp refusal", err)
			}
			if r.Pos != len(setup) {
				t.Errorf("Pos = %d, want %d", r.Pos, len(setup))
			}
			if !strings.Contains(r.Error(), "temp") || strings.Contains(r.Error(), "filesystem") {
				t.Errorf("message: %s", r.Error())
			}
			if n := countRows(t, g.conn, "SELECT count(*) FROM sqlite_master WHERE name = 'later'"); n != 0 {
				t.Error("the script went on after the refusal")
			}
			// The authorizer refuses the statement before it runs. SQLite
			// reports the trigger as one of main, so that one is found
			// afterwards.
			left := countRows(t, g.conn, "SELECT count(*) FROM sqlite_temp_master")
			if ran := strings.HasPrefix(stmt, "CREATE TRIGGER temp."); (left > 0) != ran {
				t.Errorf("%d rows in the temp schema", left)
			}
		})
	}
}

// No statement moves a relation into temp, and none that only touches
// main is refused, a table named temp included.
func TestGuardExec_MainStaysAllowed(t *testing.T) {
	g := tempGuard(t)
	if err := g.Exec(`CREATE TABLE m (a INTEGER PRIMARY KEY AUTOINCREMENT, b TEXT UNIQUE);
CREATE INDEX i ON m (b);
CREATE VIEW v AS SELECT a FROM m;
CREATE TRIGGER tr AFTER INSERT ON m BEGIN SELECT 1; END;
CREATE TRIGGER main.tr2 AFTER INSERT ON m BEGIN SELECT 1; END;
CREATE VIRTUAL TABLE f USING fts5(a);
CREATE TABLE temp (id INTEGER);
CREATE TABLE main.temporary (id INTEGER);
ALTER TABLE m ADD COLUMN c;
ALTER TABLE m RENAME COLUMN c TO d;
ALTER TABLE m DROP COLUMN d;
ALTER TABLE m RENAME TO m2;
PRAGMA temp_store = MEMORY;
INSERT INTO m2 (b) SELECT b FROM m2 ORDER BY b;
DROP TRIGGER tr; DROP VIEW v; DROP INDEX i; DROP TABLE m2;
ANALYZE; REINDEX;`); err != nil {
		t.Fatal(err)
	}
	if err := g.Exec("ALTER TABLE temp RENAME TO temp.x"); err == nil {
		t.Error("ALTER TABLE moves a table into temp")
	}
}

// What gets into temp past the authorizer is found after the statement.
func TestGuardExec_TempSchemaCheckedAfterEachStatement(t *testing.T) {
	g := tempGuard(t)
	if err := g.conn.Exec("CREATE TEMP TABLE left_behind (a)"); err != nil {
		t.Fatal(err)
	}
	const first = "CREATE TABLE a (x);"
	r, ok := g.Exec(first + " CREATE TABLE b (x);").(*FileAccessError)
	if !ok || !r.Temp || r.Target != "left_behind" || r.Pos != 0 {
		t.Fatalf("got %+v", r)
	}
}

// writable_schema makes a temp view without any create action; the
// script stops at the INSERT, before the view can be loaded.
func TestGuardExec_TempThroughWritableSchema(t *testing.T) {
	const view = " VALUES ('view', 'm', 'm', 0, 'CREATE VIEW m AS SELECT 2 AS a');\n"
	for _, table := range []string{"sqlite_temp_schema", "sqlite_temp_master", "temp.sqlite_temp_master", "temp.sqlite_master", `"TEMP".sqlite_schema`} {
		insert := "INSERT INTO " + table + view
		const before = "CREATE TABLE m (a INTEGER); INSERT INTO m VALUES (1);\nPRAGMA writable_schema = ON;\n"
		const after = "PRAGMA writable_schema = RESET;"

		// The engine: the view hides the table.
		free := tempGuard(t)
		if err := free.conn.Exec(before + insert + after); err != nil {
			t.Fatalf("%s: %v", table, err)
		}
		if got := countRows(t, free.conn, "SELECT a FROM m"); got != 2 {
			t.Fatalf("%s: m returns %d, want the view's 2", table, got)
		}

		g := tempGuard(t)
		r, ok := g.Exec(before + insert + after).(*FileAccessError)
		if !ok || !r.Temp || r.Pos != len(before) || r.Target != "m" {
			t.Errorf("%s: got %+v, want the refusal at the INSERT", table, r)
		}
	}
}

// The check must not open the temp database itself: SQLite refuses to
// change the temporary storage inside a transaction once it is open.
func TestGuardExec_TempCheckOpensNothing(t *testing.T) {
	const script = `CREATE TABLE m (a INTEGER);
BEGIN;
CREATE TABLE n (a INTEGER);
PRAGMA temp_store = MEMORY;
COMMIT;
PRAGMA temp_store = FILE;
`
	if err := tempGuard(t).conn.Exec(script); err != nil {
		t.Fatalf("the engine refuses the script: %v", err)
	}
	g := tempGuard(t)
	if err := g.Exec(script); err != nil {
		t.Errorf("got %v", err)
	}
	// Opened by the script itself, the temp database is still checked.
	const open = "SELECT count(*) FROM sqlite_temp_master;\n"
	r, ok := g.Exec(open + "CREATE TRIGGER temp.x AFTER INSERT ON m BEGIN SELECT 1; END;").(*FileAccessError)
	if !ok || !r.Temp || r.Pos != len(open) {
		t.Errorf("got %+v, want the refusal of the trigger", r)
	}
}

// Outside a schema script the restriction is about files alone.
func TestRestrict_TempAllowedOutsideScripts(t *testing.T) {
	g := tempGuard(t)
	if err := g.conn.Exec("CREATE TEMP TABLE x (a); DROP TABLE temp.x"); err != nil {
		t.Fatal(err)
	}
}

func tempGuard(t *testing.T) *Guard {
	t.Helper()
	conn, err := sqlite3.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	if err := fts5.Register(conn); err != nil {
		t.Fatal(err)
	}
	g, err := Restrict(conn)
	if err != nil {
		t.Fatal(err)
	}
	return g
}

func countRows(t *testing.T, conn *sqlite3.Conn, sql string) int {
	t.Helper()
	stmt, _, err := conn.Prepare(sql)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = stmt.Close() }()
	if !stmt.Step() {
		t.Fatal(stmt.Err())
	}
	return stmt.ColumnInt(0)
}
