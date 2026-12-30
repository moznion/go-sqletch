package sqlite

import (
	"context"
	"testing"
)

// SQLite has none of the references to a relation that R3 judges beside
// column references (design 03 §6): a bare relation name is no row, a
// qualified star is no expression, and there is no locking clause. The
// engine refuses each form while the relation is in FROM, so the maximal
// rendering fails loudly and no shape can differ.
func TestOracle_NoRowReferences(t *testing.T) {
	o := NewOracle(testConn(t))
	ctx := context.Background()
	const from = " FROM users AS u JOIN audit_logs AS a ON a.id = u.id"
	if _, err := o.Describe(ctx, "SELECT u.id, count(a.id)"+from+" WHERE a.id IS NOT NULL"); err != nil {
		t.Fatalf("control query: %v", err)
	}
	for _, sql := range []string{
		"SELECT u.id" + from + " WHERE a IS NOT NULL",
		"SELECT u.id, count(a)" + from,
		"SELECT u.id, count(a.*)" + from,
		"SELECT u.id" + from + " WHERE EXISTS (SELECT a.* FROM users AS x)",
		"SELECT u.id" + from + " FOR UPDATE OF a",
	} {
		if _, err := o.Describe(ctx, sql); err == nil {
			t.Errorf("SQLite accepts %q", sql)
		}
	}
}
