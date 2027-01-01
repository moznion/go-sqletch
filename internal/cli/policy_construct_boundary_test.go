package cli

import "testing"

// A clause construct directly behind a table name: the synthesized WHERE
// stands between them and must not join the name.
var whereBehindAName = []string{
	"SELECT h.secret AS s0 FROM orders AS h@order-by(s)\n@key(a) h.id\n@end",
	"SELECT h.secret AS s0 FROM orders AS h@choose(m)\n@case(a) ORDER BY h.id\n@case(b) ORDER BY h.v\n@end",
	"SELECT h.secret AS s0 FROM acc AS a JOIN orders AS h ON h.acc_id = a.id AND h.v <> 1@order-by(s)\n@key(a) h.id\n@end",
	"SELECT h.secret AS s0 FROM acc AS a JOIN orders AS h ON (h.acc_id = a.id)@order-by(s)\n@key(a) h.id\n@end",
}

// Templates whose guard-off shape joins the text around the guarded
// block into other SQL.
var joinedWithoutTheGuard = []string{
	// MySQL: RAND(tenant_id = 1) in place of the conjunct
	"SELECT h.secret AS s0 FROM (SELECT 5 AS r) AS q JOIN orders AS h ON q.r = 5 WHERE h.k + 9 <> r@if-present(f) AND h.v = :f @endifAND (h.tenant_id = :tid)",
	// every dialect: an inner join with a table alias oLEFT
	"SELECT h.secret AS s0 FROM acc AS a JOIN acc AS b ON b.id = a.id JOIN acc@if-present(f) ON acc.id = :f @endifLEFT JOIN orders AS h ON h.acc_id = a.id",
	"SELECT a.id AS n FROM acc@if-present(f) JOIN acc AS b ON (b.id = :f) @endifLEFT JOIN orders AS a ON a.acc_id = 1",
}

func checkConstructBoundaries(t *testing.T, d leakDialect, eng leakEngine) {
	t.Helper()
	for _, s := range whereBehindAName {
		for v := range 2 {
			ok, f := judgeCase(t, d, eng, statementCase(d, s), v)
			if f != "" {
				t.Errorf("%s", f)
			} else if !ok {
				t.Errorf("did not run:\n%s", s)
			}
		}
	}
	for _, s := range joinedWithoutTheGuard {
		for v := range 2 {
			if _, f := judgeCase(t, d, eng, statementCase(d, s), v); f != "" {
				t.Errorf("%s", f)
			}
		}
	}
}

func TestPolicyWeaveNoLeak_ConstructBoundaries_SQLite(t *testing.T) {
	checkConstructBoundaries(t, sqliteLeakDialect, newSQLiteLeakEngine(t))
}
