package cli

import "testing"

// SQLite reads U+FEFF at a token start, and a form feed, as white space,
// so a table name behind one is the designated table.
func TestPolicyWeaveNoLeak_WhitespaceBytes_SQLite(t *testing.T) {
	const bom = "\ufeff"
	stmts := []string{
		"SELECT h.secret AS s0 FROM " + bom + "orders AS h",
		"SELECT h.secret AS s0 FROM " + bom + bom + "orders AS h WHERE h.k = 1 " + bom + "OR h.v = 0",
		"SELECT h.secret AS s0 FROM acc AS a JOIN " + bom + "orders AS h ON h.acc_id = a.id",
		"SELECT h.secret AS s0 FROM acc AS a LEFT JOIN " + bom + "orders AS h ON h.acc_id = a.id " + bom + "OR h.v = 0",
		"SELECT h.secret AS s0 FROM main." + bom + "orders AS h",
		"SELECT h.secret AS s0 FROM\forders AS h",
		"SELECT h.secret AS s0 FROM orders AS h WHERE h.k = 1\fOR h.v = 0",
		"UPDATE " + bom + "orders SET v = 9 WHERE k = 1",
		"DELETE FROM " + bom + "orders WHERE k = 1",
	}
	d := sqliteLeakDialect
	if n := checkStatements(t, d, newSQLiteLeakEngine(t), stmts); n != len(stmts) {
		t.Errorf("%d of %d statements were woven", n, len(stmts))
	}
}
