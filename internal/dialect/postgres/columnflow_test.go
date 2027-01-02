package postgres

import (
	"testing"

	"github.com/moznion/go-sqletch/internal/dialect/dialecttest"
)

func TestColumnFlow(t *testing.T) {
	dialecttest.RunColumnFlow(t, Frontend{}, append(dialecttest.ColumnFlowCases("$1", "$2", "$3"), []dialecttest.ColumnFlowCase{
		{SQL: "INSERT INTO t (a, b) VALUES ($1::bytea, DEFAULT)", Want: "a=other b=other"},
		{SQL: "INSERT INTO t (a, b[1], c.x) VALUES ($1, $2, $3)", Want: "a=param@37 b=other c=other"},
		{SQL: "INSERT INTO t DEFAULT VALUES", Want: ""},
		{SQL: "UPDATE t SET (a, b) = ($1, $2) WHERE id = $3", Want: "a=other b=other eq[id]@42"},
		{SQL: "UPDATE t SET a = $1 WHERE id = $2::bigint AND x OPERATOR(pg_catalog.=) $3", Want: "a=param@17"},
		{SQL: "SELECT (t).*, t.* FROM t", Want: "item{star} item{star t @14}"},
		{SQL: "SELECT DISTINCT ON (a) a FROM t", Want: "item{a @23}"},
		{SQL: "SELECT a FROM t GROUP BY GROUPING SETS ((1), (2))", Want: "item{a @7} ord[1 2]"},
		{SQL: "INSERT INTO t (id, a) VALUES ($1, $2) ON CONFLICT (id) DO UPDATE SET a = excluded.a RETURNING id, a AS z",
			Want: "id=param@30 a=param@34 arm:a=other item{id @94} item{a z @98}"},
		{SQL: "WITH w AS (UPDATE t SET a = $1 RETURNING *) SELECT 1", Want: "item{-}"},
	}...))
}
