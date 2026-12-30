package nullability

import (
	"testing"

	"github.com/moznion/go-sqletch/internal/dialect"
	"github.com/moznion/go-sqletch/internal/dialect/postgres"
)

// PostgreSQL 18 reads the row before or after the change through `old` and
// `new` in RETURNING, and attributes such a column to the target table like
// a plain one. The row that the statement does not have is all NULL: `old`
// for an INSERT, `new` for a DELETE. The server's side is
// TestPostgres18ReturningOldNew in internal/e2e.
func TestAnalyze_ReturningOldNew_Postgres(t *testing.T) {
	id, n := col("id", oidTB, 1), col("n", oidTB, 2)
	cols := func(c ...dialect.ColumnDesc) []dialect.ColumnDesc { return c }
	expr := dialect.ColumnDesc{Name: "e"}
	const null, notNull = true, false

	runFoldCases(t, postgres.Profile{}, postgres.Frontend{}, []foldCase{
		{name: "INSERT old", cols: cols(id, n), want: []bool{null, null},
			sql: "INSERT INTO tb (id, n) VALUES (1, 1) RETURNING old.id, old.n"},
		{name: "INSERT old beside new and a plain column", cols: cols(n, n, id), want: []bool{null, notNull, notNull},
			sql: "INSERT INTO tb (id, n) VALUES (1, 1) RETURNING old.n AS o, new.n, id"},
		{name: "upsert old", cols: cols(n, n), want: []bool{null, notNull},
			sql: "INSERT INTO tb (id, n) VALUES (1, 1) ON CONFLICT (id) DO UPDATE SET n = EXCLUDED.n RETURNING old.n AS o, new.n"},
		{name: "INSERT old star", cols: cols(id, n, n, n), want: []bool{null, null, null, null},
			sql: "INSERT INTO tb (id, n) VALUES (1, 1) RETURNING old.*, new.n"},
		{name: "INSERT old in a row field", cols: cols(n, id), want: []bool{null, notNull},
			sql: "INSERT INTO tb (id, n) VALUES (1, 1) RETURNING (old).n, id"},
		{name: "INSERT old in an expression", cols: cols(expr, id), want: []bool{null, notNull},
			sql: "INSERT INTO tb (id, n) VALUES (1, 1) RETURNING old.n + 1 AS e, id"},
		{name: "INSERT old as a whole row", cols: cols(n, n, expr, id), want: []bool{null, null, null, notNull},
			sql: "INSERT INTO tb (id, n) VALUES (1, 1) RETURNING n(old), (old::tb).n, old IS NULL AS e, id"},
		{name: "DELETE new as a whole row", cols: cols(n, n, id), want: []bool{null, null, notNull},
			sql: "DELETE FROM tb RETURNING n(new), (new::tb).n, id"},
		{name: "INSERT quoted old", cols: cols(n), want: []bool{null},
			sql: `INSERT INTO tb (id, n) VALUES (1, 1) RETURNING "old".n`},
		{name: "DELETE new", cols: cols(n, n, id), want: []bool{null, notNull, notNull},
			sql: "DELETE FROM tb RETURNING new.n AS x, old.n, id"},
		{name: "DELETE new past a filter", cols: cols(col("r", oidTB, 3), col("r", oidTB, 3)), want: []bool{null, notNull},
			sql: "DELETE FROM tb WHERE tb.r IS NOT NULL RETURNING new.r AS x, old.r"},
		{name: "DELETE new star", cols: cols(id, n, n, n), want: []bool{null, null, null, null},
			sql: "DELETE FROM tb RETURNING new.*, old.n"},
		{name: "DELETE new behind a join group's alias", cols: cols(n), want: []bool{null},
			sql: "DELETE FROM tb USING (ta AS new CROSS JOIN ta AS z) AS g RETURNING new.n"},

		// Both rows exist for every row an UPDATE returns.
		{name: "UPDATE old and new", cols: cols(n, n), want: []bool{notNull, notNull},
			sql: "UPDATE tb SET n = 1 RETURNING old.n AS o, new.n"},
		{name: "UPDATE old and new stars", cols: cols(id, n, col("r", oidTB, 3), id, n, col("r", oidTB, 3)), want: []bool{notNull, notNull, null, notNull, notNull, null},
			sql: "UPDATE tb SET n = 1 RETURNING old.*, new.*"},
		{name: "UPDATE whole rows", cols: cols(n, n), want: []bool{notNull, notNull},
			sql: "UPDATE tb SET n = 1 RETURNING n(old), (new::tb).n"},
		// A relation of that name is what the qualifier means.
		{name: "INSERT target named old as a whole row", cols: cols(n, n), want: []bool{notNull, notNull},
			sql: "INSERT INTO tb AS old (id, n) VALUES (1, 1) RETURNING n(old), (old::tb).n"},
		{name: "INSERT target named old", cols: cols(n), want: []bool{notNull},
			sql: "INSERT INTO tb AS old (id, n) VALUES (1, 1) RETURNING old.n"},
		{name: "DELETE target named new", cols: cols(n), want: []bool{notNull},
			sql: "DELETE FROM tb AS new RETURNING new.n"},
		{name: "DELETE USING a relation named new", cols: cols(col("n", oidTA, 2)), want: []bool{notNull},
			sql: "DELETE FROM tb USING ta AS new RETURNING new.n"},
		// The names mean nothing outside RETURNING, and an other qualifier is plain.
		{name: "INSERT plain columns", cols: cols(id, n), want: []bool{notNull, notNull},
			sql: "INSERT INTO tb (id, n) VALUES (1, 1) RETURNING tb.id, n"},
		{name: "a column named old", cols: cols(id), want: []bool{notNull},
			sql: "INSERT INTO tb (id, n) VALUES (1, 1) RETURNING id AS old"},
		{name: "SELECT from a relation named old", cols: cols(n), want: []bool{notNull},
			sql: "SELECT old.n FROM tb AS old"},

		// A data-modifying CTE hands the columns on with the same source.
		{name: "INSERT old through a CTE", cols: cols(n), want: []bool{null},
			sql: "WITH m AS (INSERT INTO tb (id, n) VALUES (1, 1) RETURNING old.n) SELECT m.n FROM m JOIN tb AS z ON true"},
	})
}
