package sqlite

import (
	"slices"
	"strings"
	"testing"

	"github.com/ncruces/go-sqlite3"
)

// An alias of parentheses around one FROM item replaces its name; around a
// join it is one more name, and hides the alias of a join inside. The engine
// says which names it reads. Only t has the column.
func TestScopeItems_ParenthesesWithAlias(t *testing.T) {
	conn, err := sqlite3.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()
	if err := conn.Exec("CREATE TABLE t (x INTEGER); CREATE TABLE u (y INTEGER); CREATE TABLE w (z INTEGER)"); err != nil {
		t.Fatal(err)
	}
	for _, from := range []string{
		"(t)", "(t) AS a", "((t)) AS a", "((t) AS a)", "((t) AS a) AS b", "(((t) AS a) AS b) AS c", "((t AS n) AS a) AS b",
		"(t JOIN u)", "(t JOIN u) AS a", "((t JOIN u)) AS b", "((t JOIN u) AS a) AS b", "(((t JOIN u) AS a) AS b) AS c",
		"((t JOIN u) AS a JOIN w)", "((t JOIN u) AS a JOIN w) AS b", "(w JOIN (t JOIN u) AS a) AS b",
		"(((t) AS a JOIN u) AS b JOIN w) AS c", "(((t AS n JOIN u) AS a) AS b JOIN w) AS c",
		"((SELECT x FROM t) AS n) AS a", "((SELECT x FROM t)) AS a", "((SELECT x FROM t) AS n JOIN u) AS a",
	} {
		tree, err := Frontend{}.Parse("SELECT 1 WHERE EXISTS (SELECT 1 FROM " + from + " WHERE q = 1)")
		if err != nil {
			t.Fatalf("%s: %v", from, err)
		}
		refs := tree.ColumnRefs()
		scope := refs[len(refs)-1].ScopeAliases
		for _, name := range []string{"t", "n", "a", "b", "c"} {
			stmt, _, err := conn.Prepare("SELECT " + name + ".x FROM " + from)
			if err == nil {
				_ = stmt.Close()
			}
			if got := slices.Contains(scope, name); got != (err == nil) {
				t.Errorf("%s: %s in scope = %v, the engine says %v", from, name, got, err)
			}
		}
	}
}

// The scope grows with the FROM clause, however deep the aliases nest.
func TestScopeItems_NestedParenthesesStaySmall(t *testing.T) {
	for _, tc := range []struct {
		from string
		want int
	}{{"t", 1}, {"t JOIN u", 4}} {
		const depth = 12
		tree, err := Frontend{}.Parse("SELECT 1 WHERE EXISTS (SELECT 1 FROM " +
			strings.Repeat("(", depth) + tc.from + strings.Repeat(") AS a", depth) + " WHERE q = 1)")
		if err != nil {
			t.Fatal(err)
		}
		refs := tree.ColumnRefs()
		if got := len(refs[len(refs)-1].Scope); got != tc.want {
			t.Errorf("%s in %d parentheses: %d scope items, want %d", tc.from, depth, got, tc.want)
		}
	}
}
