package nullability

import (
	"testing"

	"github.com/moznion/go-sqletch/internal/dialect"
	"github.com/moznion/go-sqletch/internal/dialect/sqlite"
)

// SQLite attributes a scalar subquery in RETURNING to the base column it
// selects, as in a select list, and the subquery is NULL when no row matches.
// The engine's side is TestSQLiteNullabilitySoundnessAdversarial in
// internal/e2e.
func TestAnalyze_ReturningSublink_SQLite(t *testing.T) {
	id, n := col("id", oidTB, 1), col("n", oidTB, 2)
	cols := func(c ...dialect.ColumnDesc) []dialect.ColumnDesc { return c }
	const null, notNull = true, false
	const sub = "(SELECT b.n FROM tb AS b WHERE b.id = 99)"

	runFoldCases(t, sqlite.Profile{}, sqlite.Frontend{}, []foldCase{
		{name: "UPDATE", cols: cols(id, n), want: []bool{notNull, null},
			sql: "UPDATE tb SET n = 1 RETURNING id, " + sub},
		{name: "INSERT", cols: cols(n, id), want: []bool{null, notNull},
			sql: "INSERT INTO tb (id, n) VALUES (1, 1) RETURNING (" + sub + ") AS x, id"},
		{name: "DELETE", cols: cols(n, n), want: []bool{notNull, null},
			sql: "DELETE FROM tb RETURNING n, " + sub},
		{name: "beside a star", cols: cols(id, n, col("r", oidTB, 3), n), want: []bool{null, null, null, null},
			sql: "DELETE FROM tb RETURNING *, " + sub},
		{name: "star alone", cols: cols(id, n, col("r", oidTB, 3)), want: []bool{notNull, notNull, null},
			sql: "DELETE FROM tb RETURNING *"},
		{name: "a subquery elsewhere", cols: cols(id, n), want: []bool{notNull, notNull},
			sql: "DELETE FROM tb WHERE n = " + sub + " RETURNING id, n"},
	})
}
