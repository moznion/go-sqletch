//go:build devdb

package cli

import "testing"

// Square brackets (PostgreSQL's ARRAY[…] and subscripts) and braces
// (MySQL's ODBC escape {name expr}) nest like parentheses: a comma, AND
// or OR inside them belongs to the bracketed expression, not to the
// clause (design 14 §11.13). Each statement is woven and executed; a
// conjunct placed or credited inside the brackets shows as a tenant-2
// row or as tenant 2's rows changing the answer.
func checkBracketNesting(t *testing.T, d leakDialect, eng leakEngine, srcs []string) {
	t.Helper()
	for _, sql := range srcs {
		for variant := range 2 {
			usable, f := judgeCase(t, d, eng, leakCase{src: "-- name: Q :many\n" + sql + "\n", influence: true}, variant)
			if f != "" {
				t.Errorf("policy variant %d:\n%s", variant, f)
			} else if !usable {
				t.Errorf("policy variant %d: the statement was refused or does not run:\n%s", variant, sql)
			}
		}
	}
}

func TestPolicyWeaveNoLeak_Brackets_Postgres(t *testing.T) {
	checkBracketNesting(t, postgresLeakDialect, newPostgresLeakEngine(t), []string{
		// a comma inside the brackets is not the end of the ON
		"SELECT o.secret AS s0, a.id AS r FROM acc AS a LEFT JOIN orders AS o ON ARRAY[a.k = 1, a.g = 1] @> ARRAY[o.v = 1] LIMIT 10",
		"SELECT o.secret AS s0, a.id AS r FROM acc AS a LEFT JOIN orders AS o ON o.acc_id = a.id AND ARRAY[true, false] @> ARRAY[o.v = 1] LIMIT 10",
		"SELECT o.secret AS s0, a.id AS r FROM acc AS a LEFT JOIN orders AS o ON o.acc_id = a.id AND ARRAY[true, false] @> ARRAY[o.v = 1] OR o.k = 1 LIMIT 10",
		"SELECT o.secret AS s0, a.id AS r FROM orders AS o RIGHT JOIN acc AS a ON ARRAY[a.k = 1, a.g = 1] @> ARRAY[o.v = 1] LIMIT 10",
		"SELECT c.s0 FROM (SELECT o.secret AS s0 FROM acc AS a LEFT JOIN orders AS o ON ARRAY[a.k = 1, a.g = 1] @> ARRAY[o.v = 1]) AS c LIMIT 10",
		"SELECT o.secret AS s0, a.id AS r FROM acc AS a LEFT JOIN orders AS o ON (ARRAY[o.k, o.v])[1] = a.k LIMIT 10",
		// a conjunct written inside the brackets is not the clause's
		"SELECT o.secret AS s0 FROM orders AS o WHERE ARRAY[o.v = 5 AND (o.tenant_id = :tid) AND o.k = 5] <> ARRAY[true] LIMIT 10",
		"SELECT o.secret AS s0 FROM orders AS o WHERE ARRAY[o.v = 5 AND o.tenant_id = :tid AND o.k = 5] <> ARRAY[true] LIMIT 10",
		"SELECT o.secret AS s0, a.id AS r FROM acc AS a LEFT JOIN orders AS o ON ARRAY[o.v = 5 AND (o.tenant_id = :tid) AND o.k = 5] <> ARRAY[true] LIMIT 10",
		// an OR inside the brackets is not the clause's either
		"SELECT o.secret AS s0 FROM orders AS o WHERE ARRAY[o.v = 1 OR o.k = 1] = ARRAY[true] LIMIT 10",
	})
}

func TestPolicyWeaveNoLeak_Braces_MySQL(t *testing.T) {
	checkBracketNesting(t, mysqlLeakDialectFor(), newMySQLLeakEngine(t), []string{
		"SELECT o.secret AS s0 FROM orders AS o WHERE NOT {fn o.v = 5 AND (o.tenant_id = :tid) AND o.k = 5} LIMIT 10",
		"SELECT o.secret AS s0 FROM orders AS o WHERE 0 = {x o.v = 5 AND (o.tenant_id = :tid) AND o.k = 5} LIMIT 10",
		"SELECT o.secret AS s0, a.id AS r FROM acc AS a LEFT JOIN orders AS o ON NOT {x o.v = 5 AND (o.tenant_id = :tid) AND o.k = 5} LIMIT 10",
		"SELECT o.secret AS s0 FROM orders AS o WHERE 1 = {x o.v = 1 OR o.k = 1} LIMIT 10",
	})
}
