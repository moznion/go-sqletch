package nullability

import (
	"slices"
	"testing"

	"github.com/moznion/go-sqletch/internal/dialect"
	"github.com/moznion/go-sqletch/internal/dialect/mysql"
	"github.com/moznion/go-sqletch/internal/dialect/postgres"
	"github.com/moznion/go-sqletch/internal/dialect/sqlite"
)

// A bare `col IS NOT NULL` tests the value of the join that merges col.
// Here every query returns tb.r, which the filter covers only where tb is
// not null-extended. tb is the one catalog relation the analyzer sees with
// such a column, so ambiguity never decides.
func mergedFilters() []foldCase {
	const d = "(SELECT x.id AS r, x.n AS n FROM ta AS x) AS d"
	r := []dialect.ColumnDesc{col("r", oidTB, 3)}
	null, notNull := []bool{true}, []bool{false}
	// The analyzer's catalog lacks tg.r, as it does a generated column on SQLite.
	generated := foldCatalog(foldTable("tg", oidUpper))
	generated.Tables[2].Cols = generated.Tables[2].Cols[:1]
	return []foldCase{
		{name: "USING, derived table", cols: r, want: null,
			sql: "SELECT y.r FROM " + d + " LEFT JOIN tb AS y USING (r) WHERE r IS NOT NULL"},
		{name: "USING, CTE", cols: r, want: null,
			sql: "WITH d AS (SELECT x.id AS r FROM ta AS x) SELECT y.r FROM d LEFT JOIN tb AS y USING (r) WHERE r IS NOT NULL"},
		{name: "USING, column missing from the catalog", cols: r, want: null, cat: generated,
			sql: "SELECT y.r FROM tg LEFT JOIN tb AS y USING (r) WHERE r IS NOT NULL"},
		{name: "USING several columns", cols: r, want: null,
			sql: "SELECT y.r FROM " + d + " LEFT JOIN tb AS y USING (n, r) WHERE r IS NOT NULL"},
		{name: "NATURAL", cols: r, want: null,
			sql: "SELECT y.r FROM " + d + " NATURAL LEFT JOIN tb AS y WHERE r IS NOT NULL"},
		{name: "NATURAL, a column that is not merged", cols: r, want: null, // conservative: the tree does not say which names merge
			sql: "SELECT y.r FROM (SELECT x.n AS n FROM ta AS x) AS d NATURAL LEFT JOIN tb AS y WHERE r IS NOT NULL"},
		{name: "merged below another join", cols: r, want: null,
			sql: "SELECT y.r FROM " + d + " LEFT JOIN tb AS y USING (r) JOIN (SELECT 1 AS one) AS e ON 1 = 1 WHERE r IS NOT NULL"},
		{name: "merged in a join group", cols: r, want: null,
			sql: "SELECT y.r FROM (SELECT 1 AS one) AS e JOIN (" + d + " LEFT JOIN tb AS y USING (r)) ON 1 = 1 WHERE r IS NOT NULL"},

		{name: "preserved side", cols: r, want: notNull,
			sql: "SELECT y.r FROM tb AS y LEFT JOIN " + d + " USING (r) WHERE r IS NOT NULL"},
		{name: "INNER JOIN", cols: r, want: notNull,
			sql: "SELECT y.r FROM " + d + " JOIN tb AS y USING (r) WHERE r IS NOT NULL"},
		{name: "qualified filter", cols: r, want: notNull,
			sql: "SELECT y.r FROM " + d + " LEFT JOIN tb AS y USING (r) WHERE y.r IS NOT NULL"},
		{name: "qualified filter, alias reused in a derived table", cols: r, want: notNull,
			sql: "SELECT y.r FROM (SELECT y.id AS r FROM ta AS y) AS d LEFT JOIN tb AS y USING (r) WHERE y.r IS NOT NULL"},
		{name: "another column merged", cols: r, want: notNull,
			sql: "SELECT y.r FROM (SELECT x.n AS n FROM ta AS x) AS d LEFT JOIN tb AS y USING (n) WHERE r IS NOT NULL"},
		{name: "ON merges nothing", cols: r, want: notNull,
			sql: "SELECT y.r FROM (SELECT x.n AS k FROM ta AS x) AS d LEFT JOIN tb AS y ON y.n = d.k WHERE r IS NOT NULL"},
		{name: "merged only inside a derived table", cols: r, want: notNull,
			sql: "SELECT y.r FROM (SELECT 1 AS one FROM ta AS p JOIN ta AS q USING (r)) AS d LEFT JOIN tb AS y ON y.n = d.one WHERE r IS NOT NULL"},
	}
}

// mergedFold: the merged name folds like every column name.
func mergedFold() []foldCase {
	return []foldCase{{name: "USING spelled apart", cols: []dialect.ColumnDesc{col("r", oidTB, 3)}, want: []bool{true},
		sql: "SELECT y.r FROM (SELECT x.id AS r FROM ta AS x) AS d LEFT JOIN tb AS y USING (R) WHERE r IS NOT NULL"}}
}

func mergedRight() []foldCase {
	const d = "(SELECT x.id AS r FROM ta AS x) AS d"
	r := []dialect.ColumnDesc{col("r", oidTB, 3)}
	return []foldCase{
		{name: "RIGHT JOIN", cols: r, want: []bool{true},
			sql: "SELECT y.r FROM tb AS y RIGHT JOIN " + d + " USING (r) WHERE r IS NOT NULL"},
		{name: "RIGHT JOIN, preserved side", cols: r, want: []bool{false},
			sql: "SELECT y.r FROM " + d + " RIGHT JOIN tb AS y USING (r) WHERE r IS NOT NULL"},
	}
}

// SQLite accepts FROM items of one name; a merged column qualified with it is
// the first item's.
func mergedSharedAlias() []foldCase {
	const d = "(SELECT x.id AS r, x.n AS k FROM ta AS x)"
	r := []dialect.ColumnDesc{col("r", oidTB, 3)}
	m := []dialect.ColumnDesc{{Name: "m"}}
	null, notNull := []bool{true}, []bool{false}
	return []foldCase{
		{name: "shared alias, derived table", cols: r, want: null,
			sql: "SELECT y.r FROM " + d + " AS y LEFT JOIN tb AS y USING (r) WHERE y.r IS NOT NULL"},
		{name: "shared alias, CTE and NATURAL", cols: r, want: null,
			sql: "WITH y AS " + d + " SELECT y.r FROM y NATURAL LEFT JOIN tb AS y WHERE y.r IS NOT NULL"},
		{name: "alias shared with a guarded relation", cols: r, want: null,
			sql: "SELECT y.r FROM " + d + " AS d\n@if-present(p)\nLEFT JOIN ta AS y USING (r)\n@endif\nLEFT JOIN tb AS y USING (r)\nWHERE y.r IS NOT NULL AND d.k = :p"},
		{name: "shared alias spelled apart", cols: r, want: null,
			sql: "SELECT y.r FROM " + d + " AS Y LEFT JOIN tb AS y USING (r) WHERE y.r IS NOT NULL"},
		{name: "alias named like an unaliased table", cols: r, want: null,
			sql: "SELECT tb.r FROM " + d + " AS tb LEFT JOIN tb USING (r) WHERE tb.r IS NOT NULL"},
		{name: "alias named like an unaliased table function", cols: []dialect.ColumnDesc{col("id", oidTB, 1)}, want: null,
			sql: "SELECT json_each.id FROM json_each('[1]') LEFT JOIN tb AS json_each USING (id) WHERE json_each.id IS NOT NULL"},

		{name: "alias shared with a join group", cols: r, want: null,
			sql: "SELECT y.r FROM (" + d + " AS d CROSS JOIN (SELECT 1 AS one) AS e) AS y LEFT JOIN tb AS y USING (r) WHERE y.r IS NOT NULL"},
		{name: "alias shared with a join group, spelled apart", cols: r, want: null,
			sql: "SELECT y.r FROM (" + d + " AS d CROSS JOIN (SELECT 1 AS one) AS e) AS Y LEFT JOIN tb AS y USING (r) WHERE y.r IS NOT NULL"},
		{name: "alias shared with a relation in a join group", cols: r, want: null,
			sql: "SELECT g.r FROM (SELECT 1 AS one) AS e LEFT JOIN (tb AS y) AS g ON g.id = e.one CROSS JOIN " + d + " AS y WHERE y.r IS NOT NULL"},

		{name: "join group without an alias", cols: r, want: notNull,
			sql: "SELECT y.r FROM ((SELECT 1 AS one) AS e LEFT JOIN tb AS y ON y.id = e.one) WHERE y.r IS NOT NULL"},
		{name: "beside a subquery without an alias", cols: r, want: notNull,
			sql: "SELECT y.r FROM " + d + " LEFT JOIN tb AS y USING (r) WHERE y.r IS NOT NULL"},
		{name: "beside another join group", cols: r, want: notNull,
			sql: "SELECT y.r FROM (" + d + " AS d CROSS JOIN (SELECT 1 AS one) AS e) AS g LEFT JOIN tb AS y USING (r) WHERE y.r IS NOT NULL"},
		{name: "shared alias, preserved side", cols: r, want: notNull,
			sql: "SELECT y.r FROM tb AS y LEFT JOIN " + d + " AS y USING (r) WHERE y.r IS NOT NULL"},
		{name: "shared alias, inner join second", cols: r, want: null, // conservative: the join makes both columns equal
			sql: "SELECT y.r FROM " + d + " AS y JOIN tb AS y USING (r) WHERE y.r IS NOT NULL"},
		{name: "shared alias, null-extended item first", cols: r, want: null, // conservative: y.r is tb's
			sql: "SELECT y.r FROM ta AS o LEFT JOIN tb AS y USING (r) LEFT JOIN " + d + " AS y USING (r) WHERE y.r IS NOT NULL"},
		{name: "aggregate, shared alias, first item null-extended", cols: m, want: null,
			sql: "SELECT max(y.id) AS m FROM ta AS o LEFT JOIN (SELECT 99 AS id) AS y USING (id) JOIN tb AS y USING (id) GROUP BY o.id"},
		{name: "aggregate, shared alias, NATURAL", cols: m, want: null,
			sql: "SELECT max(y.id) AS m FROM ta AS o NATURAL LEFT JOIN (SELECT 99 AS id) AS y NATURAL JOIN tb AS y GROUP BY o.id"},
		{name: "aggregate, shared alias, preserved side first", cols: m, want: notNull,
			sql: "SELECT max(y.id) AS m FROM tb AS y LEFT JOIN (SELECT 99 AS id) AS y USING (id) GROUP BY y.id"},
		{name: "aggregate, shared alias, column not merged", cols: m, want: notNull,
			sql: "SELECT max(y.id) AS m FROM ta AS o LEFT JOIN (SELECT 99 AS n) AS y USING (n) JOIN tb AS y USING (n) GROUP BY o.id"},
		{name: "aggregate, own alias", cols: m, want: notNull,
			sql: "SELECT max(y.id) AS m FROM ta AS o LEFT JOIN (SELECT 99 AS id) AS g USING (id) JOIN tb AS y USING (id) GROUP BY o.id"},
		{name: "shared alias, column not merged", cols: r, want: notNull,
			sql: "SELECT y.r FROM (SELECT x.n AS n FROM ta AS x) AS y LEFT JOIN tb AS y USING (n) WHERE y.r IS NOT NULL"},
	}
}

func TestAnalyze_MergedFilter_SQLite(t *testing.T) {
	runFoldCases(t, sqlite.Profile{}, sqlite.Frontend{}, slices.Concat(mergedFilters(), mergedFold(), mergedSharedAlias()))
}

func TestAnalyze_MergedFilter_MySQL(t *testing.T) {
	runFoldCases(t, mysql.Profile{}, mysql.Frontend{}, slices.Concat(mergedFilters(), mergedFold(), mergedRight()))
	runMySQLHazardCases(t, []foldCase{
		// One name or two, depending on lower_case_table_names.
		{name: "alias that may be the table's name", cols: []dialect.ColumnDesc{col("r", oidTB, 3)}, want: []bool{true},
			sql: "SELECT tb.r FROM (SELECT x.id AS r FROM ta AS x) AS TB LEFT JOIN tb USING (r) WHERE tb.r IS NOT NULL"},
		{name: "aliases that may be one name", cols: []dialect.ColumnDesc{col("r", oidTB, 3)}, want: []bool{true},
			sql: "SELECT Y.r FROM (SELECT x.id AS r FROM ta AS x) AS y LEFT JOIN tb AS Y USING (r) WHERE Y.r IS NOT NULL"},
	})
}

func TestAnalyze_MergedFilter_Postgres(t *testing.T) {
	r := []dialect.ColumnDesc{col("r", oidTB, 3)}
	runFoldCases(t, postgres.Profile{}, postgres.Frontend{}, slices.Concat(mergedFilters(), mergedRight(), []foldCase{
		{name: "FULL JOIN", cols: r, want: []bool{true},
			sql: "SELECT y.r FROM tb AS y FULL JOIN (SELECT x.id AS r FROM ta AS x) AS d USING (r) WHERE r IS NOT NULL"},
		{name: "DELETE USING", cols: r, want: []bool{true},
			sql: "DELETE FROM te AS t USING (SELECT x.id AS r FROM ta AS x) AS d LEFT JOIN tb AS y USING (r) WHERE r IS NOT NULL RETURNING y.r"},
	}))
}

// The alias of a join group hides the relations in it, so a name they share
// with something else in the FROM clause means that.
func TestAnalyze_HiddenRelation_Postgres(t *testing.T) {
	r := []dialect.ColumnDesc{col("r", oidTB, 3)}
	null, notNull := []bool{true}, []bool{false}
	const group = "((SELECT 1 AS k) AS e LEFT JOIN tb AS y ON y.id = e.k) AS g"
	runFoldCases(t, postgres.Profile{}, postgres.Frontend{}, []foldCase{
		{name: "USING alias", cols: r, want: null,
			sql: "SELECT g.r FROM " + group + " FULL JOIN (SELECT x.id AS r FROM ta AS x) AS c USING (r) AS y WHERE y.r IS NOT NULL"},
		{name: "derived table", cols: r, want: null,
			sql: "SELECT g.r FROM " + group + " CROSS JOIN (SELECT x.id AS r FROM ta AS x) AS y WHERE y.r IS NOT NULL"},
		{name: "aggregate argument", cols: []dialect.ColumnDesc{{Name: "m"}}, want: null,
			sql: "SELECT max(y.id) AS m FROM (tb AS y CROSS JOIN (SELECT 1 AS k) AS e) AS g LEFT JOIN (SELECT 9 AS id) AS y ON y.id = g.id GROUP BY g.k"},

		{name: "visible relation second", cols: r, want: null, // conservative
			sql: "SELECT y.r FROM (ta AS y CROSS JOIN (SELECT 1 AS k) AS e) AS g LEFT JOIN tb AS y ON y.id = g.id WHERE y.r IS NOT NULL"},

		{name: "visible relation first", cols: r, want: notNull,
			sql: "SELECT y.r FROM tb AS y CROSS JOIN (te AS y CROSS JOIN (SELECT 1 AS k) AS e) AS g WHERE y.r IS NOT NULL"},
		{name: "group without an alias", cols: r, want: notNull,
			sql: "SELECT y.r FROM ((SELECT 1 AS k) AS e LEFT JOIN tb AS y ON y.id = e.k) WHERE y.r IS NOT NULL"},
	})
}

// A column list gives the columns other names than the catalog's, so a name
// says nothing about the catalog column of that name.
func TestAnalyze_ColumnList_Postgres(t *testing.T) {
	r, m := []dialect.ColumnDesc{col("n", oidTB, 3)}, []dialect.ColumnDesc{{Name: "m"}}
	null, notNull := []bool{true}, []bool{false}
	const group = "(tb AS y CROSS JOIN (SELECT 1 AS k) AS e) AS g(id, r, n)"
	runFoldCases(t, postgres.Profile{}, postgres.Frontend{}, []foldCase{
		{name: "qualified filter", cols: r, want: null,
			sql: "SELECT y.n FROM tb AS y(id, r, n) WHERE y.r IS NOT NULL"},
		{name: "bare filter", cols: r, want: null,
			sql: "SELECT y.n FROM tb AS y(id, r, n) WHERE r IS NOT NULL"},
		{name: "bare filter, join group", cols: r, want: null,
			sql: "SELECT g.n FROM " + group + " WHERE r IS NOT NULL"},
		{name: "bare filter, group in a group", cols: r, want: null,
			sql: "SELECT h.n FROM ((tb AS y CROSS JOIN (SELECT 1 AS k) AS e) AS g CROSS JOIN (SELECT 1 AS k) AS f) AS h(id, r, n) WHERE r IS NOT NULL"},
		{name: "qualified aggregate argument", cols: m, want: null,
			sql: "SELECT max(y.n) AS m FROM tb AS y(id, r, n) GROUP BY y.id"},
		{name: "bare aggregate argument", cols: m, want: null,
			sql: "SELECT max(n) AS m FROM tb AS y(id, r, n) GROUP BY y.id"},
		{name: "bare aggregate argument, join group", cols: m, want: null,
			sql: "SELECT max(n) AS m FROM " + group + " GROUP BY g.id"},

		{name: "alias without a list", cols: r, want: notNull,
			sql: "SELECT y.r FROM tb AS y WHERE y.r IS NOT NULL"},
		{name: "beside a relation with a list", cols: r, want: null, // conservative: x's column of that name is hidden
			sql: "SELECT y.r FROM tb AS y CROSS JOIN ta AS x(a, b, c) WHERE r IS NOT NULL"},
		{name: "USING alias", cols: r, want: notNull,
			sql: "SELECT y.r FROM tb AS y JOIN ta AS x USING (id) AS j WHERE y.r IS NOT NULL"},
		{name: "join group without a list", cols: r, want: notNull,
			sql: "SELECT g.r FROM (tb AS y CROSS JOIN (SELECT 1 AS k) AS e) AS g WHERE r IS NOT NULL"},
	})
}
