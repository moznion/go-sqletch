package postgres

import "testing"

// Known gap: `JOIN c USING (k)` references column k, but PostgreSQL's
// parser keeps the names in JoinExpr.UsingClause as plain strings, not as
// ColumnRef nodes, so ColumnRefs does not report them. R3 therefore cannot
// see k bind to an optional join: such a template passes the checks, and
// its guard-off shape fails to prepare. The SQLite and MySQL registries
// (ast_registry_test.go) record the same gap. When ColumnRefs learns to
// report the names, this test fails and has to be turned around.
func TestColumnRefs_UsingColumnsAreAGap(t *testing.T) {
	tree, err := Frontend{}.Parse("SELECT 1 FROM u JOIN g ON g.id = u.id JOIN c USING (k)")
	if err != nil {
		t.Fatal(err)
	}
	refs := tree.ColumnRefs()
	if _, ok := findScope(refs, "g", "id"); !ok {
		t.Errorf("the ON column g.id is not reported: %+v", refs)
	}
	if ref, ok := findScope(refs, "k"); ok {
		t.Errorf("the USING column k is reported (%+v): update the known gap", ref)
	}
}
