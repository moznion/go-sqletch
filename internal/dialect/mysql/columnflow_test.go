package mysql

import (
	"testing"

	"github.com/moznion/go-sqletch/internal/dialect/dialecttest"
)

func TestColumnFlow(t *testing.T) {
	dialecttest.RunColumnFlow(t, Frontend{}, append(dialecttest.ColumnFlowCases("?", "?", "?"), []dialecttest.ColumnFlowCase{
		{SQL: "INSERT INTO t SET a = ?, b = NULL", Want: "a=param@22 b=null"},
		{SQL: "INSERT INTO t () VALUES ()", Want: ""},
		{SQL: "REPLACE INTO t (a) VALUES (CAST(? AS BINARY))", Want: "a=other"},
		{SQL: "INSERT INTO t (id, a) VALUES (?, ?) ON DUPLICATE KEY UPDATE a = VALUES(a), b = ?",
			Want: "id=param@30 a=param@33 arm:a=other arm:b=param@79"},
		{SQL: "UPDATE t JOIN u ON u.id = t.id SET u.a = ? WHERE t.id <=> ? AND u.id = ?", Want: "u.a=param@41 eq[u id]@71"},
		{SQL: "SELECT d.t.a, d.t.* FROM d.t", Want: "item{d.t.a @7} item{star d.t @14}"},
	}...))
}
