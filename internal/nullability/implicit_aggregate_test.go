package nullability

import (
	"slices"
	"strings"
	"testing"

	"github.com/moznion/go-sqletch/internal/ast"
	"github.com/moznion/go-sqletch/internal/dialect"
	"github.com/moznion/go-sqletch/internal/dialect/mysql"
	"github.com/moznion/go-sqletch/internal/dialect/postgres"
	"github.com/moznion/go-sqletch/internal/dialect/sqlite"
	"github.com/moznion/go-sqletch/internal/template"
)

// A SELECT that aggregates without GROUP BY returns one row even when no
// input row matches, and a bare column is NULL in that row. PostgreSQL
// rejects such a column; SQLite and MySQL (always, or where ONLY_FULL_GROUP_BY
// finds the column to be constant) do not. The engine side of these cases is
// in the soundness suites of internal/e2e and internal/cli.

// aggCase's query has one column of interest, ta.id, which every engine
// reports as its source; the other columns are expressions.
type aggCase struct {
	name, sql string
	want      bool // id is nullable
}

func runAggCases(t *testing.T, p dialect.LexerProfile, fe dialect.Frontend, cases []aggCase) {
	t.Helper()
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			tree, err := fe.Parse(tc.sql)
			if err != nil {
				t.Fatal(err)
			}
			desc := dialect.Desc{Columns: []dialect.ColumnDesc{col("id", oidTA, 1)}}
			for range len(tree.TargetItems()) - 1 {
				desc.Columns = append(desc.Columns, dialect.ColumnDesc{Name: "k"})
			}
			got := Analyze(p, tree, ast.Rendering{SQL: tc.sql}, desc, foldCatalog(), nil)
			if got[0] != tc.want {
				t.Errorf("nullable = %v, want %v: %s", got[0], tc.want, tc.sql)
			}
		})
	}
}

var bothEnginesAggCases = []aggCase{
	{"beside a bare column", "SELECT x.id, count(*) AS k FROM ta AS x WHERE x.id > 99", true},
	{"a filter does not help", "SELECT x.id, count(*) AS k FROM ta AS x WHERE x.id IS NOT NULL", true},
	{"DISTINCT", "SELECT DISTINCT x.id, count(*) AS k FROM ta AS x", true},
	{"LIMIT", "SELECT x.id, count(*) AS k FROM ta AS x LIMIT 1", true},
	{"inside a larger expression", "SELECT x.id, coalesce(max(x.n), 0) + 1 AS k FROM ta AS x", true},
	{"as a window function's argument", "SELECT x.id, sum(count(*)) OVER () AS k FROM ta AS x", true},
	{"in a window's ORDER BY", "SELECT x.id, row_number() OVER (ORDER BY count(*)) AS k FROM ta AS x", true},
	{"in a named window", "SELECT x.id, row_number() OVER w AS k FROM ta AS x WINDOW w AS (ORDER BY count(*))", true},
	{"in a derived table", "SELECT d.id FROM (SELECT x.id, count(*) AS k FROM ta AS x) AS d", true},
	{"in a derived table beside a clean instance", "SELECT d.id FROM (SELECT x.id, count(*) AS k FROM ta AS x) AS d JOIN ta AS z ON 1 = 1", true},
	{"in a star body", "SELECT d.id FROM (SELECT x.*, count(*) AS k FROM ta AS x) AS d", true},
	{"a parenthesized column of a derived table", "SELECT d.id FROM (SELECT (x.id) AS id, count(*) AS k FROM ta AS x) AS d", true},
	{"in a CTE", "WITH d AS (SELECT x.id, count(*) AS k FROM ta AS x) SELECT d.id FROM d", true},
	{"in a CTE reading a CTE", "WITH c AS (SELECT x.id FROM ta AS x), d AS (SELECT c.id, count(*) AS k FROM c) SELECT d.id FROM d", true},
	{"two levels down", "SELECT e.id FROM (SELECT d.id FROM (SELECT x.id, count(*) AS k FROM ta AS x) AS d) AS e", true},

	{"window function only", "SELECT x.id, sum(x.n) OVER (PARTITION BY x.r) AS k FROM ta AS x", false},
	{"GROUP BY", "SELECT x.id, count(*) AS k FROM ta AS x GROUP BY x.id", false},
	{"GROUP BY a constant", "SELECT x.id, count(*) AS k FROM ta AS x GROUP BY 1 + 1", false},
	{"GROUP BY in a derived table", "SELECT d.id FROM (SELECT x.id, count(*) AS k FROM ta AS x GROUP BY x.id) AS d", false},
	{"DISTINCT alone", "SELECT DISTINCT x.id FROM ta AS x", false},
	{"a derived table of aggregates only", "SELECT x.id, d.k FROM ta AS x JOIN (SELECT count(*) AS k, coalesce(max(y.n), 0) + 1 AS m, 5 AS f FROM ta AS y) AS d ON 1 = 1", false},
	{"a CTE of aggregates only", "WITH d AS (SELECT count(*) AS k FROM ta AS y) SELECT x.id, d.k FROM ta AS x JOIN d ON 1 = 1", false},
	{"another table's aggregate body", "SELECT x.id, d.k FROM ta AS x JOIN (SELECT y.n, count(*) AS k FROM tb AS y) AS d ON 1 = 1", false},

	// An aggregate in a subquery belongs to the innermost query whose
	// columns its arguments read.
	{"subquery over outer columns", "SELECT x.id, (SELECT count(x.n)) AS k FROM ta AS x", true},
	{"subquery with a FROM of its own", "SELECT x.id, (SELECT count(x.n) FROM tb AS y) AS k FROM ta AS x", true},
	{"subquery over an outer bare name", "SELECT x.id, (SELECT count(r) FROM (SELECT y.n FROM tb AS y) AS d) AS k FROM ta AS x", true},
	{"two subqueries down", "SELECT x.id, (SELECT (SELECT count(x.n) FROM tb AS z) FROM tb AS y) AS k FROM ta AS x", true},
	{"subquery argument over outer columns", "SELECT x.id, (SELECT count((SELECT x.n)) FROM tb AS y) AS k FROM ta AS x", true},
	{"a subquery argument's own columns are no evidence", "SELECT x.id, (SELECT count((SELECT y.n FROM tb AS y LIMIT 1) + x.n) FROM tb AS y) AS k FROM ta AS x", true},
	{"in a subquery's WHERE", "SELECT x.id, (SELECT 1 FROM tb AS y WHERE (SELECT count(x.n)) > 0 LIMIT 1) AS k FROM ta AS x", true},
	{"in a subquery's derived table", "SELECT x.id, (SELECT d.c FROM (SELECT count(x.n) AS c) AS d) AS k FROM ta AS x", true},
	{"a derived table does not see its neighbours", "SELECT x.id, (SELECT d.c FROM tb AS x JOIN (SELECT count(x.n) AS c) AS d ON 1 = 1 LIMIT 1) AS k FROM ta AS x", true},
	{"an argument's qualifier without the column", "SELECT y.id, (SELECT count(y.r) FROM (SELECT z.n FROM tb AS z) AS y) AS k FROM ta AS y", true},
	{"a CTE shadows the table that has the column", "WITH tb AS (SELECT 1 AS q) SELECT x.id, (SELECT max(n) FROM tb) AS k FROM ta AS x", true},
	{"a CTE column list renames the column", "WITH c(q) AS (SELECT y.n FROM tb AS y) SELECT x.id, (SELECT max(n) FROM c) AS k FROM ta AS x", true},

	// A star may omit a column of its table (INVISIBLE).
	{"a bare name from a star", "SELECT x.id, (SELECT max(n) FROM (SELECT * FROM tb) AS d) AS k FROM ta AS x", true},
	{"a qualified name from a star, which the outer query may have, too", "SELECT x.id, (SELECT max(x.n) FROM (SELECT * FROM tb) AS x) AS k FROM ta AS x", true},
	{"a qualified name from a star, which a subquery around it has", "SELECT x.id, (SELECT (SELECT max(d.n) FROM (SELECT * FROM tb) AS d) FROM ta AS d) AS k FROM ta AS x", false},
	{"a qualified name from a star", "SELECT x.id, (SELECT max(d.n) FROM (SELECT * FROM tb) AS d) AS k FROM ta AS x", false},
	{"a qualified name from a CTE's star", "WITH c AS (SELECT * FROM tb) SELECT x.id, (SELECT sum(c.n) FROM c) AS k FROM ta AS x", false},

	{"subquery over its own columns", "SELECT x.id, (SELECT max(y.n) FROM tb AS y) AS k FROM ta AS x", false},
	{"subquery over its own bare columns", "SELECT x.id, (SELECT max(n) FROM tb) AS k FROM ta AS x", false},
	{"correlated subquery", "SELECT x.id, (SELECT count(*) FROM tb AS y WHERE y.id = x.id) AS k FROM ta AS x", false},
	{"subquery over both", "SELECT x.id, (SELECT sum(y.n + x.n) FROM tb AS y) AS k FROM ta AS x", false},
	{"window function over outer columns", "SELECT x.id, (SELECT sum(x.n) OVER () FROM tb AS y LIMIT 1) AS k FROM ta AS x", false},
	{"an aggregate of a middle query", "SELECT x.id, (SELECT (SELECT max(y.n)) FROM tb AS y) AS k FROM ta AS x", false},
	{"subquery over a derived table's columns", "SELECT x.id, (SELECT max(m) FROM (SELECT y.n AS m, y.r FROM tb AS y) AS d) AS k FROM ta AS x", false},
	{"subquery over an unaliased column", "SELECT x.id, (SELECT max(n) FROM (SELECT y.n FROM tb AS y) AS d) AS k FROM ta AS x", false},
	{"subquery over a CTE's columns", "WITH c AS (SELECT y.n AS m FROM tb AS y) SELECT x.id, (SELECT max(m) FROM c) AS k FROM ta AS x", false},
	{"subquery over a CTE column list", "WITH c(m) AS (SELECT y.n FROM tb AS y) SELECT x.id, (SELECT max(m) FROM c) AS k FROM ta AS x", false},
	{"in WHERE", "SELECT x.id FROM ta AS x WHERE x.n = (SELECT max(y.n) FROM tb AS y)", false},
}

func TestAnalyze_SQLiteImplicitAggregate(t *testing.T) {
	runAggCases(t, sqlite.Profile{}, sqlite.Frontend{}, append([]aggCase{
		{"FILTER over outer columns", "SELECT x.id, (SELECT count(*) FILTER (WHERE x.n > 0) FROM tb AS y) AS k FROM ta AS x", true},
		{"FILTER over its own columns", "SELECT x.id, (SELECT count(*) FILTER (WHERE y.n > 0) FROM tb AS y) AS k FROM ta AS x", false},
		{"a schema-qualified outer column", "SELECT ta.id, (SELECT count(main.ta.n) FROM tb AS y) AS k FROM ta", true},
		{"scalar max", "SELECT x.id, max(x.n, 0) AS k FROM ta AS x", false},
		{"a table function's qualified column", "SELECT x.id, (SELECT max(j.value) FROM json_each('[1]') AS j) AS k FROM ta AS x", false},
		{"a table function's bare column", "SELECT x.id, (SELECT max(value) FROM json_each('[1]')) AS k FROM ta AS x", true},
		{"the outer query has an unnamed table function", "SELECT x.id, (SELECT max(json_each.value) FROM (SELECT * FROM tb UNION SELECT 1, 2, 3) AS json_each) AS k FROM ta AS x, json_each('[1]')", true},
		{"the outer query has the name as a join's alias", "SELECT q.id, (SELECT count(q.r) FROM json_each('[1]') AS q) AS k FROM (ta JOIN tb ON 1 = 1) AS q", true},
		{"the outer query renames a table in parentheses", "SELECT q.id, (SELECT count(q.r) FROM json_each('[1]') AS q) AS k FROM (ta) AS q", true},
		{"a parenthesized table does not have its own name", "SELECT ta.id, (SELECT count(ta.n) FROM (ta) AS q) AS k FROM ta", true},
		{"a table name after IN is not a column", "SELECT x.id, (SELECT count(x.n IN n) FROM tb AS y) AS k FROM ta AS x", true},
	}, bothEnginesAggCases...))
	// SQLite binds a name in a CTE body to a definition further down the list.
	runAggCases(t, sqlite.Profile{}, sqlite.Frontend{}, []aggCase{
		{"the subquery reads a later CTE",
			"WITH d AS (SELECT x.id, coalesce((SELECT max(n) FROM tb), 0) AS k FROM ta AS x), tb AS (SELECT 1 AS q) SELECT d.id FROM d", true},
	})
}

func TestAnalyze_MySQLImplicitAggregate(t *testing.T) {
	cases := append([]aggCase{
		{"HAVING", "SELECT x.id FROM ta AS x HAVING count(*) >= 0", true},
		{"HAVING, star", "SELECT * FROM ta AS x HAVING count(*) >= 0", true},
		{"HAVING in a derived table", "SELECT d.id FROM (SELECT x.id FROM ta AS x HAVING count(*) >= 0) AS d", true},
		{"HAVING reads an outer aggregate in a subquery", "SELECT x.id FROM ta AS x HAVING EXISTS (SELECT count(x.n))", true},
		// Without a column, an aggregate belongs to the subquery it stands in,
		// but not in that one's WHERE, ON or VALUES.
		{"no column, in a subquery's WHERE", "SELECT x.id, (SELECT 1 FROM tb AS y WHERE count(*) >= 0 LIMIT 1) AS k FROM ta AS x", true},
		{"no column, in a subquery's ON", "SELECT x.id, (SELECT 1 FROM tb AS y JOIN tb AS z ON max(1) >= 0 LIMIT 1) AS k FROM ta AS x", true},
		{"no column, in a subquery's VALUES", "SELECT x.id, (VALUES ROW(count(*))) AS k FROM ta AS x", true},
		{"no column, in WHERE under HAVING", "SELECT x.id FROM ta AS x HAVING EXISTS (SELECT 1 FROM tb AS y WHERE count(*) = 0)", true},
		{"no column, in WHERE two subqueries down", "SELECT x.id, (SELECT (SELECT 1 FROM tb AS z WHERE count(*) >= 0 LIMIT 1) FROM tb AS y LIMIT 1) AS k FROM ta AS x", true},
		{"no column, in WHERE of a CTE that a subquery reads", "WITH c AS (SELECT 1 AS q FROM tb AS y WHERE count(*) >= 0) SELECT x.id, (SELECT q FROM c LIMIT 1) AS k FROM ta AS x", true},
		{"no column, in WHERE below a grouped statement", "SELECT d.id FROM (SELECT x.id, (SELECT 1 FROM tb AS y WHERE count(*) >= 0 LIMIT 1) AS k FROM ta AS x) AS d GROUP BY d.id", true},
		{"no column, in a subquery's select list", "SELECT x.id, (SELECT count(*) FROM tb AS y WHERE y.n = 1) AS k FROM ta AS x", false},
		{"no column, in a select list under WHERE", "SELECT x.id, (SELECT 1 FROM tb AS y WHERE (SELECT count(*) FROM tb AS z) >= 0 LIMIT 1) AS k FROM ta AS x", false},
		{"in a subquery's WHERE over a middle query", "SELECT x.id, (SELECT (SELECT 1 FROM tb AS z WHERE max(y.n) >= 0 LIMIT 1) FROM tb AS y) AS k FROM ta AS x", false},
		{"a qualified name from a star in a LATERAL body, which the query around it may have", "SELECT d.id FROM tb AS q, LATERAL (SELECT x.id, (SELECT count(q.n + x.n) FROM (SELECT * FROM tb) AS q) AS k FROM ta AS x) AS d", true},
		{"HAVING without an aggregate", "SELECT x.id FROM ta AS x HAVING x.id > 0", false},
		{"HAVING with GROUP BY", "SELECT x.id FROM ta AS x GROUP BY x.id HAVING count(*) >= 0", false},
		{"an aggregate the parser does not know", "SELECT x.id, ST_Collect(x.n) AS k FROM ta AS x", true},
		{"a function named like it in a schema", "SELECT x.id, s.st_collect(x.n) AS k FROM ta AS x", false},
		{"ANY_VALUE is not an aggregate", "SELECT x.id, any_value(x.n) AS k FROM ta AS x", false},
		{"GROUP_CONCAT's ORDER BY is an argument", "SELECT x.id, (SELECT group_concat(1 ORDER BY x.n) FROM tb AS y) AS k FROM ta AS x", true},
		{"subquery WITH", "SELECT x.id, (WITH c AS (SELECT y.n FROM tb AS y) SELECT max(n) FROM c) AS k FROM ta AS x", false},
		{"subquery WITH shadows the table", "SELECT x.id, (WITH tb AS (SELECT 1 AS q) SELECT max(n) FROM tb) AS k FROM ta AS x", true},
		{"an alias that the server may take for another", "SELECT x.id, (SELECT count(x.n) FROM tb AS X) AS k FROM ta AS x", true},
		{"a qualifier that the server may take for the outer alias", "SELECT x.id, (SELECT count(X.n) FROM (SELECT * FROM tb) AS X) AS k FROM ta AS x", true},
		{"a WITH list in the derived table", "SELECT d.id FROM (WITH tb AS (SELECT 1 AS q) SELECT x.id, (SELECT max(n) FROM tb) AS k FROM ta AS x) AS d", true},
		{"a CTE body in a subquery", "SELECT x.id, (WITH c AS (SELECT count(x.n) AS m) SELECT m FROM c) AS k FROM ta AS x", true},
		{"a CTE body in a subquery sees earlier definitions", "SELECT x.id, (WITH tb AS (SELECT 1 AS q), c AS (SELECT max(n) AS m FROM tb) SELECT m FROM c) AS k FROM ta AS x", true},
		{"and not later ones", "SELECT x.id, (WITH c AS (SELECT max(n) AS m FROM tb), tb AS (SELECT 1 AS q) SELECT m FROM c) AS k FROM ta AS x", false},
	}, bothEnginesAggCases...)
	runAggCases(t, mysql.Profile{}, mysql.Frontend{}, cases)
	// Without the check that names confirm the report, which rejects some of
	// the cases for another reason.
	t.Run("hazards alone", func(t *testing.T) { runAggCases(t, trustedNames{}, mysql.Frontend{}, cases) })
}

// The aggregate, the GROUP BY clause (none, plain or with grouping sets) and
// the bare column can come from different @choose blocks, a combination that a
// verified rendering need not have.
func TestAnalyzeAll_GroupingAcrossChooseCases(t *testing.T) {
	const aggregate = "@choose(b)\n@case(one)\n1\n@default\n%s\n@end AS k"
	const column = "@choose(a)\n@case(one)\n1\n@default\nx.id\n@end AS id"
	const groupBy = "@choose(g)\n@case(id)\nGROUP BY x.id\n@default\n@end"
	agg := func(call string) string { return strings.ReplaceAll(aggregate, "%s", call) }
	// count is the only item that a rendering with grouping sets leaves non-null.
	counted := func(item string) string { return "@choose(a)\n@case(n)\ncount(*)\n@default\n" + item + "\n@end AS id" }
	groupings := func(plain, sets string) string {
		return "@choose(g)\n@case(plain)\nGROUP BY " + plain + "\n@default\nGROUP BY " + sets + "\n@end"
	}
	id, one := col("id", oidTA, 1), dialect.ColumnDesc{Name: "id"}
	k := dialect.ColumnDesc{Name: "k"}
	for _, tc := range []struct {
		name string
		p    dialect.LexerProfile
		fe   dialect.Frontend
		sql  string
		ids  []dialect.ColumnDesc // the id column of each rendering
		want []bool
	}{
		{"column and aggregate", sqlite.Profile{}, sqlite.Frontend{},
			"SELECT " + column + ", " + agg("count(*)") + " FROM ta AS x", []dialect.ColumnDesc{one, id, one}, []bool{true, false}},
		{"column, aggregate and GROUP BY", mysql.Profile{}, mysql.Frontend{},
			"SELECT " + column + ", " + agg("count(*)") + " FROM ta AS x\n" + groupBy, []dialect.ColumnDesc{one, id, one, one}, []bool{true, false}},
		{"the last rendering is grouped", mysql.Profile{}, mysql.Frontend{},
			"SELECT " + column + ", " + agg("count(*)") + " FROM ta AS x\n" + groupBy + "\n@choose(o)\n@case(asc)\nORDER BY 1\n@default\n@end",
			[]dialect.ColumnDesc{one, id, one, one, one}, []bool{true, false}},
		{"grouped in every case", mysql.Profile{}, mysql.Frontend{},
			"SELECT " + column + ", " + agg("count(*)") + " FROM ta AS x GROUP BY x.id", []dialect.ColumnDesc{one, id, one}, []bool{false, false}},
		{"column and stray aggregate", mysql.Profile{}, mysql.Frontend{},
			"SELECT " + column + ", " + agg("coalesce((SELECT 1 FROM tb AS y WHERE count(*) >= 0 LIMIT 1), 0)") + " FROM ta AS x", []dialect.ColumnDesc{one, id, one}, []bool{true, false}},
		{"the last rendering has no stray aggregate", mysql.Profile{}, mysql.Frontend{},
			"SELECT " + column + ", " + agg("coalesce((SELECT 1 FROM tb AS y WHERE count(*) >= 0 LIMIT 1), 0)") + " FROM ta AS x\n@choose(o)\n@case(asc)\nORDER BY 1\n@default\n@end",
			[]dialect.ColumnDesc{one, id, one, one}, []bool{true, false}},
		{"no aggregate in any case", sqlite.Profile{}, sqlite.Frontend{},
			"SELECT " + column + ", " + agg("2") + " FROM ta AS x", []dialect.ColumnDesc{one, id, one}, []bool{false, false}},
		{"strict aggregate and GROUP BY", postgres.Profile{}, postgres.Frontend{},
			"SELECT 1 AS id, " + agg("max(x.n)") + " FROM ta AS x\n" + groupBy, []dialect.ColumnDesc{one, one, one}, []bool{false, true}},
		{"strict aggregate grouped in every case", postgres.Profile{}, postgres.Frontend{},
			"SELECT 1 AS id, " + agg("max(x.n)") + " FROM ta AS x GROUP BY x.id", []dialect.ColumnDesc{one, one}, []bool{false, false}},
		{"column and ROLLUP", postgres.Profile{}, postgres.Frontend{},
			"SELECT " + counted("x.id") + ", count(*) AS k FROM ta AS x\n" + groupings("x.id", "ROLLUP (x.id)"), []dialect.ColumnDesc{one, id, one}, []bool{true, false}},
		{"column and WITH ROLLUP", mysql.Profile{}, mysql.Frontend{},
			"SELECT " + counted("x.id") + ", count(*) AS k FROM ta AS x\n" + groupings("x.id", "x.id WITH ROLLUP"), []dialect.ColumnDesc{one, id, one}, []bool{true, false}},
		{"filtered column and ROLLUP", postgres.Profile{}, postgres.Frontend{},
			"SELECT " + counted("x.id") + ", count(*) AS k FROM ta AS x WHERE x.id IS NOT NULL\n" + groupings("x.id", "ROLLUP (x.id)"), []dialect.ColumnDesc{one, id, one}, []bool{true, false}},
		{"the last rendering has no grouping sets", postgres.Profile{}, postgres.Frontend{},
			"SELECT " + counted("x.id") + ", count(*) AS k FROM ta AS x\n" + groupings("x.id", "ROLLUP (x.id)") + "\n@choose(o)\n@case(asc)\nORDER BY 1\n@default\n@end",
			[]dialect.ColumnDesc{one, id, one, one}, []bool{true, false}},
		{"total expression and ROLLUP", postgres.Profile{}, postgres.Frontend{},
			"SELECT " + counted("coalesce(x.r, 0)") + ", count(*) AS k FROM ta AS x\n" + groupings("x.r", "ROLLUP (coalesce(x.r, 0))"), []dialect.ColumnDesc{one, one, one}, []bool{true, false}},
		{"strict aggregate and ROLLUP", postgres.Profile{}, postgres.Frontend{},
			"SELECT " + counted("max(x.n)") + ", count(*) AS k FROM ta AS x\n" + groupings("x.id", "ROLLUP (x.id)"), []dialect.ColumnDesc{one, one, one}, []bool{true, false}},
		{"strict aggregate beyond a column list and ROLLUP", postgres.Profile{}, postgres.Frontend{},
			"SELECT " + counted("max(x.n)") + ", count(*) AS k FROM ta AS x(k)\n" + groupings("x.k", "ROLLUP (x.k)"), []dialect.ColumnDesc{one, one, one}, []bool{true, false}},
		{"strict aggregate beyond a column list and two plain groupings", postgres.Profile{}, postgres.Frontend{},
			"SELECT " + counted("max(x.n)") + ", count(*) AS k FROM ta AS x(k)\n" + groupings("x.k", "x.k, x.n"), []dialect.ColumnDesc{one, one, one}, []bool{false, false}},
		{"only counts and ROLLUP", postgres.Profile{}, postgres.Frontend{},
			"SELECT " + counted("count(x.r)") + ", count(*) AS k FROM ta AS x\n" + groupings("x.id", "ROLLUP (x.id)"), []dialect.ColumnDesc{one, one, one}, []bool{false, false}},
		{"column and two plain groupings", postgres.Profile{}, postgres.Frontend{},
			"SELECT " + counted("x.id") + ", count(*) AS k FROM ta AS x\n" + groupings("x.id", "x.id, x.n"), []dialect.ColumnDesc{one, id, one}, []bool{false, false}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, diags := template.NewScanner(tc.p).ScanFile("t.sql", []byte("-- name: Q :many\n"+tc.sql+"\n"))
			if len(diags) != 0 {
				t.Fatalf("scan: %+v", diags)
			}
			rs, err := ast.Renderings(tc.p, f.Queries[0])
			if err != nil {
				t.Fatal(err)
			}
			// The interaction renderings come last and combine the cases of
			// two blocks. Judge the others alone first: that verdict cannot
			// rest on a rendering that has the combination.
			base := slices.IndexFunc(rs, func(r ast.Rendering) bool { return r.Kind == ast.RenderInteraction })
			if base < 0 {
				base = len(rs)
			}
			if base != len(tc.ids) {
				t.Fatalf("%d renderings before the interactions, want %d", base, len(tc.ids))
			}
			descs := make([]dialect.Desc, len(rs))
			for i, r := range rs {
				c := one
				if i < base {
					c = tc.ids[i]
				} else if strings.Contains(strings.Join(strings.Fields(r.SQL), " "), "x.id AS id") {
					c = id
				}
				descs[i].Columns = []dialect.ColumnDesc{c, k}
			}
			for _, n := range []int{base, len(rs)} {
				got, err := AnalyzeAll(tc.p, tc.fe, rs[:n], descs[:n], foldCatalog(), nil)
				if err != nil {
					t.Fatal(err)
				}
				assertNullable(t, got, tc.want)
			}
		})
	}
}

// Without a catalog nothing can be narrowed, and nothing looked up.
func TestAnalyze_ImplicitAggregateWithoutCatalog(t *testing.T) {
	sql := "SELECT x.id, (SELECT max(n) FROM tb) AS k FROM ta AS x"
	tree, err := sqlite.Frontend{}.Parse(sql)
	if err != nil {
		t.Fatal(err)
	}
	desc := dialect.Desc{Columns: []dialect.ColumnDesc{col("id", oidTA, 1), {Name: "k"}}}
	assertNullable(t, Analyze(sqlite.Profile{}, tree, ast.Rendering{SQL: sql}, desc, nil, nil), []bool{true, true})
}

// A rendering without a description is not judged.
func TestAnalyzeAll_FewerDescriptionsThanRenderings(t *testing.T) {
	rs := []ast.Rendering{{SQL: "SELECT x.id FROM ta AS x"}, {SQL: "SELECT count(*) AS id FROM ta AS x"}}
	descs := []dialect.Desc{{Columns: []dialect.ColumnDesc{col("id", oidTA, 1)}}}
	got, err := AnalyzeAll(sqlite.Profile{}, sqlite.Frontend{}, rs, descs, foldCatalog(), nil)
	if err != nil {
		t.Fatal(err)
	}
	assertNullable(t, got, []bool{false})
}

func TestAnalyzeVerdicts_ImplicitAggregateReasons(t *testing.T) {
	for _, tc := range []struct{ sql, want string }{
		{"SELECT x.id, count(*) AS k FROM ta AS x",
			"narrowing disabled: an aggregate without GROUP BY returns a row even when no input row matches, and columns are NULL in it"},
		{"SELECT d.id FROM (SELECT x.id, count(*) AS k FROM ta AS x) AS d",
			"ta.id is exposed through a hazardous subquery (set operation, grouping sets, an aggregate without GROUP BY, a recursive or data-modifying CTE, a CTE read before its definition or redefined where it is read, a null-extended LATERAL body that returns it, or on SQLite a selected scalar subquery)"},
	} {
		tree, err := sqlite.Frontend{}.Parse(tc.sql)
		if err != nil {
			t.Fatal(err)
		}
		desc := dialect.Desc{Columns: []dialect.ColumnDesc{col("id", oidTA, 1), {Name: "k"}}[:len(tree.TargetItems())]}
		got := AnalyzeVerdicts(sqlite.Profile{}, tree, ast.Rendering{SQL: tc.sql}, desc, foldCatalog(), nil)
		if !got[0].Nullable || got[0].Reason != tc.want {
			t.Errorf("%s:\nverdict %+v\nwant    %q", tc.sql, got[0], tc.want)
		}
		if len(got) > 1 && got[1].Nullable {
			t.Errorf("count(*) = %+v, must stay non-null", got[1])
		}
	}
}
