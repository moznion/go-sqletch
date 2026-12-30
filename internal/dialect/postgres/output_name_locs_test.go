package postgres

import (
	"strings"
	"testing"

	"github.com/moznion/go-sqletch/internal/dialect"
)

// OrderByNameLocs and GroupByNameLocs report only the items that are one
// unqualified name (parentheses apart): the positions where the engine can
// read an output column. Anything else must stay unreported, because the
// R3 check exempts an output alias at a reported position.
func TestOutputNameLocs(t *testing.T) {
	sql := "SELECT a AS x, count(*) AS n FROM t " +
		"GROUP BY x, (y), t.z, w + 1, lower(v) " +
		"ORDER BY x DESC, (y), t.z, w + 1, lower(v), v IS NULL, 1, x COLLATE \"C\", x::text, x USING <"
	parse := func(t *testing.T, sql string) dialect.Tree {
		t.Helper()
		tree, err := Frontend{}.Parse(sql)
		if err != nil {
			t.Fatalf("parse %q: %v", sql, err)
		}
		return tree
	}
	tree := parse(t, sql)
	names := func(locs []int) string {
		var out []string
		for _, l := range locs {
			out = append(out, sql[l:l+1])
		}
		return strings.Join(out, ",")
	}
	gb, ob := tree.GroupByNameLocs(), tree.OrderByNameLocs()
	if got := names(gb); got != "x,y" {
		t.Errorf("GroupByNameLocs = %v (%s), want the items x and (y)", gb, got)
	}
	if got := names(ob); got != "x,y,x" {
		t.Errorf("OrderByNameLocs = %v (%s), want the items x, (y) and x USING <", ob, got)
	}
	for _, l := range append(gb, ob...) {
		if l < strings.Index(sql, "GROUP BY") {
			t.Errorf("location %d is outside GROUP BY / ORDER BY", l)
		}
	}
	for _, sql := range []string{
		"SELECT a AS x FROM t",
		"SELECT a AS x, count(*) OVER (PARTITION BY x ORDER BY x) AS n FROM t",
		"SELECT a AS x FROM t WHERE EXISTS (SELECT 1 FROM u GROUP BY x ORDER BY x)",
	} {
		tree := parse(t, sql)
		if gb, ob := tree.GroupByNameLocs(), tree.OrderByNameLocs(); len(gb)+len(ob) != 0 {
			t.Errorf("%s: GroupByNameLocs = %v, OrderByNameLocs = %v, want none", sql, gb, ob)
		}
	}
}
