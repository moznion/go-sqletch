package sqlite

import (
	"testing"

	"github.com/moznion/go-sqletch/internal/dialect/dialecttest"
)

func TestColumnFlow(t *testing.T) {
	dialecttest.RunColumnFlow(t, Frontend{}, append(dialecttest.ColumnFlowCases("?", "?", "?"), []dialecttest.ColumnFlowCase{
		{SQL: "INSERT INTO t DEFAULT VALUES", Want: ""},
		{SQL: "UPDATE t SET (a, b) = (?, ?) WHERE id = ?", Want: "a=other b=other eq[id]@40"},
		{SQL: "UPDATE t SET a = CAST(? AS BLOB) WHERE a ISNULL AND b NOTNULL", Want: "a=other null@39 null@52"},
		{SQL: "INSERT INTO t (id, a) VALUES (?, ?) ON CONFLICT (id) DO UPDATE SET a = excluded.a RETURNING id, a AS z",
			Want: "id=param@30 a=param@33 arm:a=other item{id @92} item{a z @96}"},
		{SQL: "SELECT 'é', a FROM t WHERE id = ?", Want: "item{-} item{a @13} eq[id]@33"},
		{SQL: "SELECT a FROM t ORDER BY 1 COLLATE NOCASE", Want: "item{a @7} ord[1]"},
	}...))
}
