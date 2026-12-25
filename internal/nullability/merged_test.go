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

func TestAnalyze_MergedFilter_SQLite(t *testing.T) {
	runFoldCases(t, sqlite.Profile{}, sqlite.Frontend{}, slices.Concat(mergedFilters(), mergedFold()))
}

func TestAnalyze_MergedFilter_MySQL(t *testing.T) {
	runFoldCases(t, mysql.Profile{}, mysql.Frontend{}, slices.Concat(mergedFilters(), mergedFold(), mergedRight()))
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
