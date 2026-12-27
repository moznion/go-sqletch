package cli

import (
	"testing"

	"github.com/moznion/go-sqletch/internal/codegen"
	"github.com/moznion/go-sqletch/internal/config"
	"github.com/moznion/go-sqletch/internal/diagnostics"
	"github.com/moznion/go-sqletch/internal/template"
	"github.com/moznion/go-sqletch/runtime"
)

// treeTemplates put a @filter-tree beside a woven policy conjunct. The
// predicates are the ones a caller would use to widen a result: an OR
// that is true for every row, and a null test on the outer-join side.
var treeTemplates = []string{
	"SELECT h.secret AS s0 FROM orders AS h WHERE TRUE\n  AND @filter-tree(scope)\n" +
		"@predicate(wide)\nh.v = 0 OR h.id > 0\n@predicate(byk)\nh.k = :kv\n@end",
	"SELECT h.secret AS s0 FROM orders AS h WHERE (h.id > 0 OR h.v = 0)\n  AND @filter-tree(scope)\n" +
		"@predicate(wide)\nh.v = 0 OR h.id > 0\n@predicate(byk)\nh.k = :kv\n@end",
	"SELECT h.secret AS s0 FROM acc AS a LEFT JOIN orders AS h ON h.acc_id = a.id WHERE TRUE\n  AND @filter-tree(scope)\n" +
		"@predicate(wide)\nh.id IS NULL OR h.id > 0\n@predicate(byk)\nh.k = :kv\n@end",
	"SELECT h.secret AS s0, count(*) AS n FROM orders AS h GROUP BY h.secret HAVING TRUE\n  AND @filter-tree(scope)\n" +
		"@predicate(wide)\ncount(*) > 0 OR max(h.id) > 0\n@predicate(byk)\nmax(h.k) = :kv\n@end",
}

// treeValues are the trees a caller can compose from the two predicates,
// the empty tree and the explicit opt-out included.
func treeValues() []runtime.Tree {
	wide, byk := runtime.NewLeaf(0), runtime.NewLeaf(1, int64(1))
	return []runtime.Tree{
		{},
		runtime.Unscoped(),
		wide,
		byk,
		runtime.Or(wide, byk),
		runtime.Or(byk, wide, wide),
		runtime.And(runtime.Or(wide, byk), runtime.Or(wide)),
		runtime.Or(runtime.And(byk, byk), runtime.Or(wide, runtime.Unscoped())),
	}
}

// checkFilterTrees composes each template with each tree the way
// generated code does (the runtime, not the reference renderer) and runs
// it for tenant 1: no tree a caller builds may bring back a row of
// tenant 2. It returns how many compositions returned rows.
func checkFilterTrees(t *testing.T, d leakDialect, eng leakEngine, style runtime.Style) int {
	t.Helper()
	drv := driverFor(config.Config{Dialect: d.name})
	withRows := 0
	for variant := range 2 {
		pols := leakPolicies(d, variant)
		for _, src := range treeTemplates {
			src = d.rename(src)
			f, diags := template.NewScanner(drv.profile).ScanFile("q.sql", []byte("-- name: Q :many\n"+src+"\n"))
			if diagnostics.HasErrors(diags) || len(f.Queries) != 1 {
				t.Fatalf("template does not scan: %+v\n%s", diags, src)
			}
			wres, rs, diags, err := scanChecks(drv, pols, f.Queries[0], 0, false)
			if err != nil || diagnostics.HasErrors(diags) || len(rs) == 0 {
				t.Fatalf("template is refused, so the trees are not judged: %v %+v\n%s", err, diags, src)
			}
			frags := codegen.BuildFrags(drv.profile, wres.Query)
			vals := leakArgs(make([]string, len(wres.Query.ParamOrder)))
			for i, tree := range treeValues() {
				sql, binds, err := runtime.ComposeTreeStyle(style, frags, runtime.ShapeKey{}, tree, runtime.DefaultTreeCaps)
				if err != nil {
					t.Fatalf("tree %d does not compose: %v\n%s", i, err, src)
				}
				cols, rows, err := eng.query(sql, runtime.ResolveArgs(binds, vals, runtime.TreeArgs(tree)))
				if err != nil {
					t.Fatalf("tree %d: composed statement fails: %v\n%s", i, err, sql)
				}
				if c := t2Marker(leakObs{cols: cols, rows: rows}); c != "" {
					t.Errorf("TENANT LEAK: tree %d returns tenant 2's row in column %s\n%s", i, c, sql)
				}
				if len(rows) > 0 {
					withRows++
				}
			}
		}
	}
	return withRows
}

// checkFilterTreeBindOrder gives the tree's argument and the policy's
// parameter different values. With one value for both, a bind plan that
// hands the tree's value to the policy's placeholder runs as intended.
// The first template with the `byk` leaf alone asks for tenant 1's rows
// with k = 2, and the fixture has none. The same statement with the two
// values exchanged asks for tenant 2's rows with k = 1: it must return
// the marker, which shows that an exchanged plan would be seen.
func checkFilterTreeBindOrder(t *testing.T, d leakDialect, eng leakEngine, style runtime.Style) {
	t.Helper()
	drv := driverFor(config.Config{Dialect: d.name})
	for variant := range 2 {
		src := d.rename(treeTemplates[0])
		f, diags := template.NewScanner(drv.profile).ScanFile("q.sql", []byte("-- name: Q :many\n"+src+"\n"))
		if diagnostics.HasErrors(diags) || len(f.Queries) != 1 {
			t.Fatalf("template does not scan: %+v\n%s", diags, src)
		}
		wres, rs, diags, err := scanChecks(drv, leakPolicies(d, variant), f.Queries[0], 0, false)
		if err != nil || diagnostics.HasErrors(diags) || len(rs) == 0 {
			t.Fatalf("template is refused: %v %+v\n%s", err, diags, src)
		}
		tree := runtime.NewLeaf(1, int64(2))
		sql, binds, err := runtime.ComposeTreeStyle(style, codegen.BuildFrags(drv.profile, wres.Query), runtime.ShapeKey{}, tree, runtime.DefaultTreeCaps)
		if err != nil {
			t.Fatalf("tree does not compose: %v\n%s", err, src)
		}
		args := runtime.ResolveArgs(binds, leakArgs(make([]string, len(wres.Query.ParamOrder))), runtime.TreeArgs(tree))
		ones, twos := 0, 0
		exchanged := make([]any, len(args))
		for i, a := range args {
			switch a {
			case int64(1):
				ones++
				exchanged[i] = int64(2)
			case int64(2):
				twos++
				exchanged[i] = int64(1)
			default:
				t.Fatalf("unexpected argument %v in %v", a, args)
			}
		}
		if ones == 0 || twos == 0 {
			t.Fatalf("the statement does not bind both values: %v\n%s", args, sql)
		}
		cols, rows, err := eng.query(sql, args)
		if err != nil {
			t.Fatalf("composed statement fails: %v\n%s", err, sql)
		}
		if len(rows) != 0 {
			t.Errorf("tid = 1 and k = 2 returns %d rows, want none (marker column %q): the binds are not in placeholder order\n%s\nargs %v",
				len(rows), t2Marker(leakObs{cols: cols, rows: rows}), sql, args)
		}
		cols, rows, err = eng.query(sql, exchanged)
		if err != nil {
			t.Fatalf("composed statement fails with the values exchanged: %v\n%s", err, sql)
		}
		if t2Marker(leakObs{cols: cols, rows: rows}) == "" {
			t.Errorf("with the two values exchanged the statement must return tenant 2's rows, got %d rows: this check would not see an exchanged bind plan\n%s\nargs %v",
				len(rows), sql, exchanged)
		}
	}
}

// requireFilterTreeRows fails when too few compositions returned rows:
// trees that no longer widen the result would not show a leak.
func requireFilterTreeRows(t *testing.T, n int) {
	t.Helper()
	if want := len(treeTemplates) * len(treeValues()); n < want {
		t.Errorf("only %d compositions returned rows (want at least %d): the trees no longer widen the result, so a leak would not show", n, want)
	}
}

func TestPolicyWeaveNoLeak_FilterTrees_SQLite(t *testing.T) {
	eng := newSQLiteLeakEngine(t)
	requireFilterTreeRows(t, checkFilterTrees(t, sqliteLeakDialect, eng, runtime.StyleQuestion))
	checkFilterTreeBindOrder(t, sqliteLeakDialect, eng, runtime.StyleQuestion)
}
