//go:build devdb

package e2e_test

import (
	"context"
	"slices"
	"testing"

	"github.com/jackc/pgx/v5"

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
	{name: "beside an aggregate without GROUP BY", null: "v",
		sql: "SELECT l.n AS v FROM ta LEFT JOIN LATERAL (SELECT ta.n, count(*) AS k FROM tb WHERE 1 = 0) AS l ON 1 = 0"},
	{name: "filter on a name merged with the returned column", null: "v",
		sql: "SELECT l.r AS v FROM ta LEFT JOIN LATERAL (SELECT DISTINCT ta.r FROM tb WHERE 1 = 0) AS l USING (r) WHERE r IS NOT NULL"},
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
	{name: "later relation named like the outer one, beside unnamed items", null: "v",
		sql: "SELECT x.v FROM ta, LATERAL (SELECT v FROM tc LEFT JOIN LATERAL (SELECT ta.n AS v) ON false, tb AS ta, (SELECT 1 AS one)) AS x"},
	{name: "later relation named like the outer one, beside an unnamed function", null: "v",
		sql: "SELECT x.v FROM ta, LATERAL (SELECT v FROM tc LEFT JOIN LATERAL (SELECT ta.n AS v) ON false, tb AS ta, generate_series(1, 1)) AS x"},
	{name: "later relation named like the outer one, IS NOT NULL filter", null: "v",
		sql: "SELECT x.v FROM ta, LATERAL (SELECT v FROM tc LEFT JOIN LATERAL (SELECT ta.r AS v) ON false, tb AS ta, (SELECT 1 AS one)) AS x WHERE ta.r IS NOT NULL"},
	{name: "later relation named like the outer one, grouping sets", null: "v",
		sql: "SELECT x.v FROM ta, LATERAL (SELECT v FROM LATERAL (SELECT ta.n AS v FROM tc GROUP BY ROLLUP (ta.n)), tb AS ta, (SELECT 1 AS one)) AS x"},
	{name: "later derived table named like the outer one", null: "v",
		sql: "SELECT x.v FROM ta, LATERAL (SELECT v FROM tc LEFT JOIN LATERAL (SELECT ta.n AS v) ON false, (SELECT tb.n FROM tb) AS ta, (SELECT 1 AS one)) AS x"},
	{name: "later relation named like the outer one, item name hidden by a join alias", null: "v",
		sql: "SELECT x.v FROM ta, LATERAL (SELECT j.v FROM (LATERAL (SELECT ta.n AS v FROM tc GROUP BY ROLLUP (ta.n)) AS l CROSS JOIN tc) AS j, tb AS ta, (SELECT 1 AS one) AS l) AS x"},
	{name: "later relation named like the outer one, three items of one name", null: "v",
		sql: "SELECT x.v FROM ta, LATERAL (SELECT j.v FROM (tc LEFT JOIN LATERAL (SELECT ta.n AS v) AS l ON false) AS j, tb AS ta, (tc AS c2 CROSS JOIN (SELECT 2 AS two) AS l) AS k, (SELECT 1 AS one) AS l) AS x"},
	{name: "item named like the relation its body reads", null: "v",
		sql: "SELECT x.v FROM ta AS l JOIN LATERAL (SELECT l.n AS v FROM tc LEFT JOIN LATERAL (SELECT l.n) AS l ON false) AS x ON true"},
	{name: "function named like a derived table that a join alias hides", null: "v",
		sql: "SELECT l.n AS v FROM ta LEFT JOIN LATERAL (SELECT n FROM ((SELECT tb.n FROM tb) AS q JOIN tc ON true) AS j(a, b, c, d) CROSS JOIN generate_series(1, 1) AS q) AS l ON false"},
	{name: "recursive list reads a later CTE named like a table", null: "v",
		sql: "SELECT l.n AS v FROM ta JOIN LATERAL (WITH RECURSIVE d AS (SELECT n FROM tb), tb AS (SELECT 1 AS m) SELECT q.n FROM tc LEFT JOIN d AS q ON false) AS l ON true"},
	{name: "recursive list reads a later CTE named like an outer one", null: "v",
		sql: "WITH c AS (SELECT tb.n FROM tb) SELECT l.n AS v FROM ta JOIN LATERAL (WITH RECURSIVE d AS (SELECT n FROM c), c AS (SELECT 1 AS m) SELECT q.n FROM tc LEFT JOIN d AS q ON false) AS l ON true"},
	{name: "alias on a star of the body's own derived table", null: "v",
		sql: "SELECT l.n AS v FROM ta LEFT JOIN LATERAL (SELECT n FROM (SELECT (w).* AS n FROM (SELECT 1 AS k) AS w) AS q) AS l ON false"},
	{name: "schema-qualified name beside a table of another schema", null: "v",
		sql: "SELECT l.n AS v FROM ta LEFT JOIN LATERAL (SELECT public.ta.n FROM s2.ta) AS l ON false"},
	{name: "schema-qualified name below a table of another schema", null: "v",
		sql: "SELECT l.n AS v FROM ta JOIN LATERAL (SELECT m.n FROM s2.ta LEFT JOIN LATERAL (SELECT public.ta.n) AS m ON false) AS l ON true"},
	{name: "positive: CTE beside a function without a column list", null: "v", notNull: "n",
		sql: "WITH r AS (SELECT o.id, o.n FROM ta AS o) SELECT r.n, e.v FROM r LEFT JOIN LATERAL (SELECT value AS v FROM jsonb_array_elements('[]'::jsonb)) AS e ON true"},
	{name: "positive: CTE beside a function", null: "v", notNull: "n",
		sql: "WITH r AS (SELECT o.id, o.n FROM ta AS o) SELECT r.n, e.v FROM r LEFT JOIN LATERAL (SELECT v FROM generate_series(1, r.n) AS g(v)) AS e ON true"},
	{name: "positive: derived table beside a function", null: "v", notNull: "n",
		sql: "SELECT r.n, e.v FROM (SELECT o.id, o.n FROM ta AS o) AS r LEFT JOIN LATERAL (SELECT v FROM generate_series(1, r.n) AS g(v)) AS e ON true"},
	{name: "positive: derived table beside VALUES", null: "v", notNull: "n",
		sql: "SELECT r.n, e.v FROM (SELECT o.id, o.n FROM ta AS o) AS r LEFT JOIN LATERAL (SELECT v FROM (VALUES (1), (2)) AS w(v) WHERE v < r.n) AS e ON true"},
	{name: "positive: CTE with a column list beside a function", null: "v", notNull: "n",
		sql: "WITH r(id, n) AS (SELECT o.id, o.n FROM ta AS o) SELECT r.n, e.v FROM r LEFT JOIN LATERAL (SELECT v FROM generate_series(1, r.n) AS g(v)) AS e ON true"},
	{name: "positive: the body's own CTE has a column list", null: "v", notNull: "n",
		sql: "WITH a AS (SELECT id, n FROM ta), b(id, v) AS (SELECT id, n FROM tb) SELECT a.n, l.v FROM a LEFT JOIN LATERAL (SELECT v FROM b WHERE b.id = a.id) AS l ON true"},
	{name: "positive: the body's own recursive CTE has a column list", null: "v", notNull: "n",
		sql: "SELECT r.n, l.v FROM (SELECT o.* FROM ta AS o) AS r LEFT JOIN LATERAL (WITH RECURSIVE b(v) AS (SELECT 5 UNION ALL SELECT v + 1 FROM b WHERE v < 6) SELECT v FROM b WHERE v < r.n) AS l ON true"},
	{name: "filter on a name of the outer relation's column list", null: "v",
		sql: "SELECT l.v FROM ta AS x(id, r, n) JOIN LATERAL (SELECT x.n AS v FROM tb) AS l ON true WHERE x.r IS NOT NULL"},
	{name: "filter on a name of a join group's column list", null: "v",
		sql: "SELECT l.v FROM (ta AS x CROSS JOIN (SELECT 1 AS one) AS e) AS j(id, r, v) JOIN LATERAL (SELECT j.v FROM tb) AS l ON true WHERE r IS NOT NULL"},
	{name: "filter on a new name merged with the returned column", null: "v",
		sql: "SELECT l.k AS v FROM ta AS x(k) LEFT JOIN LATERAL (SELECT x.k FROM tb WHERE false) AS l USING (k) WHERE k IS NOT NULL"},
	{name: "filter beyond the outer relation's column list, null-extended item", null: "v",
		sql: "SELECT l.r AS v FROM ta AS x(k) LEFT JOIN LATERAL (SELECT x.r FROM tb) AS l ON false WHERE x.r IS NOT NULL"},
	{name: "positive: filter beyond the outer relation's column list", notNull: "v",
		sql: "SELECT l.r AS v FROM ta AS x(k) JOIN LATERAL (SELECT x.r FROM tb) AS l ON true WHERE x.r IS NOT NULL"},
	{name: "positive: filter on a name merged with the returned column", notNull: "v",
		sql: "SELECT l.r AS v FROM ta JOIN LATERAL (SELECT ta.r FROM tb) AS l USING (r) WHERE r IS NOT NULL"},
	{name: "positive: outer column beside an aggregate without GROUP BY", notNull: "v",
		sql: "SELECT l.n AS v FROM ta JOIN LATERAL (SELECT ta.n, count(*) AS k FROM tb WHERE false) AS l ON true"},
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
	const dropOther = "DROP SCHEMA IF EXISTS s2 CASCADE" // the reset covers public only
	t.Cleanup(func() {
		if _, err := conn.Exec(ctx, dropOther); err != nil {
			t.Error(err)
		}
	})
	other := []string{dropOther, "CREATE SCHEMA s2", "CREATE TABLE s2.ta (LIKE public.ta)", "INSERT INTO s2.ta VALUES (1, 1, 1)"}
	for _, s := range slices.Concat(other, lateralSeed) {
		if _, err := conn.Exec(ctx, s); err != nil {
			t.Fatal(err)
		}
	}
	runLateralCases(t, slices.Concat(lateralCases, postgresLateralCases), postgres.Profile{}, postgres.Frontend{}, postgres.NewOracle(conn), pgNulls(ctx, conn))
}

// pgNulls executes a statement and returns, per row, which columns are NULL.
func pgNulls(ctx context.Context, conn *pgx.Conn) func(t *testing.T, sql string) [][]bool {
	return func(t *testing.T, sql string) [][]bool {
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
	}
}

// A name without a schema is what the server's search_path finds first, which
// need not be the table of that name in public.
func TestLateralSearchPath_Postgres(t *testing.T) {
	conn, ctx := acquireWithSchema(t, lateralSchemaSQL+`
CREATE TABLE public.pg_am (n INTEGER NOT NULL);
DROP SCHEMA IF EXISTS lateral_path CASCADE;
CREATE SCHEMA lateral_path;
CREATE TABLE lateral_path.tc (id INTEGER NOT NULL);
SET search_path TO lateral_path, public;
`)
	t.Cleanup(func() {
		if _, err := conn.Exec(context.Background(), "DROP SCHEMA lateral_path CASCADE"); err != nil {
			t.Error(err)
		}
	})
	if _, err := conn.Exec(ctx, "INSERT INTO ta VALUES (1, 0, 1); INSERT INTO public.tc VALUES (1, 1, 1)"); err != nil {
		t.Fatal(err)
	}
	runLateralCases(t, []lateralCase{
		{name: "system catalog", null: "v",
			sql: "SELECT l.n AS v FROM ta LEFT JOIN LATERAL (SELECT n FROM pg_am) AS l ON false"},
		{name: "table of an earlier schema", null: "v",
			sql: "SELECT l.n AS v FROM ta LEFT JOIN LATERAL (SELECT n FROM tc) AS l ON false"},
		{name: "positive: qualified name", null: "v", notNull: "n",
			sql: "SELECT ta.n, l.n AS v FROM ta LEFT JOIN LATERAL (SELECT n FROM public.tc) AS l ON false"},
		{name: "positive: one table of the name", null: "v", notNull: "n",
			sql: "SELECT ta.n, l.n AS v FROM ta LEFT JOIN LATERAL (SELECT n FROM tb) AS l ON false"},
	}, postgres.Profile{}, postgres.Frontend{}, postgres.NewOracle(conn), pgNulls(ctx, conn))
}

const lateralCastSchemaSQL = `
CREATE TYPE mood AS ENUM ('a', 'b');
CREATE DOMAIN posint AS integer CHECK (VALUE > 0);
CREATE DOMAIN lower AS text;
CREATE TYPE pair AS (x integer, y integer);
CREATE TABLE ty (
  id integer NOT NULL, d date NOT NULL, s text NOT NULL, f float8 NOT NULL, b bool NOT NULL,
  vc varchar NOT NULL, v5 varchar(5) NOT NULL, c3 char(3) NOT NULL, n5 numeric(5, 2) NOT NULL,
  tz timestamptz NOT NULL, m mood NOT NULL, p posint NOT NULL, lo lower NOT NULL, arr integer[] NOT NULL,
  j jsonb NOT NULL, pr pair NOT NULL
);
CREATE TABLE tb (id integer NOT NULL, k integer);
INSERT INTO ty VALUES (1, '2020-01-01', 's', 1, true, 'v', 'v', 'c', 1, now(), 'a', 1, 'l', '{1}', '{"a": 1}', ROW(1, 2));
INSERT INTO tb VALUES (1, 1);
`

// The items that PostgreSQL attributes to a column of the outer relation, and
// the ones it does not, whatever it makes of them.
func TestLateralAttributedForms_Postgres(t *testing.T) {
	conn, ctx := acquireWithSchema(t, lateralCastSchemaSQL)
	o := postgres.NewOracle(conn)
	cat, err := o.Snapshot(ctx)
	if err != nil {
		t.Fatal(err)
	}
	// A cast to a polymorphic type changes nothing; as a call it takes a string.
	var polymorphic []string
	if err := conn.QueryRow(ctx, "SELECT array_agg(quote_ident(typname) || '(ty.s)' ORDER BY typname)"+
		" FROM pg_type WHERE typtype = 'p' AND typname LIKE 'any%'").Scan(&polymorphic); err != nil || len(polymorphic) < 12 {
		t.Fatalf("polymorphic types: %v, %v", polymorphic, err)
	}
	const row, record = "ty", "(SELECT * FROM ty) AS ty" // the type of ty's row
	for _, tc := range []struct {
		from       string
		attributed bool
		items      []string
	}{
		{row, true, []string{
			"ty.id", "((ty.id))", "public.ty.id", "ty.id::integer", "CAST(ty.id AS integer)", "ty.id::anyelement", "ty.v5::varchar(5)", "ty.pr::pair",
			"(ty).id", "(ty.*).id", "(public.ty.*).id", "(ty::ty).id", "(ty::record).id", "id(ty)", "id(ty.*)", "id(ty::ty)",
			"date(ty.d)", "text(ty.s)", "float8(ty.f)", "bool(ty.b)", "int4(ty.id)", "timestamptz(ty.tz)", "jsonb(ty.j)", "_int4(ty.arr)",
			`"varchar"(ty.vc)`, `"varchar"(ty.v5)`, "pg_catalog.varchar(ty.vc)", "bpchar(ty.c3)", `"numeric"(ty.n5)`,
			"mood(ty.m)", "public.mood(ty.m)", "posint(ty.p)", "lower(ty.lo)",
			"pg_catalog.int4(ty.id)", "int4(VARIADIC ty.id)", "TREAT(ty.id AS integer)", "int4(public.ty.id)",
			"date(d)", "int4((ty).id)", "int4(id(ty))", "date(date(ty.d))", "date(ty.d)::date", "date(ty.d::date)",
			"(ty.id).int4", "(id).int4", "(ty).id.int4", "(id(ty)).int4", "(int4(ty.id)).int4", "(ty.id).int4.int4", "(ty.m).mood",
		}},
		{row, true, polymorphic},
		{row, true, []string{
			"anyelement(ty.vc)", "anyelement(ty.v5)", "anyelement(ty.lo)", "anyelement(ty.c3)", "pg_catalog.anyelement(ty.s)", "(ty.s).anyelement",
			"text(anyelement(ty.s))", "anyelement(text(ty.s))", "anyelement(s(ty))", "s(ty::anyelement)",
		}},
		{record, true, []string{
			"(ty::record).id", "(record(ty)).id", "(record(ty.*)).id", "(pg_catalog.record(ty)).id", "id(record(ty))", "(ty.record).id",
			"id(ty.record)", "(ty).record.id", "(record(record(ty))).id", "int4((record(ty)).id)", "(record(ty)).id.int4",
		}},
		{row, false, []string{
			"int8(ty.id)", "text(ty.vc)", "int4(ty.p)", "posint(ty.id)", "ty.p::integer", "ty.v5::varchar", "ty.vc::varchar(5)", "ty.c3::bpchar",
			`"numeric"(ty.n5, 2)`, "lower(ty.s)", "abs(ty.id)", "+ty.id", `ty.s COLLATE "default"`, "(ty.arr)[1]", "(ty.j)['a']",
			"coalesce(ty.id)", "greatest(ty.id)", "(SELECT ty.id)", "(ROW(ty.id)).f1", "(ROW(ty.*)::ty).id", "(ty.pr).x", "(ty).pr.x", "x(ty.pr)",
		}},
		{record, false, []string{"record(ty)", "(ty::ty).id"}},
	} {
		for _, item := range tc.items {
			t.Run(item, func(t *testing.T) {
				for _, sql := range []string{
					"SELECT l.v FROM " + tc.from + " LEFT JOIN LATERAL (SELECT " + item + " AS v FROM tb AS x(a, k)) AS l ON false",
					"SELECT l.v FROM " + tc.from + " JOIN LATERAL (SELECT " + item + " AS v FROM tb AS x(a, k) GROUP BY ROLLUP (" + item + ")) AS l ON true",
				} {
					desc, err := o.Describe(ctx, sql)
					if err != nil {
						t.Fatalf("%s: %v", sql, err)
					}
					if got := desc.Columns[0].SrcAtt > 0; got != tc.attributed {
						t.Errorf("%s: attributed = %v, want %v", sql, got, tc.attributed)
					}
					var sawNull bool
					if err := conn.QueryRow(ctx, "SELECT bool_or(q.v IS NULL) FROM ("+sql+") AS q").Scan(&sawNull); err != nil || !sawNull {
						t.Fatalf("%s: saw NULL = %v, %v; the case proves nothing", sql, sawNull, err)
					}
					tree, err := postgres.Frontend{}.Parse(sql)
					if err != nil {
						t.Fatal(err)
					}
					if v := nullability.AnalyzeVerdicts(postgres.Profile{}, tree, ast.Rendering{SQL: sql}, desc, cat, nil)[0]; !v.Nullable {
						t.Errorf("SOUNDNESS VIOLATION: %s: claimed non-nullable (%s) but execution returned NULL", sql, v.Reason)
					}
				}
			})
		}
	}

	// The outer relation keeps its verdict beside a call that is no cast.
	for item, want := range map[string]bool{"abs(ty.id)": false, "date_trunc('day', ty.tz)": false, "int4(ty.id)": true} {
		sql := "SELECT ty.id FROM ty LEFT JOIN LATERAL (SELECT " + item + " AS v) AS l ON false"
		desc, err := o.Describe(ctx, sql)
		if err != nil {
			t.Fatal(err)
		}
		tree, err := postgres.Frontend{}.Parse(sql)
		if err != nil {
			t.Fatal(err)
		}
		if v := nullability.AnalyzeVerdicts(postgres.Profile{}, tree, ast.Rendering{SQL: sql}, desc, cat, nil)[0]; v.Nullable != want {
			t.Errorf("%s: nullable = %v (%s), want %v", sql, v.Nullable, v.Reason, want)
		}
	}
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
