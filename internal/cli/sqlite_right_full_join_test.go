package cli

import (
	"context"
	"testing"

	sqlite3 "github.com/ncruces/go-sqlite3"

	"github.com/moznion/go-sqletch/internal/diagnostics"
)

// SQLite takes a form feed for space, so the statement is a FULL JOIN that
// null-extends a. Read as an inner join, a.x would be a plain string field.
func TestRun_SQLiteFullJoinBehindFormFeedRejected(t *testing.T) {
	const schema = "CREATE TABLE a (id INTEGER PRIMARY KEY, x TEXT NOT NULL); CREATE TABLE b (id INTEGER PRIMARY KEY);"
	const query = "SELECT a.x FROM a FULL\fJOIN b ON a.id = b.id"

	conn, err := sqlite3.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()
	if err := conn.Exec(schema + "INSERT INTO b VALUES (1);"); err != nil {
		t.Fatal(err)
	}
	stmt, _, err := conn.Prepare(query)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = stmt.Close() }()
	if !stmt.Step() || stmt.ColumnType(0) != sqlite3.NULL {
		t.Fatalf("the engine must return NULL for a.x, or the test proves nothing (error: %v)", stmt.Err())
	}

	cfg := writeOfflineProject(t, map[string]string{
		"sqletch.yaml":  sqliteDollarYAML,
		"db/schema.sql": schema,
		"queries/q.sql": "-- name: Q :many\n" + query + " LIMIT 10;\n",
	})
	res, err := Run(context.Background(), cfg, ModeGenerate, RunOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if !diagnostics.HasErrors(res.Diags) {
		t.Fatal("the statement was accepted")
	}
	for _, d := range res.Diags {
		if d.Code != diagnostics.CodeRenderingParse {
			t.Errorf("unexpected diagnostic: %+v", d)
		}
	}
}
