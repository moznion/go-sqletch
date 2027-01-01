package sqlite

import (
	"cmp"
	"fmt"
	"slices"
	"strings"
	"testing"

	sqlite3 "github.com/ncruces/go-sqlite3"

	"github.com/moznion/go-sqletch/internal/dialect"
)

// callsOf renders each aggregate call as its columns, "+sub" for a subquery
// in its arguments, and its scopes: the names of the CTEs or relations that
// each one adds.
func callsOf(calls []dialect.AggregateCall) []string {
	out := []string{}
	for _, c := range calls {
		var parts []string
		for _, p := range c.Columns {
			parts = append(parts, strings.Join(p, "."))
		}
		if c.Subquery {
			parts = append(parts, "+sub")
		}
		for _, s := range c.Scopes {
			names := []string{}
			for _, d := range s.CTEs() {
				names = append(names, "with "+d.Name)
			}
			for _, r := range s.Relations() {
				names = append(names, cmp.Or(r.Alias, r.Table, "?"))
			}
			parts = append(parts, "["+strings.Join(names, " ")+"]")
		}
		out = append(out, strings.Join(parts, " "))
	}
	return out
}

type aggregatesCase struct {
	name, sql string
	want      []string
}

// Each case puts an aggregate in one position. A position the walk misses is
// a column wrongly taken for non-null.
func TestAggregates_EveryExpressionPosition(t *testing.T) {
	for _, tc := range []struct{ name, expr string }{
		{"operand", "total(s.m)"},
		{"binary left", "total(s.m) + 1"},
		{"binary right", "1 + total(s.m)"},
		{"unary", "-total(s.m)"},
		{"not", "NOT total(s.m)"},
		{"parentheses", "(total(s.m))"},
		{"function argument", "coalesce(1, total(s.m))"},
		{"scalar min argument", "min(1, total(s.m))"},
		{"row value", "(1, total(s.m)) = (1, 2)"},
		{"IN list", "1 IN (2, total(s.m))"},
		{"IN operand", "total(s.m) IN (1)"},
		{"NOT IN operand", "total(s.m) NOT IN s"},
		{"case operand", "CASE total(s.m) WHEN 1 THEN 2 END"},
		{"case condition", "CASE WHEN total(s.m) THEN 2 END"},
		{"case body", "CASE WHEN 1 THEN total(s.m) END"},
		{"case else", "CASE WHEN 1 THEN 2 ELSE total(s.m) END"},
		{"cast", "CAST(total(s.m) AS TEXT)"},
		{"collate", "total(s.m) COLLATE NOCASE"},
		{"isnull", "total(s.m) ISNULL"},
		{"is not null", "total(s.m) IS NOT NULL"},
		{"like", "total(s.m) LIKE 'a' ESCAPE 'b'"},
		{"like escape", "'a' LIKE 'b' ESCAPE total(s.m)"},
		{"between operand", "total(s.m) BETWEEN 1 AND 2"},
		{"between low", "1 BETWEEN total(s.m) AND 3"},
		{"between high", "1 BETWEEN 0 AND total(s.m)"},
		{"window argument", "sum(total(s.m)) OVER ()"},
		{"window filter", "sum(1) FILTER (WHERE total(s.m) > 0) OVER ()"},
		{"over partition", "sum(1) OVER (PARTITION BY total(s.m))"},
		{"over order by", "sum(1) OVER (ORDER BY total(s.m))"},
		{"over frame start", "sum(1) OVER (ORDER BY 1 ROWS BETWEEN total(s.m) PRECEDING AND CURRENT ROW)"},
		{"over frame end", "sum(1) OVER (ORDER BY 1 ROWS BETWEEN 1 PRECEDING AND total(s.m) FOLLOWING)"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, c := range []aggregatesCase{
				{"", "SELECT " + tc.expr + " FROM s", []string{"s.m"}},
				{"", "SELECT (SELECT " + tc.expr + " FROM t) FROM s", []string{"s.m [t]"}},
			} {
				if got := callsOf(parse(t, c.sql).Aggregates()); !slices.Equal(got, c.want) {
					t.Errorf("%s:\ngot  %q\nwant %q", c.sql, got, c.want)
				}
			}
		})
	}
}

func TestAggregates_Clauses(t *testing.T) {
	for _, tc := range []aggregatesCase{
		{"select list", "SELECT total(s.m) FROM s", []string{"s.m"}},
		{"having", "SELECT 1 FROM s GROUP BY 1 HAVING total(s.m) > 0", []string{"s.m"}},
		{"order by", "SELECT 1 FROM s GROUP BY 1 ORDER BY total(s.m)", []string{"s.m"}},
		{"named window", "SELECT 1 FROM s WINDOW w AS (PARTITION BY total(s.m))", []string{"s.m"}},
		{"where, not after grouping", "SELECT 1 FROM s WHERE (SELECT total(s.m)) > 0", []string{}},
		{"the statement's derived table", "SELECT 1 FROM (SELECT total(s.m) FROM s) AS d", []string{}},
		{"the statement's CTE", "WITH c AS (SELECT total(s.m) FROM s) SELECT 1 FROM c", []string{}},
		{"set operation", "SELECT total(s.m) FROM s UNION SELECT 1", []string{}},
		{"window function", "SELECT sum(s.m) OVER (), row_number() OVER () FROM s", []string{}},
		{"star argument", "SELECT count(*) FROM s", []string{""}},
		{"several", "SELECT total(s.m) + count(n), max(s.o) FROM s", []string{"s.m", "n", "s.o"}},
		{"subquery", "SELECT (SELECT total(s.m) FROM t) FROM s", []string{"s.m [t]"}},
		{"exists", "SELECT EXISTS (SELECT total(s.m) FROM t) FROM s", []string{"s.m [t]"}},
		{"in subquery", "SELECT 1 IN (SELECT total(s.m) FROM t) FROM s", []string{"s.m [t]"}},
		{"subquery argument", "SELECT count((SELECT s.m FROM t)) FROM s", []string{"+sub"}},
		{"after a subquery argument", "SELECT count((SELECT t.x FROM t) + s.m) FROM s", []string{"s.m +sub"}},
		{"subquery where", "SELECT (SELECT 1 FROM t WHERE total(s.m)) FROM s", []string{"s.m [t]"}},
		{"subquery group by", "SELECT (SELECT 1 FROM t GROUP BY total(s.m)) FROM s", []string{"s.m [t]"}},
		{"subquery having", "SELECT (SELECT 1 FROM t GROUP BY 1 HAVING total(s.m)) FROM s", []string{"s.m [t]"}},
		{"subquery order by", "SELECT (SELECT 1 FROM t ORDER BY total(s.m)) FROM s", []string{"s.m [t]"}},
		{"subquery named window", "SELECT (SELECT 1 FROM t WINDOW w AS (ORDER BY total(s.m))) FROM s", []string{"s.m [t]"}},
		{"subquery on", "SELECT (SELECT 1 FROM t JOIN u ON total(s.m)) FROM s", []string{"s.m [t u]"}},
		{"on after a derived table", "SELECT (SELECT 1 FROM t JOIN (SELECT 1 AS x FROM u) AS d ON total(s.m)) FROM s", []string{"s.m [t d]"}},
		{"on in a derived table", "SELECT (SELECT 1 FROM t JOIN (SELECT 1 FROM u JOIN v ON total(s.m)) AS d ON count(s.n)) FROM s", []string{"s.m [u v]", "s.n [t d]"}},
		{"on in a parenthesized join", "SELECT (SELECT 1 FROM (t JOIN u ON total(s.m)) JOIN v ON 1 = 1) FROM s", []string{"s.m [t u v]"}},
		{"derived table in a subquery", "SELECT (SELECT 1 FROM t JOIN (SELECT total(s.m) FROM u) AS d ON 1 = 1) FROM s", []string{"s.m [u]"}},
		{"two levels", "SELECT (SELECT (SELECT total(s.m) FROM u) FROM t) FROM s", []string{"s.m [t] [u]"}},
		{"union branches", "SELECT (SELECT total(s.m) FROM t UNION SELECT count(s.n) FROM u) FROM s", []string{"s.m [t]", "s.n [u]"}},
		{"filter columns", "SELECT count(*) FILTER (WHERE s.m > 0) FROM s", []string{"s.m"}},
		{"filter subquery", "SELECT count(*) FILTER (WHERE EXISTS (SELECT 1 FROM t)) FROM s", []string{"+sub"}},
		{"a window's columns are no arguments", "SELECT total(s.m), sum(s.n) FILTER (WHERE s.o) OVER (PARTITION BY s.p) FROM s", []string{"s.m"}},
		{"a table after IN is no column", "SELECT total(s.m IN t), total(s.m NOT IN main.t) FROM s", []string{"s.m", "s.m"}},
		{"schema-qualified column", "SELECT (SELECT total(main.s.m) FROM t) FROM s", []string{"main.s.m [t]"}},
		{"max of two", "SELECT max(s.m, 1), min(s.m, 1) FROM s", []string{}},
		{"max of one", "SELECT MAX(s.m), min(s.m) FROM s", []string{"s.m", "s.m"}},
		{"quoted name", "SELECT \"Count\"(s.m) FROM s", []string{"s.m"}},
		{"values rows", "SELECT (SELECT 1 FROM (VALUES (1, total(s.m)), (count(s.n), 2)) AS v) FROM s", []string{"s.m []", "s.n []"}},
		{"limit and offset", "SELECT (SELECT 1 FROM t LIMIT total(s.m) OFFSET count(s.n)) FROM s", []string{"s.m [t]", "s.n [t]"}},
		{"table function argument", "SELECT (SELECT 1 FROM t, json_each(total(s.m)) AS j) FROM s", []string{"s.m"}},
		{"siblings four levels down", "SELECT (SELECT (SELECT (SELECT (SELECT total(s.m) FROM w) + (SELECT count(s.n) FROM x) FROM v) FROM u) FROM t) FROM s", []string{"s.m [t] [u] [v] [w]", "s.n [t] [u] [v] [x]"}},
		{"update", "UPDATE s SET m = 1 RETURNING (SELECT total(s.m))", []string{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := callsOf(parse(t, tc.sql).Aggregates()); !slices.Equal(got, tc.want) {
				t.Errorf("%s:\ngot  %q\nwant %q", tc.sql, got, tc.want)
			}
		})
	}
}

// A CTE body in a subquery sees the whole WITH list. The frontend parses one
// only inside a derived table or CTE there.
func TestAggregates_WithInSubquery(t *testing.T) {
	inner := parse(t, "SELECT (SELECT 1 FROM t) FROM s").(*tree)
	with := parse(t, "WITH c AS (SELECT total(s.m)), d AS (SELECT 1) SELECT count(s.n) FROM c, d UNION SELECT count(s.o) FROM t").(*tree).sel()
	w := &aggregateWalker{r2b: inner.r2b}
	w.walkQuery(with, nil)
	var calls []dialect.AggregateCall
	for _, c := range w.out {
		calls = append(calls, *c)
	}
	want := []string{"s.m [with c with d] []", "s.n [with c with d] [c d]", "s.o [with c with d] [t]"}
	if got := callsOf(calls); !slices.Equal(got, want) {
		t.Errorf("got  %q\nwant %q", got, want)
	}
}

// Whether a call aggregates shows in the engine: without GROUP BY, only then
// does an empty table give a row.
func TestAggregateFuncs_MatchEngine(t *testing.T) {
	conn, err := sqlite3.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()
	if err := conn.Exec("CREATE TABLE s (m)"); err != nil {
		t.Fatal(err)
	}
	funcs, _, err := conn.Prepare("SELECT DISTINCT name, narg FROM pragma_function_list WHERE name NOT LIKE '%->%' ORDER BY 1, 2")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = funcs.Close() }()
	aggregates := map[string]bool{}
	for funcs.Step() {
		name, narg := funcs.ColumnText(0), funcs.ColumnInt(1)
		if narg < 0 {
			narg = 2 // any number
		}
		call := fmt.Sprintf("%s(%s)", name, strings.Join(slices.Repeat([]string{"s.m"}, narg), ", "))
		sql := "SELECT " + call + " FROM s"
		q, _, err := conn.Prepare(sql)
		if err != nil {
			continue // a window function without OVER, or not callable from SQL
		}
		aggregate := q.Step()
		_ = q.Close()
		tr, err := (Frontend{}).Parse(sql)
		if err != nil {
			continue // a function named like a keyword; the pipeline rejects it too
		}
		if got := len(tr.Aggregates()) > 0; got != aggregate {
			t.Errorf("%s: aggregate = %v, engine %v", call, got, aggregate)
		}
		if aggregate {
			aggregates[name] = true
		}
	}
	if err := funcs.Err(); err != nil {
		t.Fatal(err)
	}
	for name := range aggregateFuncs {
		if !aggregates[name] {
			t.Errorf("the engine has no aggregate %s", name)
		}
	}
}

// An alias on parentheses around one table replaces the table's name; the
// members of an aliased join keep theirs.
func TestRelations_JoinAliasHidden(t *testing.T) {
	for sql, want := range map[string][]bool{
		"SELECT 1 FROM (a) AS q":                         {true},
		"SELECT 1 FROM (a AS x) AS q":                    {true},
		"SELECT 1 FROM ((a AS x)) AS q":                  {true},
		"SELECT 1 FROM ((a AS x) AS y JOIN b ON 1) AS q": {true, false},
		// The outermost alias is the name that counts.
		"SELECT 1 FROM ((a AS x) AS q) AS x":                       {false},
		"SELECT 1 FROM (((a) AS q)) AS A":                          {false},
		"SELECT 1 FROM ((a AS x) AS x) AS q":                       {true},
		"SELECT 1 FROM (((a AS x) AS q) AS x) AS r":                {true},
		"SELECT 1 FROM ((a AS x) AS q JOIN b ON 1) AS x":           {true, false},
		"SELECT 1 FROM (a AS x) AS X":                              {false},
		"SELECT 1 FROM (a) AS a":                                   {false},
		"SELECT 1 FROM (a AS x)":                                   {false},
		"SELECT 1 FROM (a JOIN b ON 1) AS q":                       {false, false},
		"SELECT 1 FROM ((a JOIN b ON 1)) AS q":                     {false, false},
		"SELECT 1 FROM b LEFT JOIN (a AS x) AS q ON 1 JOIN c ON 1": {false, true, false},
		"SELECT 1 FROM (SELECT 1 FROM a) AS q":                     {false},
	} {
		var got []bool
		for _, r := range parse(t, sql).Relations() {
			got = append(got, r.JoinAliasHidden)
		}
		if !slices.Equal(got, want) {
			t.Errorf("%s: got %v, want %v", sql, got, want)
		}
	}
}

func TestRelations_JoinAliased(t *testing.T) {
	for sql, want := range map[string][]bool{
		"SELECT 1 FROM a JOIN (b JOIN (c) ON 1) AS q ON 1 JOIN d ON 1": {false, true, true, false},
		"SELECT 1 FROM (a) AS q":               {true},
		"SELECT 1 FROM (a JOIN b)":             {false, false},
		"SELECT 1 FROM (SELECT 1 FROM a) AS q": {false}, // Relations reports this alias
	} {
		var got []bool
		for _, r := range parse(t, sql).Relations() {
			got = append(got, r.JoinAliased)
		}
		if !slices.Equal(got, want) {
			t.Errorf("%s: got %v, want %v", sql, got, want)
		}
	}
}
