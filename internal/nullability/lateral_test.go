package nullability

import (
	"testing"

	"github.com/moznion/go-sqletch/internal/cache"
	"github.com/moznion/go-sqletch/internal/dialect"
	"github.com/moznion/go-sqletch/internal/dialect/mysql"
	"github.com/moznion/go-sqletch/internal/dialect/postgres"
)

// PostgreSQL attributes a LATERAL body's outer column to the table the outer
// relation reads. What nulls it lies between the two: the null-extended item,
// or grouping sets in the body. The described columns are what PostgreSQL 16
// reports; the server side is TestLateralOuterColumn* in internal/e2e.

func runLateralCases(t *testing.T, cases []foldCase) {
	t.Helper()
	for i := range cases {
		if cases[i].cat == nil {
			cases[i].cat = foldCatalog(foldTable("tc", oidTC))
		}
	}
	runFoldCases(t, postgres.Profile{}, postgres.Frontend{}, cases)
}

func TestAnalyze_LateralOuterColumnNeverNarrows(t *testing.T) {
	ta, tc := []dialect.ColumnDesc{col("n", oidTA, 2)}, []dialect.ColumnDesc{col("n", oidTC, 2)}
	null := []bool{true}
	runLateralCases(t, []foldCase{
		{name: "null-extended item", cols: ta, want: null,
			sql: "SELECT l.n FROM ta LEFT JOIN LATERAL (SELECT ta.n FROM tb WHERE tb.id = ta.id) AS l ON true"},
		{name: "body without a FROM", cols: ta, want: null,
			sql: "SELECT l.n FROM ta LEFT JOIN LATERAL (SELECT ta.n) AS l ON false"},
		{name: "bare name", cols: ta, want: null,
			sql: "SELECT l.n FROM ta LEFT JOIN LATERAL (SELECT n) AS l ON false"},
		{name: "bare name of a column merged outside", cols: []dialect.ColumnDesc{col("id", oidTA, 1)}, want: null,
			sql: "SELECT l.id FROM ta JOIN tb USING (id) LEFT JOIN LATERAL (SELECT id) AS l ON false"},
		{name: "schema-qualified name", cols: ta, want: null,
			sql: "SELECT l.n FROM ta LEFT JOIN LATERAL (SELECT public.ta.n) AS l ON false"},
		{name: "star", cols: ta, want: null,
			sql: "SELECT l.n FROM ta LEFT JOIN LATERAL (SELECT ta.*) AS l ON false"},
		{name: "field of the row", cols: ta, want: null,
			sql: "SELECT l.n FROM ta LEFT JOIN LATERAL (SELECT (ta).n) AS l ON false"},
		{name: "star of the row", cols: ta, want: null,
			sql: "SELECT l.n FROM ta LEFT JOIN LATERAL (SELECT (ta).*) AS l ON false"},
		{name: "function notation", cols: ta, want: null,
			sql: "SELECT l.n FROM ta LEFT JOIN LATERAL (SELECT n(ta)) AS l ON false"},
		{name: "cast to its own type", cols: ta, want: null,
			sql: "SELECT l.n FROM ta LEFT JOIN LATERAL (SELECT ta.n::int AS n) AS l ON false"},
		{name: "FULL JOIN", cols: ta, want: null,
			sql: "SELECT l.n FROM ta CROSS JOIN (tb FULL JOIN LATERAL (SELECT ta.n FROM tc) AS l ON false)"},
		{name: "RIGHT JOIN", cols: ta, want: null,
			sql: "SELECT l.n FROM ta CROSS JOIN (LATERAL (SELECT ta.n FROM tc) AS l RIGHT JOIN tb ON false)"},
		{name: "outer IS NOT NULL filter", cols: []dialect.ColumnDesc{col("r", oidTA, 3)}, want: null,
			sql: "SELECT l.r FROM ta LEFT JOIN LATERAL (SELECT ta.r) AS l ON false WHERE ta.r IS NOT NULL"},
		{name: "filter on a name merged with the returned column", cols: []dialect.ColumnDesc{col("r", oidTA, 3)}, want: null,
			sql: "SELECT l.r FROM ta LEFT JOIN LATERAL (SELECT ta.r FROM tb) AS l USING (r) WHERE r IS NOT NULL"},
		{name: "filter on a name of the outer relation's column list", cols: []dialect.ColumnDesc{col("v", oidTA, 3)}, want: null,
			sql: "SELECT l.v FROM ta AS x(id, r, n) JOIN LATERAL (SELECT x.n AS v FROM tb) AS l ON true WHERE x.r IS NOT NULL"},
		{name: "filter beyond the outer relation's column list", cols: []dialect.ColumnDesc{col("r", oidTA, 3)}, want: null,
			sql: "SELECT l.r FROM ta AS x(k) LEFT JOIN LATERAL (SELECT x.r) AS l ON false WHERE x.r IS NOT NULL"},
		{name: "outer derived table", cols: ta, want: null,
			sql: "SELECT l.n FROM (SELECT x.n FROM ta AS x) AS d LEFT JOIN LATERAL (SELECT d.n FROM tb) AS l ON false"},
		{name: "bare name of an outer derived table", cols: ta, want: null,
			sql: "SELECT l.v FROM (SELECT x.n AS v FROM ta AS x) AS d LEFT JOIN LATERAL (SELECT v FROM tb) AS l ON false"},
		{name: "outer CTE", cols: ta, want: null,
			sql: "WITH c AS (SELECT x.n FROM ta AS x) SELECT l.n FROM c LEFT JOIN LATERAL (SELECT c.n) AS l ON false"},
		{name: "outer CTE by a bare name", cols: ta, want: null,
			sql: "WITH c AS (SELECT x.n FROM ta AS x) SELECT l.n FROM c LEFT JOIN LATERAL (SELECT n) AS l ON false"},
		{name: "outer LATERAL item", cols: ta, want: null,
			sql: "SELECT l2.n FROM ta JOIN LATERAL (SELECT ta.n) AS l1 ON true LEFT JOIN LATERAL (SELECT l1.n) AS l2 ON false"},
		{name: "outer CTE of an enclosing LATERAL body", cols: ta, want: null,
			sql: "SELECT l.n FROM ta JOIN LATERAL (WITH c AS (SELECT ta.n) SELECT m.n FROM c LEFT JOIN LATERAL (SELECT c.n) AS m ON false) AS l ON true"},
		{name: "derived table in a LATERAL body", cols: ta, want: null,
			sql: "SELECT l.n FROM ta JOIN LATERAL (SELECT q.n FROM tc LEFT JOIN (SELECT ta.n FROM tb) AS q ON false) AS l ON true"},
		{name: "CTE in a LATERAL body", cols: ta, want: null,
			sql: "SELECT l.n FROM ta JOIN LATERAL (WITH c AS (SELECT ta.n FROM tb) SELECT c.n FROM tc LEFT JOIN c ON false) AS l ON true"},
		{name: "recursive list in a LATERAL body", cols: ta, want: null,
			sql: "SELECT l.n FROM ta JOIN LATERAL (WITH RECURSIVE c AS (SELECT ta.n FROM tb) SELECT c.n FROM tc LEFT JOIN c ON false) AS l ON true"},
		{name: "nested LATERAL, two levels out", cols: ta, want: null,
			sql: "SELECT l.n FROM ta JOIN LATERAL (SELECT m.n FROM tc LEFT JOIN LATERAL (SELECT ta.n) AS m ON false) AS l ON true"},
		{name: "nested LATERAL, one level out", cols: tc, want: null,
			sql: "SELECT l.n FROM ta JOIN LATERAL (SELECT m.n FROM tc LEFT JOIN LATERAL (SELECT tc.n) AS m ON false) AS l ON true"},
		{name: "LATERAL in a null-extended derived table", cols: ta, want: null,
			sql: "SELECT d.n FROM tb LEFT JOIN (SELECT l.n FROM ta JOIN LATERAL (SELECT ta.n) AS l ON true) AS d ON false"},
		{name: "grouping sets", cols: ta, want: null,
			sql: "SELECT l.n FROM ta JOIN LATERAL (SELECT ta.n FROM tb GROUP BY ROLLUP (ta.n)) AS l ON true"},
		{name: "grouping sets over a derived table", cols: ta, want: null,
			sql: "SELECT l.n FROM ta JOIN LATERAL (SELECT q.n FROM (SELECT ta.n FROM tb) AS q GROUP BY ROLLUP (q.n)) AS l ON true"},
		{name: "grouping sets over a CTE", cols: ta, want: null,
			sql: "SELECT l.n FROM ta JOIN LATERAL (WITH c AS (SELECT ta.n FROM tb) SELECT q.n FROM (SELECT c.n FROM c GROUP BY ROLLUP (c.n)) AS q) AS l ON true"},
		{name: "recursive list reads a later CTE", cols: ta, want: null,
			sql: "SELECT l.n FROM ta JOIN LATERAL (WITH RECURSIVE d AS (SELECT c.n FROM tc LEFT JOIN c ON false), c AS (SELECT ta.n) SELECT d.n FROM d) AS l ON true"},
		{name: "alias on a star of the body's own derived table", cols: ta, want: null,
			sql: "SELECT l.n AS v FROM ta LEFT JOIN LATERAL (SELECT n FROM (SELECT (w).* AS n FROM (SELECT 1 AS k) AS w) AS q) AS l ON false"},
		{name: "item named like one that a join alias hides", cols: ta, want: null,
			sql: "SELECT l.n FROM ((SELECT 1 AS one) AS l JOIN tb ON true) AS j CROSS JOIN ta LEFT JOIN LATERAL (SELECT ta.n) AS l ON false"},
		{name: "body renames the column its FROM hides", cols: ta, want: null,
			sql: "SELECT l.n FROM ta LEFT JOIN LATERAL (SELECT n FROM tb AS x(i, m, r)) AS l ON false"},
		{name: "derived table's column list renames the column", cols: ta, want: null,
			sql: "SELECT l.n FROM ta LEFT JOIN LATERAL (SELECT n FROM (SELECT tb.n FROM tb) AS x(m)) AS l ON false"},
		{name: "derived table named like one that a join alias hides", cols: ta, want: null,
			sql: "SELECT l.n FROM ta LEFT JOIN LATERAL (SELECT n FROM ((SELECT tb.n FROM tb) AS q JOIN tc ON true) AS j(a, b, c, d) CROSS JOIN (SELECT 1 AS one) AS q) AS l ON false"},
		{name: "CTE's column list renames the column", cols: ta, want: null,
			sql: "WITH c(m) AS (SELECT tb.n FROM tb) SELECT l.n FROM ta LEFT JOIN LATERAL (SELECT n FROM c) AS l ON false"},
		{name: "join alias hides the body's own relation", cols: ta, want: null,
			sql: "SELECT l.n FROM ta LEFT JOIN LATERAL (SELECT ta.n FROM (tb AS ta JOIN tc ON true) AS j) AS l ON false"},
		{name: "outer join alias", cols: ta, want: null,
			sql: "SELECT l.v FROM (ta JOIN tb ON true) AS j(k, v) LEFT JOIN LATERAL (SELECT j.v) AS l ON false"},
		{name: "outer join alias by a bare name", cols: ta, want: null,
			sql: "SELECT l.v FROM (ta JOIN tb ON true) AS j(k, v) LEFT JOIN LATERAL (SELECT v) AS l ON false"},
		{name: "outer USING alias", cols: []dialect.ColumnDesc{col("id", oidTA, 1)}, want: null,
			sql: "SELECT l.id FROM ta JOIN tb USING (id) AS j LEFT JOIN LATERAL (SELECT j.id) AS l ON false"},
		{name: "outer USING alias that a farther relation has, too", cols: []dialect.ColumnDesc{col("id", oidTA, 1)}, want: null,
			sql: "SELECT m.id FROM tc AS j JOIN LATERAL (SELECT l.id FROM ta JOIN tb USING (id) AS j LEFT JOIN LATERAL (SELECT j.id) AS l ON false) AS m ON true"},
		{name: "outer column list", cols: ta, want: null,
			sql: "SELECT l.v FROM ta AS x(k, v) LEFT JOIN LATERAL (SELECT v) AS l ON false"},
	})
}

// Two items of one FROM clause can have one name, or none: an unnamed
// derived table or function, and a name that a join alias hides. The body must
// not see the relations after its own item.
func TestAnalyze_LateralItemsWithoutAUniqueName(t *testing.T) {
	n, r := []dialect.ColumnDesc{col("v", oidTA, 2)}, []dialect.ColumnDesc{col("v", oidTA, 3)}
	null := []bool{true}
	runLateralCases(t, []foldCase{
		{name: "later relation named like the outer one, beside unnamed items", cols: n, want: null,
			sql: "SELECT x.v FROM ta, LATERAL (SELECT v FROM tc LEFT JOIN LATERAL (SELECT ta.n AS v) ON false, tb AS ta, (SELECT 1 AS one)) AS x"},
		{name: "later relation named like the outer one, beside an unnamed function", cols: n, want: null,
			sql: "SELECT x.v FROM ta, LATERAL (SELECT v FROM tc LEFT JOIN LATERAL (SELECT ta.n AS v) ON false, tb AS ta, generate_series(1, 1)) AS x"},
		{name: "later relation named like the outer one, IS NOT NULL filter", cols: r, want: null,
			sql: "SELECT x.v FROM ta, LATERAL (SELECT v FROM tc LEFT JOIN LATERAL (SELECT ta.r AS v) ON false, tb AS ta, (SELECT 1 AS one)) AS x WHERE ta.r IS NOT NULL"},
		{name: "later relation named like the outer one, grouping sets", cols: n, want: null,
			sql: "SELECT x.v FROM ta, LATERAL (SELECT v FROM LATERAL (SELECT ta.n AS v FROM tc GROUP BY ROLLUP (ta.n)), tb AS ta, (SELECT 1 AS one)) AS x"},
		{name: "later derived table named like the outer one", cols: n, want: null,
			sql: "SELECT x.v FROM ta, LATERAL (SELECT v FROM tc LEFT JOIN LATERAL (SELECT ta.n AS v) ON false, (SELECT tb.n FROM tb) AS ta, (SELECT 1 AS one)) AS x"},
		{name: "later relation named like the outer one, item name hidden by a join alias", cols: n, want: null,
			sql: "SELECT x.v FROM ta, LATERAL (SELECT j.v FROM (LATERAL (SELECT ta.n AS v FROM tc GROUP BY ROLLUP (ta.n)) AS l CROSS JOIN tc) AS j, tb AS ta, (SELECT 1 AS one) AS l) AS x"},
		{name: "later relation named like the outer one, three items of one name", cols: n, want: null,
			sql: "SELECT x.v FROM ta, LATERAL (SELECT j.v FROM (tc LEFT JOIN LATERAL (SELECT ta.n AS v) AS l ON false) AS j, tb AS ta, (tc AS c2 CROSS JOIN (SELECT 2 AS two) AS l) AS k, (SELECT 1 AS one) AS l) AS x"},
		{name: "item named like the relation its body reads", cols: n, want: null,
			sql: "SELECT x.v FROM ta AS l JOIN LATERAL (SELECT l.n AS v FROM tc LEFT JOIN LATERAL (SELECT l.n) AS l ON false) AS x ON true"},
		{name: "function named like a derived table that a join alias hides", cols: n, want: null,
			sql: "SELECT l.n AS v FROM ta LEFT JOIN LATERAL (SELECT n FROM ((SELECT tb.n FROM tb) AS q JOIN tc ON true) AS j(a, b, c, d) CROSS JOIN generate_series(1, 1) AS q) AS l ON false"},
	})
}

// WITH RECURSIVE makes a later definition visible, and it hides a table or an
// outer CTE of its name.
func TestAnalyze_LateralLaterCTEHidesARelation(t *testing.T) {
	n, null := []dialect.ColumnDesc{col("v", oidTA, 2)}, []bool{true}
	runLateralCases(t, []foldCase{
		{name: "recursive list reads a later CTE named like a table", cols: n, want: null,
			sql: "SELECT l.n AS v FROM ta JOIN LATERAL (WITH RECURSIVE d AS (SELECT n FROM tb), tb AS (SELECT 1 AS m) SELECT q.n FROM tc LEFT JOIN d AS q ON false) AS l ON true"},
		{name: "recursive list reads a later CTE named like an outer one", cols: n, want: null,
			sql: "WITH c AS (SELECT tb.n FROM tb) SELECT l.n AS v FROM ta JOIN LATERAL (WITH RECURSIVE d AS (SELECT n FROM c), c AS (SELECT 1 AS m) SELECT q.n FROM tc LEFT JOIN d AS q ON false) AS l ON true"},
	})
}

// A schema-qualified name does not say whether a same-named relation has that
// schema, so such a relation never ends the search.
func TestAnalyze_LateralSchemaQualifiedName(t *testing.T) {
	const oidOther = 50
	inSchema := func(schema, name string, oid uint32) cache.Table {
		tbl := foldTable(name, oid)
		tbl.Schema = schema
		return tbl
	}
	cat := &cache.Catalog{Inheritance: cache.InheritanceVersion, Tables: []cache.Table{inSchema("public", "ta", oidTA), inSchema("s2", "ta", oidOther)}}
	n, null := []dialect.ColumnDesc{col("v", oidTA, 2)}, []bool{true}
	runLateralCases(t, []foldCase{
		{name: "schema-qualified name beside a table of another schema", cat: cat, cols: n, want: null,
			sql: "SELECT l.n AS v FROM ta LEFT JOIN LATERAL (SELECT public.ta.n FROM s2.ta) AS l ON false"},
		{name: "schema-qualified name below a table of another schema", cat: cat, cols: n, want: null,
			sql: "SELECT l.n AS v FROM ta JOIN LATERAL (SELECT m.n FROM s2.ta LEFT JOIN LATERAL (SELECT public.ta.n) AS m ON false) AS l ON true"},
	})
}

// The search_path, which starts with pg_catalog, decides what a name without a
// schema means, so the body need not read public's table of that name.
func TestAnalyze_LateralUnqualifiedTableIsUncertain(t *testing.T) {
	other := foldTable("tc", 50)
	other.Schema, other.Cols = "s2", other.Cols[:1]
	same := foldTable("tb", 51)
	same.Schema = "s2"
	cat := foldCatalog(foldTable("tc", oidTC), foldTable("pg_am", 52), other, same)
	for i := range cat.Tables[:4] {
		cat.Tables[i].Schema = "public"
	}
	n := []dialect.ColumnDesc{col("n", oidTA, 2)}
	var cases []foldCase
	for from, want := range map[string]bool{
		"tc": true, "pg_am": true, "public.tc": false, "public.pg_am": false,
		"tb": false, // each has the column
	} {
		cases = append(cases, foldCase{name: from, cat: cat, cols: n, want: []bool{want},
			sql: "SELECT ta.n FROM ta LEFT JOIN LATERAL (SELECT n FROM " + from + ") AS l ON false"})
	}
	runLateralCases(t, cases)
}

// An outer CTE or derived table whose output names are all known does not
// supply another name.
func TestAnalyze_LateralKeepsVerdictsOfKnownOutputs(t *testing.T) {
	cols := []dialect.ColumnDesc{col("n", oidTA, 2), {Name: "v"}}
	want := []bool{false, true}
	runLateralCases(t, []foldCase{
		{name: "CTE beside a function without a column list", cols: cols, want: want,
			sql: "WITH r AS (SELECT o.id, o.n FROM ta AS o) SELECT r.n, e.v FROM r LEFT JOIN LATERAL (SELECT value AS v FROM jsonb_array_elements('[]'::jsonb)) AS e ON true"},
		{name: "CTE beside a function", cols: cols, want: want,
			sql: "WITH r AS (SELECT o.id, o.n FROM ta AS o) SELECT r.n, e.v FROM r LEFT JOIN LATERAL (SELECT v FROM generate_series(1, r.n) AS g(v)) AS e ON true"},
		{name: "derived table beside a function", cols: cols, want: want,
			sql: "SELECT r.n, e.v FROM (SELECT o.id, o.n FROM ta AS o) AS r LEFT JOIN LATERAL (SELECT v FROM generate_series(1, r.n) AS g(v)) AS e ON true"},
		{name: "derived table beside VALUES", cols: cols, want: want,
			sql: "SELECT r.n, e.v FROM (SELECT o.id, o.n FROM ta AS o) AS r LEFT JOIN LATERAL (SELECT v FROM (VALUES (1), (2)) AS w(v) WHERE v < r.n) AS e ON true"},
		{name: "CTE with a column list beside a function", cols: cols, want: want,
			sql: "WITH r(id, n) AS (SELECT o.id, o.n FROM ta AS o) SELECT r.n, e.v FROM r LEFT JOIN LATERAL (SELECT v FROM generate_series(1, r.n) AS g(v)) AS e ON true"},
		{name: "the body's own CTE has a column list", cols: cols, want: want,
			sql: "WITH a AS (SELECT id, n FROM ta), b(id, v) AS (SELECT id, n FROM tb) SELECT a.n, l.v FROM a LEFT JOIN LATERAL (SELECT v FROM b WHERE b.id = a.id) AS l ON true"},
		{name: "the body's own recursive CTE has a column list", cols: cols, want: want,
			sql: "SELECT r.n, l.v FROM (SELECT o.* FROM ta AS o) AS r LEFT JOIN LATERAL (WITH RECURSIVE b(v) AS (SELECT 5 UNION ALL SELECT v + 1 FROM b WHERE v < 6) SELECT v FROM b WHERE v < r.n) AS l ON true"},
	})
}

func TestAnalyze_LateralKeepsVerdicts(t *testing.T) {
	taTB := []dialect.ColumnDesc{col("n", oidTA, 2), col("n", oidTB, 2)}
	keeps, extended := []bool{false, false}, []bool{false, true}
	runLateralCases(t, []foldCase{
		{name: "outer column of an inner-joined item", cols: taTB[:1], want: keeps[:1],
			sql: "SELECT l.n FROM ta JOIN LATERAL (SELECT ta.n FROM tb) AS l ON true"},
		{name: "outer column beside its IS NOT NULL filter", cols: []dialect.ColumnDesc{col("r", oidTA, 3)}, want: keeps[:1],
			sql: "SELECT l.r FROM ta JOIN LATERAL (SELECT ta.r FROM tb) AS l ON true WHERE ta.r IS NOT NULL"},
		{name: "outer column beside its filter beyond a column list", cols: []dialect.ColumnDesc{col("r", oidTA, 3)}, want: keeps[:1],
			sql: "SELECT l.r FROM ta AS x(k) JOIN LATERAL (SELECT x.r FROM tb) AS l ON true WHERE x.r IS NOT NULL"},
		{name: "outer column merged into a filtered name", cols: []dialect.ColumnDesc{col("r", oidTA, 3)}, want: keeps[:1],
			sql: "SELECT l.r FROM ta JOIN LATERAL (SELECT ta.r FROM tb) AS l USING (r) WHERE r IS NOT NULL"},
		{name: "outer column beside an aggregate without GROUP BY", cols: taTB[:1], want: keeps[:1],
			sql: "SELECT l.n FROM ta JOIN LATERAL (SELECT ta.n, count(*) AS k FROM tb WHERE false) AS l ON true"},
		{name: "correlated filter", cols: taTB, want: extended,
			sql: "SELECT ta.n, l.n FROM ta LEFT JOIN LATERAL (SELECT tb.n FROM tb WHERE tb.id = ta.id) AS l ON true"},
		{name: "bare name of the body's own table", cols: taTB, want: extended,
			sql: "SELECT ta.n, l.n FROM ta LEFT JOIN LATERAL (SELECT n FROM tb WHERE tb.id = ta.id) AS l ON true"},
		{name: "schema-qualified name of the body's own table", cols: taTB, want: extended,
			sql: "SELECT ta.n, l.n FROM ta LEFT JOIN LATERAL (SELECT public.tb.n FROM tb WHERE tb.id = ta.id) AS l ON true"},
		{name: "own relation named like an outer one", cols: taTB, want: extended,
			sql: "SELECT ta.n, l.n FROM ta LEFT JOIN LATERAL (SELECT ta.n FROM tb AS ta) AS l ON true"},
		{name: "bare name of the body's own derived table", cols: taTB, want: extended,
			sql: "SELECT ta.n, l.n FROM ta LEFT JOIN LATERAL (SELECT n FROM (SELECT tb.n FROM tb) AS q) AS l ON true"},
		{name: "bare name of one of the body's own derived tables", cols: taTB, want: extended,
			sql: "SELECT ta.n, l.n FROM ta LEFT JOIN LATERAL (SELECT n FROM (SELECT tb.n FROM tb) AS q CROSS JOIN (SELECT 1 AS one) AS p) AS l ON true"},
		{name: "outer column of another derived table", cols: taTB[:1], want: keeps[:1],
			sql: "SELECT d.n FROM (SELECT x.n FROM ta AS x) AS d CROSS JOIN (SELECT y.id FROM tb AS y) AS e LEFT JOIN LATERAL (SELECT e.id) AS l ON true"},
		{name: "bare name of a CTE", cols: taTB, want: extended,
			sql: "WITH c AS (SELECT tb.n AS n FROM tb) SELECT ta.n, l.n FROM ta LEFT JOIN LATERAL (SELECT n FROM c) AS l ON true"},
		{name: "bare name of the body's own function", cols: taTB[:1], want: keeps[:1],
			sql: "SELECT ta.n FROM ta LEFT JOIN LATERAL (SELECT v FROM generate_series(1, ta.n) AS g(v)) AS l ON true"},
		{name: "aggregate over a bare name", cols: taTB[:1], want: keeps[:1],
			sql: "SELECT ta.n FROM ta LEFT JOIN LATERAL (SELECT max(n) AS m FROM tb WHERE tb.id = ta.id) AS l ON true"},
		{name: "expression over an outer column", cols: taTB[:1], want: keeps[:1],
			sql: "SELECT ta.n FROM ta LEFT JOIN LATERAL (SELECT ta.n + tb.n AS m, (SELECT ta.n) AS k FROM tb) AS l ON true"},
		{name: "set operation of outer columns", cols: taTB[:1], want: keeps[:1],
			sql: "SELECT ta.n FROM ta LEFT JOIN LATERAL (SELECT ta.n AS m UNION ALL SELECT ta.id) AS l ON true"},
		{name: "outer column of another relation", cols: taTB[:1], want: keeps[:1],
			sql: "SELECT ta.n FROM ta CROSS JOIN tb LEFT JOIN LATERAL (SELECT tb.n) AS l ON true"},
		{name: "nearer relation of the same name", cols: taTB[:1], want: keeps[:1],
			sql: "SELECT x.n FROM ta AS x JOIN LATERAL (SELECT m.n FROM tb AS x LEFT JOIN LATERAL (SELECT x.n) AS m ON true) AS l ON true"},
		{name: "nearer relation with the bare name", cols: taTB[:1], want: keeps[:1],
			sql: "SELECT ta.n FROM ta JOIN LATERAL (SELECT m.n FROM tb LEFT JOIN LATERAL (SELECT n) AS m ON true) AS l ON true"},
		{name: "later item of the FROM clause", cols: taTB[:1], want: keeps[:1],
			sql: "SELECT ta.n FROM tb LEFT JOIN LATERAL (SELECT n) AS l ON true CROSS JOIN ta"},
		{name: "grouping sets over the body's own column", cols: taTB, want: extended,
			sql: "SELECT ta.n, l.n FROM ta JOIN LATERAL (SELECT tb.n FROM tb WHERE tb.id = ta.id GROUP BY ROLLUP (tb.n)) AS l ON true"},
		{name: "not LATERAL", cols: taTB[:1], want: keeps[:1],
			sql: "SELECT ta.n FROM ta LEFT JOIN (SELECT n FROM generate_series(1, 2) AS g(n)) AS l ON true"},
		{name: "grouping sets over the column of a nearer relation", cols: taTB[:1], want: keeps[:1],
			sql: "SELECT x.n FROM ta AS x JOIN LATERAL (SELECT q.n FROM tb AS x JOIN LATERAL (SELECT x.n) AS q ON true GROUP BY ROLLUP (q.n)) AS l ON true"},
		{name: "grouping sets over a table named like a CTE", cols: taTB[:1], want: keeps[:1],
			sql: "SELECT x.n FROM ta AS x JOIN LATERAL (WITH tb AS (SELECT x.n) SELECT q.n FROM (SELECT tb.n FROM public.tb GROUP BY ROLLUP (tb.n)) AS q) AS l ON true"},
		{name: "data-modifying CTE read by a bare name", cols: []dialect.ColumnDesc{col("n", oidTC, 2)}, want: keeps[:1],
			sql: "WITH c AS (UPDATE tb SET r = 1 RETURNING tb.id AS v) SELECT tc.n FROM tc LEFT JOIN LATERAL (SELECT v FROM c) AS l ON true"},
	})
}

// A WITH RECURSIVE body can name itself, also through a LATERAL item; it must
// not be followed forever.
func TestAnalyze_LateralInRecursiveCTETerminates(t *testing.T) {
	runLateralCases(t, []foldCase{{
		sql: "SELECT l.n FROM ta JOIN LATERAL (WITH RECURSIVE c AS (SELECT ta.n), d AS (SELECT x.n FROM d AS x LEFT JOIN LATERAL (SELECT x.n) AS y ON true)" +
			" SELECT q.n FROM tb LEFT JOIN LATERAL (SELECT c.n FROM c CROSS JOIN d) AS q ON false) AS l ON true",
		cols: []dialect.ColumnDesc{col("n", oidTA, 2)}, want: []bool{true},
	}})
}

// PostgreSQL refuses a nested data-modifying CTE, but it parses.
func TestAnalyze_LateralReadsNestedDataModifyingCTE(t *testing.T) {
	runLateralCases(t, []foldCase{{
		sql:  "SELECT l.n FROM ta JOIN LATERAL (WITH c AS (DELETE FROM tb RETURNING tb.n) SELECT c.n FROM c GROUP BY ROLLUP (c.n)) AS l ON true",
		cols: []dialect.ColumnDesc{col("n", oidTB, 2)}, want: []bool{true},
	}})
}

// Where names have more than one reading, a relation that only may have the
// name is a candidate and does not end the search.
func TestOuterReads_SuppliesByBothKeys(t *testing.T) {
	names := newNameKeys(mysql.Profile{}, foldCatalog())
	parse := func(sql string) dialect.Tree {
		tree, err := mysql.Frontend{}.Parse(sql)
		if err != nil {
			t.Fatal(err)
		}
		return tree
	}
	scope := func(sql string) cteEnv { return names.scope(parse(sql), cteEnv{}) }
	one := scope("WITH c AS (SELECT 1 AS n) SELECT 1")
	two := scope("WITH c AS (SELECT 1 AS n), C AS (SELECT 1 AS m) SELECT 1")
	for _, tc := range []struct {
		name      string
		env       cteEnv
		table     string
		path      []string
		may, must bool
	}{
		{"qualifier as written", cteEnv{}, "ta", []string{"ta", "n"}, true, true},
		{"qualifier spelled apart", cteEnv{}, "ta", []string{"TA", "n"}, true, false},
		{"other qualifier", cteEnv{}, "ta", []string{"tb", "n"}, false, false},
		{"column of a certain table", cteEnv{}, "ta", []string{"n"}, true, true},
		{"column of a table spelled apart", cteEnv{}, "TA", []string{"n"}, true, false},
		{"no such column", cteEnv{}, "ta", []string{"v"}, false, false},
		{"column of a CTE", one, "c", []string{"n"}, true, true},
		{"unknown column of a CTE", one, "c", []string{"v"}, false, false},
		{"column of a CTE spelled apart", one, "C", []string{"n"}, true, false},
		{"column of one of two CTEs", two, "C", []string{"m"}, true, false},
	} {
		o := newOuterReads(names, map[uint32]*presence{})
		may, must := o.supplies(dialect.RelRef{Table: tc.table}, &level{env: tc.env}, tc.path)
		if may != tc.may || must != tc.must {
			t.Errorf("%s: supplies() = %v, %v, want %v, %v", tc.name, may, must, tc.may, tc.must)
		}
	}
}

// Which names a derived table or CTE exposes: a name that only may be there is
// a candidate, and a name that must be there ends the search.
func TestOuterReads_Outputs(t *testing.T) {
	o := newOuterReads(newNameKeys(postgres.Profile{}, foldCatalog()), map[uint32]*presence{})
	for _, tc := range []struct {
		body      string
		list      []string
		may, must bool
	}{
		{"SELECT 1 AS n", nil, true, true},
		{"SELECT t.n FROM t", nil, true, true},
		{"SELECT t.n AS v FROM t", nil, false, false},
		{"SELECT 1 AS v, 2 AS w", nil, false, false},
		{"SELECT f()", nil, true, false},
		{"SELECT f(), 1 AS n", nil, true, true},
		{"SELECT t.* FROM t", nil, true, false},
		{"SELECT (t).* AS n FROM t", nil, true, false},
		{"SELECT *, 1 AS n FROM t", nil, true, true},
		{"SELECT 1 AS v UNION SELECT 2", nil, true, false},
		{"SELECT 1 UNION SELECT 2", []string{"n"}, true, true},
		{"SELECT *", []string{"n"}, true, true},
		{"SELECT 1 AS n", []string{"v"}, false, false},
		{"SELECT 1 AS v, 2 AS n", []string{"v"}, true, true},
		{"SELECT 1, 2 AS n", []string{"v"}, true, false},
		{"SELECT (t).*, 1 AS n FROM t", []string{"a", "b"}, true, false},
	} {
		tree, err := postgres.Frontend{}.Parse(tc.body)
		if err != nil {
			t.Fatal(err)
		}
		if may, must := o.outputs(tree, tc.list, "n"); may != tc.may || must != tc.must {
			t.Errorf("%s with list %q: outputs() = %v, %v, want %v, %v", tc.body, tc.list, may, must, tc.may, tc.must)
		}
	}
	if may, must := o.outputs(nil, []string{"v"}, "n"); !may || must {
		t.Errorf("data-modifying CTE: outputs() = %v, %v, want true, false", may, must)
	}
}

// MySQL's report needs the parse tree's confirmation, which an outer column
// never gets, so the outer relation keeps its verdict.
func TestAnalyze_MySQLLateralOuterColumn(t *testing.T) {
	cols := []dialect.ColumnDesc{col("n", oidTA, 2), col("n", oidTA, 2)}
	runFoldCases(t, mysql.Profile{}, mysql.Frontend{}, []foldCase{
		{name: "null-extended item", cols: cols, want: []bool{false, true},
			sql: "SELECT ta.n, l.n FROM ta LEFT JOIN LATERAL (SELECT DISTINCT ta.n FROM tb) AS l ON 1 = 0"},
		{name: "bare name", cols: cols, want: []bool{false, true},
			sql: "SELECT ta.n, l.n FROM ta LEFT JOIN LATERAL (SELECT DISTINCT n) AS l ON 1 = 0"},
		{name: "outer derived table", cols: cols[1:], want: []bool{true},
			sql: "SELECT l.n FROM (SELECT DISTINCT x.n FROM ta AS x) AS d LEFT JOIN LATERAL (SELECT DISTINCT d.n FROM tb) AS l ON 1 = 0"},
		{name: "nested LATERAL", cols: cols[1:], want: []bool{true},
			sql: "SELECT l.n FROM tb JOIN LATERAL (SELECT m.n FROM ta LEFT JOIN LATERAL (SELECT DISTINCT ta.n) AS m ON 1 = 0) AS l ON 1 = 1"},
	})
}

// A one-argument call named after the type of its argument is a cast that
// adds nothing, so the column keeps its attribution.
func TestAnalyze_LateralCastCall(t *testing.T) {
	typed := foldTable("ta", oidTA)
	typed.Cols[0].TypeName, typed.Cols[1].TypeName, typed.Cols[2].TypeName = "int8", "int4", "Mood"
	cat := &cache.Catalog{Inheritance: cache.InheritanceVersion, Tables: []cache.Table{typed, foldTable("tb", oidTB), foldTable("tc", oidTC)}}
	v, null := []dialect.ColumnDesc{col("v", oidTA, 2)}, []bool{true}
	var cases []foldCase
	for _, item := range []string{
		"int4(ta.n)", "int4(n)", "pg_catalog.int4(ta.n)", "int4((ta).n)", "int4(n(ta))", "int4(int4(ta.n))",
		"int4(ta.n)::int", "int4(ta.n::int)", "int4(public.ta.n)", "(ta.n).int4", "(ta).n.int4", "TREAT(ta.n AS integer)",
	} {
		cases = append(cases,
			foldCase{name: item, cat: cat, cols: v, want: null,
				sql: "SELECT l.v FROM ta LEFT JOIN LATERAL (SELECT " + item + " AS v FROM tc AS x(a, b, c)) AS l ON false"},
			foldCase{name: item + ", grouping sets", cat: cat, cols: v, want: null,
				sql: "SELECT l.v FROM ta JOIN LATERAL (SELECT " + item + " AS v FROM tc AS x(a, b, c) GROUP BY ROLLUP (1)) AS l ON true"})
	}
	for _, item := range []string{"(record(d)).n", "n(record(d))", "(d.record).n", "(d).record.n", "int4((record(d.*)).n)"} {
		cases = append(cases, foldCase{name: item, cat: cat, cols: v, want: null,
			sql: "SELECT l.v FROM (SELECT * FROM ta) AS d LEFT JOIN LATERAL (SELECT " + item + " AS v) AS l ON false"})
	}
	cases = append(cases,
		foldCase{name: "polymorphic type", cat: cat, cols: v, want: null,
			sql: "SELECT l.v FROM ta LEFT JOIN LATERAL (SELECT anyelement(ta.n) AS v) AS l ON false"},
		foldCase{name: "type name in another case", cat: cat, cols: []dialect.ColumnDesc{col("v", oidTA, 3)}, want: null,
			sql: `SELECT l.v FROM ta LEFT JOIN LATERAL (SELECT "Mood"(ta.r) AS v) AS l ON false WHERE ta.r IS NOT NULL`})
	// No column has a type of these names, or the call reads no plain column.
	for _, item := range []string{"abs(ta.n)", "mood(ta.r)", "int4(abs(ta.n))", "abs(int4(ta.n))", "int4(ta.n + 1)", "int4(tc.n)"} {
		cases = append(cases, foldCase{name: "positive: " + item, cat: cat, cols: []dialect.ColumnDesc{col("n", oidTA, 2)}, want: []bool{false},
			sql: "SELECT ta.n FROM ta LEFT JOIN LATERAL (SELECT " + item + " AS v FROM tc) AS l ON false"})
	}
	runLateralCases(t, cases)
}
