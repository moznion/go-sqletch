//go:build devdb

package e2e_test

import (
	"context"
	"slices"
	"testing"

	"github.com/moznion/go-sqletch/internal/ast"
	"github.com/moznion/go-sqletch/internal/dialect"
	"github.com/moznion/go-sqletch/internal/dialect/mysql"
	"github.com/moznion/go-sqletch/internal/dialect/postgres"
	"github.com/moznion/go-sqletch/internal/nullability"
)

// A LATERAL body can return a column of an outer relation. In every case the
// server returns NULL in the column named null, which therefore must be
// judged nullable, and the column named notNull must be judged non-null; the
// unit table is internal/nullability/lateral_test.go.

const lateralSchemaSQL = `
CREATE TABLE ta (id INTEGER NOT NULL PRIMARY KEY, n INTEGER NOT NULL, r INTEGER);
CREATE TABLE tb (id INTEGER NOT NULL PRIMARY KEY, n INTEGER NOT NULL, r INTEGER);
CREATE TABLE tc (id INTEGER NOT NULL PRIMARY KEY, n INTEGER NOT NULL, r INTEGER);
`

var lateralSeed = []string{
	"INSERT INTO ta VALUES (1, 0, 1), (2, 1, NULL), (3, 1, 9)",
	"INSERT INTO tb VALUES (1, 1, 7), (4, 0, 2)",
	"INSERT INTO tc VALUES (2, 5, 1), (3, 6, NULL)",
}

type lateralCase struct{ name, sql, null, notNull string }

// Accepted by PostgreSQL and MySQL.
var lateralCases = []lateralCase{
	{name: "null-extended item", null: "v",
		sql: "SELECT l.n AS v FROM ta LEFT JOIN LATERAL (SELECT DISTINCT ta.n FROM tb WHERE tb.id = ta.id) AS l ON 1 = 1"},
	{name: "body without a FROM", null: "v",
		sql: "SELECT l.n AS v FROM ta LEFT JOIN LATERAL (SELECT ta.n) AS l ON 1 = 0"},
	{name: "bare name", null: "v",
		sql: "SELECT l.n AS v FROM ta LEFT JOIN LATERAL (SELECT DISTINCT n) AS l ON 1 = 0"},
	{name: "outer IS NOT NULL filter", null: "v",
		sql: "SELECT l.r AS v FROM ta LEFT JOIN LATERAL (SELECT DISTINCT ta.r) AS l ON 1 = 0 WHERE ta.r IS NOT NULL"},
	{name: "outer derived table", null: "v",
		sql: "SELECT l.n AS v FROM (SELECT DISTINCT x.n FROM ta AS x) AS d LEFT JOIN LATERAL (SELECT DISTINCT d.n FROM tb) AS l ON 1 = 0"},
	{name: "outer null-extended relation", null: "v",
		sql: "SELECT l.n AS v FROM ta LEFT JOIN tb ON tb.id = ta.id JOIN LATERAL (SELECT DISTINCT tb.n) AS l ON 1 = 1"},
	{name: "outer CTE", null: "v",
		sql: "WITH c AS (SELECT DISTINCT x.n FROM ta AS x) SELECT l.n AS v FROM c LEFT JOIN LATERAL (SELECT DISTINCT c.n) AS l ON 1 = 0"},
	{name: "outer LATERAL item", null: "v",
		sql: "SELECT l2.n AS v FROM ta JOIN LATERAL (SELECT ta.n) AS l1 ON 1 = 1 LEFT JOIN LATERAL (SELECT l1.n) AS l2 ON 1 = 0"},
	{name: "derived table in a LATERAL body", null: "v",
		sql: "SELECT l.n AS v FROM ta JOIN LATERAL (SELECT q.n FROM tc LEFT JOIN (SELECT ta.n FROM tb) AS q ON 1 = 0) AS l ON 1 = 1"},
	{name: "CTE in a LATERAL body", null: "v",
		sql: "SELECT l.n AS v FROM ta JOIN LATERAL (WITH c AS (SELECT ta.n FROM tb) SELECT c.n FROM tc LEFT JOIN c ON 1 = 0) AS l ON 1 = 1"},
	{name: "nested LATERAL, two levels out", null: "v",
		sql: "SELECT l.n AS v FROM ta JOIN LATERAL (SELECT m.n FROM tc LEFT JOIN LATERAL (SELECT ta.n) AS m ON 1 = 0) AS l ON 1 = 1"},
	{name: "nested LATERAL, one level out", null: "v",
		sql: "SELECT l.n AS v FROM ta JOIN LATERAL (SELECT m.n FROM tc LEFT JOIN LATERAL (SELECT tc.n) AS m ON 1 = 0) AS l ON 1 = 1"},
	{name: "positive: correlated filter", null: "v", notNull: "n",
		sql: "SELECT ta.n, l.n AS v FROM ta LEFT JOIN LATERAL (SELECT DISTINCT tb.n FROM tb WHERE tb.id = ta.id) AS l ON 1 = 1"},
	{name: "positive: aggregate over a bare name", null: "v", notNull: "n",
		sql: "SELECT ta.n, l.m AS v FROM ta LEFT JOIN LATERAL (SELECT max(n) AS m FROM tb WHERE tb.id = ta.id) AS l ON 1 = 1"},
}

var postgresLateralCases = []lateralCase{
	{name: "bare name of a column merged outside", null: "v",
		sql: "SELECT l.id AS v FROM ta JOIN tb USING (id) LEFT JOIN LATERAL (SELECT id) AS l ON 1 = 0"},
	{name: "schema-qualified name", null: "v",
		sql: "SELECT l.n AS v FROM ta LEFT JOIN LATERAL (SELECT public.ta.n) AS l ON false"},
	{name: "star", null: "v",
		sql: "SELECT l.n AS v FROM ta LEFT JOIN LATERAL (SELECT ta.*) AS l ON false"},
	{name: "field of the row", null: "v",
		sql: "SELECT l.n AS v FROM ta LEFT JOIN LATERAL (SELECT (ta).n) AS l ON false"},
	{name: "field of the expanded row", null: "v",
		sql: "SELECT l.n AS v FROM ta LEFT JOIN LATERAL (SELECT (ta.*).n) AS l ON false"},
	{name: "star of the row", null: "v",
		sql: "SELECT l.n AS v FROM ta LEFT JOIN LATERAL (SELECT (ta).*) AS l ON false"},
	{name: "function notation", null: "v",
		sql: "SELECT l.n AS v FROM ta LEFT JOIN LATERAL (SELECT n(ta)) AS l ON false"},
	{name: "function notation over the expanded row", null: "v",
		sql: "SELECT l.n AS v FROM ta LEFT JOIN LATERAL (SELECT n(ta.*)) AS l ON false"},
	{name: "cast to its own type", null: "v",
		sql: "SELECT l.n AS v FROM ta LEFT JOIN LATERAL (SELECT ta.n::integer AS n) AS l ON false"},
	{name: "row cast to its own type", null: "v",
		sql: "SELECT l.n AS v FROM ta LEFT JOIN LATERAL (SELECT (ta::ta).n) AS l ON false"},
	{name: "FULL JOIN", null: "v",
		sql: "SELECT l.n AS v FROM ta CROSS JOIN (tb FULL JOIN LATERAL (SELECT ta.n FROM tc) AS l ON false)"},
	{name: "RIGHT JOIN", null: "v",
		sql: "SELECT l.n AS v FROM ta CROSS JOIN (LATERAL (SELECT ta.n FROM tc) AS l RIGHT JOIN tb ON false)"},
	{name: "grouping sets", null: "v",
		sql: "SELECT l.n AS v FROM ta JOIN LATERAL (SELECT ta.n FROM tb GROUP BY ROLLUP (ta.n)) AS l ON true"},
	{name: "grouping sets over a derived table", null: "v",
		sql: "SELECT l.n AS v FROM ta JOIN LATERAL (SELECT q.n FROM (SELECT ta.n FROM tb) AS q GROUP BY ROLLUP (q.n)) AS l ON true"},
	{name: "grouping sets over a CTE", null: "v",
		sql: "SELECT l.n AS v FROM ta JOIN LATERAL (WITH c AS (SELECT ta.n FROM tb) SELECT q.n FROM (SELECT c.n FROM c GROUP BY ROLLUP (c.n)) AS q) AS l ON true"},
	{name: "recursive list in a LATERAL body", null: "v",
		sql: "SELECT l.n AS v FROM ta JOIN LATERAL (WITH RECURSIVE c AS (SELECT ta.n FROM tb) SELECT c.n FROM tc LEFT JOIN c ON false) AS l ON true"},
	{name: "recursive list reads a later CTE", null: "v",
		sql: "SELECT l.n AS v FROM ta JOIN LATERAL (WITH RECURSIVE d AS (SELECT c.n FROM tc LEFT JOIN c ON false), c AS (SELECT ta.n) SELECT d.n FROM d) AS l ON true"},
	{name: "item named like one that a join alias hides", null: "v",
		sql: "SELECT l.n AS v FROM ((SELECT 1 AS one) AS l JOIN tb ON true) AS j CROSS JOIN ta LEFT JOIN LATERAL (SELECT ta.n) AS l ON false"},
	{name: "a column list renames the body's own column", null: "v",
		sql: "SELECT l.n AS v FROM ta LEFT JOIN LATERAL (SELECT n FROM tb AS x(i, m, r)) AS l ON false"},
	{name: "derived table named like one that a join alias hides", null: "v",
		sql: "SELECT l.n AS v FROM ta LEFT JOIN LATERAL (SELECT n FROM ((SELECT tb.n FROM tb) AS q JOIN tc ON true) AS j(a, b, c, d) CROSS JOIN (SELECT 1 AS one) AS q) AS l ON false"},
	{name: "a CTE's column list renames the body's own column", null: "v",
		sql: "WITH c(m) AS (SELECT tb.n FROM tb) SELECT l.n AS v FROM ta LEFT JOIN LATERAL (SELECT n FROM c) AS l ON false"},
	{name: "a join alias hides the body's own relation", null: "v",
		sql: "SELECT l.n AS v FROM ta LEFT JOIN LATERAL (SELECT ta.n FROM (tb AS ta JOIN tc ON true) AS j) AS l ON false"},
	{name: "outer join alias", null: "v",
		sql: "SELECT l.v FROM (ta JOIN tb ON true) AS j(k, v) LEFT JOIN LATERAL (SELECT j.v) AS l ON false"},
	{name: "outer USING alias", null: "v",
		sql: "SELECT l.id AS v FROM ta JOIN tb USING (id) AS j LEFT JOIN LATERAL (SELECT j.id) AS l ON false"},
	{name: "outer column list", null: "v",
		sql: "SELECT l.v FROM ta AS x(k, v) LEFT JOIN LATERAL (SELECT v) AS l ON false"},
	{name: "positive: outer column of an inner-joined item", notNull: "v",
		sql: "SELECT l.n AS v FROM ta JOIN LATERAL (SELECT ta.n FROM tb) AS l ON true"},
	{name: "positive: outer column that a filter covers", notNull: "v",
		sql: "SELECT l.r AS v FROM ta JOIN LATERAL (SELECT ta.r FROM tb) AS l ON true WHERE ta.r IS NOT NULL"},
	{name: "positive: set operation of outer columns", null: "v", notNull: "n",
		sql: "SELECT ta.n, l.m AS v FROM ta LEFT JOIN LATERAL (SELECT ta.n AS m UNION ALL SELECT ta.id) AS l ON false"},
	{name: "positive: grouping sets over the body's own column", null: "v", notNull: "n",
		sql: "SELECT ta.n, l.n AS v FROM ta JOIN LATERAL (SELECT tb.n FROM tb GROUP BY ROLLUP (tb.n)) AS l ON true"},
}

// runLateralCases describes, judges and executes each case. exec returns,
// per row, which columns are NULL.
func runLateralCases(t *testing.T, cases []lateralCase, p dialect.LexerProfile, fe dialect.Frontend, o dialect.Oracle,
	exec func(t *testing.T, sql string) [][]bool) {

	t.Helper()
	ctx := context.Background()
	cat, err := o.Snapshot(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			desc, err := o.Describe(ctx, tc.sql)
			if err != nil {
				t.Fatalf("describe: %v", err)
			}
			tree, err := fe.Parse(tc.sql)
			if err != nil {
				t.Fatal(err)
			}
			verdicts := nullability.AnalyzeVerdicts(p, tree, ast.Rendering{SQL: tc.sql}, desc, cat, nil)
			rows := exec(t, tc.sql)
			if len(rows) == 0 {
				t.Fatal("the engine returned no rows; the case proves nothing")
			}
			sawNull := make([]bool, len(desc.Columns))
			for _, row := range rows {
				for i, null := range row {
					sawNull[i] = sawNull[i] || null
				}
			}
			requireNull(t, tc.null, desc, sawNull)
			for i, v := range verdicts {
				if !v.Nullable && sawNull[i] {
					t.Errorf("SOUNDNESS VIOLATION: column %q claimed non-nullable (%s) but execution returned NULL", desc.Columns[i].Name, v.Reason)
				}
				if v.Nullable && desc.Columns[i].Name == tc.notNull {
					t.Errorf("column %q is judged nullable (%s)", tc.notNull, v.Reason)
				}
			}
		})
	}
}

func TestLateralOuterColumn_Postgres(t *testing.T) {
	conn, ctx := acquireWithSchema(t, lateralSchemaSQL)
	for _, s := range lateralSeed {
		if _, err := conn.Exec(ctx, s); err != nil {
			t.Fatal(err)
		}
	}
	runLateralCases(t, slices.Concat(lateralCases, postgresLateralCases), postgres.Profile{}, postgres.Frontend{}, postgres.NewOracle(conn),
		func(t *testing.T, sql string) [][]bool {
			rows, err := conn.Query(ctx, sql)
			if err != nil {
				t.Fatal(err)
			}
			defer rows.Close()
			var out [][]bool
			for rows.Next() {
				vals, err := rows.Values()
				if err != nil {
					t.Fatal(err)
				}
				row := make([]bool, len(vals))
				for i, v := range vals {
					row[i] = v == nil
				}
				out = append(out, row)
			}
			if err := rows.Err(); err != nil {
				t.Fatal(err)
			}
			return out
		})
}

func TestLateralOuterColumn_MySQL(t *testing.T) {
	conn, _ := acquireMySQLWithSchema(t, lateralSchemaSQL)
	for _, s := range lateralSeed {
		if _, err := conn.Execute(s); err != nil {
			t.Fatal(err)
		}
	}
	runLateralCases(t, lateralCases, mysql.Profile{}, mysql.Frontend{}, mysql.NewOracle(conn),
		func(t *testing.T, sql string) [][]bool {
			res, err := conn.Execute(sql)
			if err != nil {
				t.Fatal(err)
			}
			defer res.Close()
			var out [][]bool
			for _, vals := range res.Values {
				row := make([]bool, len(vals))
				for i := range vals {
					row[i] = vals[i].Value() == nil
				}
				out = append(out, row)
			}
			return out
		})
}
