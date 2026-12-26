package mysql

import (
	"cmp"
	"slices"
	"strings"
	"testing"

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
		{"operand", "avg(s.m)"},
		{"binary left", "avg(s.m) + 1"},
		{"binary right", "1 + avg(s.m)"},
		{"unary", "-avg(s.m)"},
		{"not", "NOT avg(s.m)"},
		{"parentheses", "(avg(s.m))"},
		{"function argument", "coalesce(1, avg(s.m))"},
		{"row value", "(1, avg(s.m)) = (1, 2)"},
		{"IN list", "1 IN (2, avg(s.m))"},
		{"IN operand", "avg(s.m) IN (1)"},
		{"case operand", "CASE avg(s.m) WHEN 1 THEN 2 END"},
		{"case condition", "CASE WHEN avg(s.m) THEN 2 END"},
		{"case body", "CASE WHEN 1 THEN avg(s.m) END"},
		{"case else", "CASE WHEN 1 THEN 2 ELSE avg(s.m) END"},
		{"is not null", "avg(s.m) IS NOT NULL"},
		{"like", "avg(s.m) LIKE 'a' ESCAPE 'b'"},
		{"between operand", "avg(s.m) BETWEEN 1 AND 2"},
		{"between low", "1 BETWEEN avg(s.m) AND 3"},
		{"between high", "1 BETWEEN 0 AND avg(s.m)"},
		{"window argument", "sum(avg(s.m)) OVER ()"},
		{"over partition", "sum(1) OVER (PARTITION BY avg(s.m))"},
		{"over order by", "sum(1) OVER (ORDER BY avg(s.m))"},
		{"over frame start", "sum(1) OVER (ORDER BY 1 RANGE BETWEEN INTERVAL avg(s.m) DAY PRECEDING AND CURRENT ROW)"},
		{"over frame end", "sum(1) OVER (ORDER BY 1 RANGE BETWEEN CURRENT ROW AND INTERVAL avg(s.m) DAY FOLLOWING)"},
		{"cast", "CAST(avg(s.m) AS CHAR)"},
		{"convert", "CONVERT(avg(s.m), CHAR)"},
		{"convert using", "CONVERT(avg(s.m) USING utf8mb4)"},
		{"collate", "avg(s.m) COLLATE utf8mb4_bin"},
		{"is null", "avg(s.m) IS NULL"},
		{"is true", "avg(s.m) IS TRUE"},
		{"like pattern", "'a' LIKE avg(s.m)"},
		{"regexp", "avg(s.m) REGEXP 'a'"},
		{"regexp pattern", "'a' REGEXP avg(s.m)"},
		{"compare subquery operand", "avg(s.m) > ALL (SELECT 1)"},
		{"in subquery operand", "avg(s.m) IN (SELECT 1)"},
		{"variable", "@v := avg(s.m)"},
		{"interval", "NOW() + INTERVAL avg(s.m) DAY"},
		{"trim", "TRIM(LEADING 'a' FROM avg(s.m))"},
		{"extract", "EXTRACT(YEAR FROM avg(s.m))"},
		{"substring", "SUBSTRING(avg(s.m) FROM 1 FOR 2)"},
		{"position", "POSITION('a' IN avg(s.m))"},
		{"match against", "MATCH (s.x) AGAINST (avg(s.m))"},
		{"schema function argument", "db.f(avg(s.m))"},
		{"json arrow", "json_extract(avg(s.m), '$.a')"},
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
		{"select list", "SELECT sum(s.m) FROM s", []string{"s.m"}},
		{"having", "SELECT 1 FROM s GROUP BY 1 HAVING sum(s.m) > 0", []string{"s.m"}},
		{"order by", "SELECT 1 FROM s GROUP BY 1 ORDER BY sum(s.m)", []string{"s.m"}},
		{"named window", "SELECT 1 FROM s WINDOW w AS (PARTITION BY sum(s.m))", []string{"s.m"}},
		{"where, not after grouping", "SELECT 1 FROM s WHERE (SELECT sum(s.m)) > 0", []string{}},
		{"the statement's derived table", "SELECT 1 FROM (SELECT sum(s.m) FROM s) AS d", []string{}},
		{"the statement's CTE", "WITH c AS (SELECT sum(s.m) FROM s) SELECT 1 FROM c", []string{}},
		{"set operation", "SELECT sum(s.m) FROM s UNION SELECT 1", []string{}},
		{"window function", "SELECT sum(s.m) OVER (), row_number() OVER () FROM s", []string{}},
		{"star argument", "SELECT count(*) FROM s", []string{""}},
		{"several", "SELECT sum(s.m) + count(n), max(s.o) FROM s", []string{"s.m", "n", "s.o"}},
		{"subquery", "SELECT (SELECT sum(s.m) FROM t) FROM s", []string{"s.m [t]"}},
		{"exists", "SELECT EXISTS (SELECT sum(s.m) FROM t) FROM s", []string{"s.m [t]"}},
		{"in subquery", "SELECT 1 IN (SELECT sum(s.m) FROM t) FROM s", []string{"s.m [t]"}},
		{"subquery argument", "SELECT count((SELECT s.m FROM t)) FROM s", []string{"+sub"}},
		{"after a subquery argument", "SELECT count((SELECT t.x FROM t) + s.m) FROM s", []string{"s.m +sub"}},
		{"subquery where", "SELECT (SELECT 1 FROM t WHERE sum(s.m)) FROM s", []string{"s.m [t]"}},
		{"subquery group by", "SELECT (SELECT 1 FROM t GROUP BY sum(s.m)) FROM s", []string{"s.m [t]"}},
		{"subquery having", "SELECT (SELECT 1 FROM t GROUP BY 1 HAVING sum(s.m)) FROM s", []string{"s.m [t]"}},
		{"subquery order by", "SELECT (SELECT 1 FROM t ORDER BY sum(s.m)) FROM s", []string{"s.m [t]"}},
		{"subquery named window", "SELECT (SELECT 1 FROM t WINDOW w AS (ORDER BY sum(s.m))) FROM s", []string{"s.m [t]"}},
		{"subquery on", "SELECT (SELECT 1 FROM t JOIN u ON sum(s.m)) FROM s", []string{"s.m [t u]"}},
		{"on after a derived table", "SELECT (SELECT 1 FROM t JOIN (SELECT 1 AS x FROM u) AS d ON sum(s.m)) FROM s", []string{"s.m [t d]"}},
		{"on in a derived table", "SELECT (SELECT 1 FROM t JOIN (SELECT 1 FROM u JOIN v ON sum(s.m)) AS d ON count(s.n)) FROM s", []string{"s.m [u v]", "s.n [t d]"}},
		{"on in a parenthesized join", "SELECT (SELECT 1 FROM (t JOIN u ON sum(s.m)) JOIN v ON 1 = 1) FROM s", []string{"s.m [t u v]"}},
		{"derived table in a subquery", "SELECT (SELECT 1 FROM t JOIN (SELECT sum(s.m) FROM u) AS d ON 1 = 1) FROM s", []string{"s.m [u]"}},
		{"two levels", "SELECT (SELECT (SELECT sum(s.m) FROM u) FROM t) FROM s", []string{"s.m [t] [u]"}},
		{"union branches", "SELECT (SELECT sum(s.m) FROM t UNION SELECT count(s.n) FROM u) FROM s", []string{"s.m [t]", "s.n [u]"}},
		{"having alone", "SELECT s.x FROM s HAVING sum(s.m) > 0", []string{"s.m"}},
		{"count distinct", "SELECT count(DISTINCT s.m, s.n) FROM s", []string{"s.m s.n"}},
		{"group_concat order by", "SELECT group_concat(s.m ORDER BY s.n) FROM s", []string{"s.m s.n"}},
		{"st_collect", "SELECT ST_COLLECT(s.m), db.st_collect(s.n) FROM s", []string{"s.m"}},
		{"a window's columns are no arguments", "SELECT sum(s.m), sum(s.n) OVER (PARTITION BY s.p) FROM s", []string{"s.m"}},
		{"schema-qualified column", "SELECT (SELECT sum(db.s.m) FROM t) FROM s", []string{"db.s.m [t]"}},
		{"DEFAULT names a column", "SELECT (SELECT sum(DEFAULT(s.m)) FROM t) FROM s", []string{"s.m [t]"}},
		{"compare subquery", "SELECT 1 > ANY (SELECT sum(s.m) FROM t) FROM s", []string{"s.m [t]"}},
		{"parenthesized branches", "SELECT (SELECT 1 UNION (SELECT sum(s.m) FROM t ORDER BY count(s.n)) ORDER BY 1) FROM s", []string{"s.m [t]", "s.n [t]"}},
		{"siblings four levels down", "SELECT (SELECT (SELECT (SELECT (SELECT sum(s.m) FROM w) + (SELECT count(s.n) FROM x) FROM v) FROM u) FROM t) FROM s", []string{"s.m [t] [u] [v] [w]", "s.n [t] [u] [v] [x]"}},
		{"with on a parenthesized union", "SELECT (SELECT 0 UNION (WITH c AS (SELECT 1) SELECT 1 FROM t UNION SELECT sum(s.m) FROM u)) FROM s", []string{"s.m [with c] [u]"}},
		{"order by of a union", "SELECT (SELECT 1 FROM t UNION SELECT 2 ORDER BY sum(s.m)) FROM s", []string{"s.m"}},
		{"order by of a parenthesized union", "SELECT (SELECT 0 UNION (SELECT 1 UNION SELECT 2 ORDER BY sum(s.m))) FROM s", []string{"s.m"}},
		{"values rows", "SELECT (SELECT 1 FROM (VALUES ROW(1, sum(s.m)), ROW(count(s.n), 2)) AS v) FROM s", []string{"s.m []", "s.n []"}},
		{"lateral", "SELECT (SELECT 1 FROM t, LATERAL (SELECT sum(s.m)) AS d) FROM s", []string{"s.m []"}},
		{"using names no argument", "SELECT sum(s.m), (SELECT count(*) FROM t JOIN u USING (id)) FROM s", []string{"s.m", "[t u]"}},
		{"with", "SELECT (WITH c AS (SELECT sum(s.m)), d AS (SELECT count(s.n)) SELECT max(s.o) FROM t) FROM s", []string{"s.m [] []", "s.n [with c] []", "s.o [with c with d] [t]"}},
		{"with recursive", "SELECT (WITH RECURSIVE c AS (SELECT sum(s.m)), d AS (SELECT 1) SELECT 1 FROM t) FROM s", []string{"s.m [with c with d] []"}},
		{"with on a union", "SELECT (WITH c AS (SELECT 1) SELECT sum(s.m) FROM t UNION SELECT count(s.n) FROM u) FROM s", []string{"s.m [with c] [t]", "s.n [with c] [u]"}},
		{"with in a derived table", "SELECT (SELECT 1 FROM (WITH c AS (SELECT 1) SELECT sum(s.m) FROM t) AS d) FROM s", []string{"s.m [with c] [t]"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := callsOf(parse(t, tc.sql).Aggregates()); !slices.Equal(got, tc.want) {
				t.Errorf("%s:\ngot  %q\nwant %q", tc.sql, got, tc.want)
			}
		})
	}
}

func TestHasStrayAggregate(t *testing.T) {
	for _, tc := range []struct {
		sql  string
		want bool
	}{
		{"SELECT (SELECT 1 FROM t WHERE count(*) > 0) FROM s", true},
		{"SELECT (SELECT 1 FROM t WHERE 1 = 1 + max(1)) FROM s", true},
		{"SELECT (SELECT 1 FROM t WHERE st_collect(1)) FROM s", true},
		{"SELECT (SELECT 1 FROM t WHERE count((SELECT u.x FROM u))) FROM s", true},
		{"SELECT (SELECT 1 FROM t JOIN u ON count(*) > 0) FROM s", true},
		{"SELECT (SELECT 1 FROM t LEFT JOIN (u JOIN v ON count(*) > 0) ON 1 = 1) FROM s", true},
		{"SELECT (VALUES ROW(1, count(*))) FROM s", true},
		{"SELECT s.x FROM s HAVING EXISTS (SELECT 1 FROM t WHERE count(*) > 0)", true},
		{"SELECT 1 FROM s ORDER BY (SELECT 1 FROM t WHERE count(*) > 0)", true},
		{"SELECT 1 FROM s GROUP BY (SELECT 1 FROM t WHERE count(*) > 0)", true},
		{"SELECT 1 FROM s WHERE (SELECT 1 FROM t WHERE count(*) > 0)", true},
		{"SELECT (SELECT 1 UNION SELECT 1 FROM t WHERE count(*) > 0) FROM s", true},
		{"SELECT 1 FROM (SELECT (SELECT 1 FROM t WHERE count(*) > 0) FROM s) AS d", true},
		{"WITH c AS (SELECT 1 FROM t WHERE count(*) > 0) SELECT (SELECT 1 FROM c) FROM s", true},
		{"WITH c AS (SELECT (SELECT 1 FROM t WHERE count(*) > 0)) SELECT (SELECT 1 FROM c) FROM s", true},
		{"SELECT (WITH c AS (SELECT 1 FROM t WHERE count(*) > 0) SELECT 1 FROM c) FROM s", true},
		{"SELECT (SELECT 1 FROM t WHERE (SELECT max(u.x) FROM u) > 0 AND count(*) > 0) FROM s", true},
		{"SELECT (SELECT max(t.x) FROM t WHERE count(*) > 0), count(*) FROM s", true},

		{"SELECT count(*), (SELECT count(*) FROM t WHERE t.x = 1) FROM s", false},
		{"SELECT (SELECT 1 FROM t WHERE max(s.m) > 0) FROM s", false}, // see Aggregates
		{"SELECT (SELECT 1 FROM t WHERE (SELECT count(*) FROM u GROUP BY count(*) HAVING count(*) > 0 ORDER BY count(*)) > 0) FROM s", false},
		{"SELECT (SELECT 1 FROM t JOIN u ON (SELECT count(*) FROM v) > 0) FROM s", false},
		{"SELECT (SELECT 1 FROM t JOIN (SELECT count(*) AS n FROM u) AS d ON d.n > 0) FROM s", false},
		{"SELECT 1 FROM s WHERE s.x = 1 GROUP BY s.x HAVING count(*) > 1 ORDER BY count(*)", false},
		{"UPDATE s SET x = 1 WHERE x = 2", false},
	} {
		if got := parse(t, tc.sql).(dialect.StrayAggregator).HasStrayAggregate(); got != tc.want {
			t.Errorf("%s: got %v, want %v", tc.sql, got, tc.want)
		}
	}
}
