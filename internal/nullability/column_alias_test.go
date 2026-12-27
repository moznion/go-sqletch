package nullability

import (
	"testing"

	"github.com/moznion/go-sqletch/internal/cache"
	"github.com/moznion/go-sqletch/internal/dialect"
	"github.com/moznion/go-sqletch/internal/dialect/mysql"
	"github.com/moznion/go-sqletch/internal/dialect/postgres"
	"github.com/moznion/go-sqletch/internal/dialect/sqlite"
)

// A column list after a table's or join group's alias renames the columns in
// order, so a name of the catalog can mean another column, or none.
func TestAnalyze_ColumnAliases_Postgres(t *testing.T) {
	const d = "(SELECT x.id AS id, x.n AS k FROM ta AS x) AS d"
	const e = "(SELECT 1 AS k) AS e"
	id, r := col("x", oidTB, 1), col("x", oidTB, 3)
	one := func(c dialect.ColumnDesc) []dialect.ColumnDesc { return []dialect.ColumnDesc{c} }
	agg := one(dialect.ColumnDesc{Name: "m"})
	null, notNull := []bool{true}, []bool{false}
	// Dropping a column leaves a gap in the attribute numbers, not in the list.
	dropped := foldCatalog()
	dropped.Tables[1].Cols = []cache.Column{{Name: "id", Att: 2, NotNull: true}, {Name: "r", Att: 3}}

	runFoldCases(t, postgres.Profile{}, postgres.Frontend{}, []foldCase{
		{name: "bare name of another item", cols: one(id), want: null,
			sql: "SELECT y.x FROM " + d + " LEFT JOIN tb AS y(x, n) ON y.x = d.k WHERE id IS NOT NULL"},
		{name: "qualified name of another column", cols: one(r), want: null,
			sql: "SELECT y.x FROM tb AS y(r, n, x) WHERE y.r IS NOT NULL"},
		{name: "bare name of another column", cols: one(r), want: null,
			sql: "SELECT x FROM tb AS y(r, n, x) WHERE r IS NOT NULL"},
		{name: "last name of the list", cols: one(r), want: null,
			sql: "SELECT y.n FROM tb AS y(id, r, n) WHERE y.r IS NOT NULL"},
		{name: "FROM ONLY", cols: one(r), want: null,
			sql: "SELECT y.x FROM ONLY tb AS y(r, n, x) WHERE y.r IS NOT NULL"},
		{name: "TABLESAMPLE", cols: one(r), want: null,
			sql: "SELECT y.x FROM tb AS y(r, n, x) TABLESAMPLE SYSTEM (100) WHERE y.r IS NOT NULL"},
		{name: "DELETE USING", cols: one(r), want: null,
			sql: "DELETE FROM te AS t USING tb AS y(r, n, x) WHERE y.r IS NOT NULL RETURNING y.x"},
		{name: "after a dropped column", cat: dropped, cols: one(r), want: null,
			sql: "SELECT y.id FROM tb AS y(r, id) WHERE y.r IS NOT NULL"},

		{name: "USING merges a new name", cols: one(id), want: null,
			sql: "SELECT y.k FROM " + d + " LEFT JOIN tb AS y(k, n) USING (k) WHERE id IS NOT NULL"},
		{name: "NATURAL merges a new name", cols: one(r), want: null,
			sql: "SELECT y.x FROM tb AS y(r, n, x) NATURAL JOIN (SELECT z.id AS r FROM ta AS z) AS f WHERE r IS NOT NULL"},

		{name: "join group", cols: one(id), want: null,
			sql: "SELECT g.b FROM (" + d + " LEFT JOIN tb AS y ON y.id = d.k) AS g(id, a, b) WHERE id IS NOT NULL"},
		{name: "join group inside a join group", cols: one(r), want: null,
			sql: "SELECT h.x FROM ((tb AS y CROSS JOIN " + e + ") AS g(r, n, x) CROSS JOIN (SELECT 2 AS q) AS f) AS h WHERE r IS NOT NULL"},
		{name: "join group around a join group", cols: one(r), want: null,
			sql: "SELECT h.x FROM ((tb AS y CROSS JOIN " + e + ") AS g CROSS JOIN (SELECT 2 AS q) AS f) AS h(r, n, x) WHERE r IS NOT NULL"},

		{name: "aggregate, qualified", cols: agg, want: null,
			sql: "SELECT max(y.id) AS m FROM tb AS y(r, n, id) GROUP BY y.r"},
		{name: "aggregate, bare", cols: agg, want: null,
			sql: "SELECT max(id) AS m FROM tb AS y(r, n, id) GROUP BY r"},
		{name: "aggregate, join group", cols: agg, want: null,
			sql: "SELECT max(id) AS m FROM ((SELECT NULL AS k) AS e CROSS JOIN tb AS y) AS g(id, a) GROUP BY n"},

		// Conservative: a new name never makes a column non-null.
		{name: "new name", cols: one(r), want: null,
			sql: "SELECT y.x FROM tb AS y(id, n, x) WHERE y.x IS NOT NULL"},
		{name: "a name that two tables have in the catalog", cols: one(id), want: null,
			sql: "SELECT y.id FROM ta AS x(k) LEFT JOIN tb AS y ON y.id = x.k WHERE id IS NOT NULL"},
		{name: "join group list that keeps the names", cols: one(r), want: null,
			sql: "SELECT g.r FROM (tb AS y CROSS JOIN " + e + ") AS g(id, n, r) WHERE r IS NOT NULL"},

		{name: "beyond the list, qualified", cols: one(r), want: notNull,
			sql: "SELECT y.r FROM tb AS y(x, z) WHERE y.r IS NOT NULL"},
		{name: "beyond the list, bare", cols: one(r), want: notNull,
			sql: "SELECT r FROM tb AS y(x) WHERE r IS NOT NULL"},
		{name: "beyond the list, after a dropped column", cat: dropped, cols: one(r), want: notNull,
			sql: "SELECT y.r FROM tb AS y(x) WHERE y.r IS NOT NULL"},
		{name: "list that keeps the names", cols: one(r), want: notNull,
			sql: "SELECT y.r FROM tb AS y(id, n, r) WHERE y.r IS NOT NULL"},
		{name: "aggregate beyond the list", cols: agg, want: notNull,
			sql: "SELECT max(y.n) AS m FROM tb AS y(x) GROUP BY y.r"},
		{name: "aggregate beyond the list, without GROUP BY", cols: agg, want: null,
			sql: "SELECT max(y.n) AS m FROM tb AS y(x)"},
		{name: "aggregate of a merged name beyond the lists", cols: agg, want: notNull,
			sql: "SELECT max(n) AS m FROM tb AS y(x) JOIN (SELECT 1 AS x) AS e USING (x) GROUP BY x"},
		{name: "list on another table", cols: one(r), want: notNull,
			sql: "SELECT y.r FROM ta AS x(a, b, c) LEFT JOIN tb AS y ON y.id = x.a WHERE y.r IS NOT NULL"},
		{name: "beside a join group with a list", cols: one(r), want: notNull,
			sql: "SELECT y.r FROM tb AS y CROSS JOIN (" + d + " CROSS JOIN " + e + ") AS g(a, b, c) WHERE r IS NOT NULL"},
		{name: "join group with an alias alone", cols: one(r), want: notNull,
			sql: "SELECT g.r FROM (" + e + " LEFT JOIN tb AS y ON y.id = e.k) AS g WHERE r IS NOT NULL"},
		{name: "column without a filter", cols: one(id), want: notNull,
			sql: "SELECT y.x FROM tb AS y(x) WHERE y.r IS NOT NULL"},
	})
}

// MySQL and SQLite accept no column list on a table or join group, so their
// facades never set the fields. The servers' side is
// TestColumnListsOnTablesAreRefused in internal/e2e.
func TestColumnAliases_RefusedByOtherFrontends(t *testing.T) {
	for name, fe := range map[string]dialect.Frontend{"mysql": mysql.Frontend{}, "sqlite": sqlite.Frontend{}} {
		for _, sql := range []string{
			"SELECT y.x FROM tb AS y(x)",
			"SELECT y.x FROM ta JOIN tb AS y(x) ON 1 = 1",
			"SELECT g.x FROM (ta AS x JOIN tb AS y ON 1 = 1) AS g(x)",
		} {
			if _, err := fe.Parse(sql); err == nil {
				t.Errorf("%s accepts %s", name, sql)
			}
		}
	}
}
