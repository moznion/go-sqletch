//go:build devdb

package cli

import "testing"

// A placeholder that joins the token before it would turn a string of
// the template into SQL of the statement, with an OR in it that the
// weaver, which reads the template's tokens, does not see.
func TestPolicyWeaveNoLeak_PlaceholderInDollarQuote_Postgres(t *testing.T) {
	checkStatements(t, postgresLeakDialect, newPostgresLeakEngine(t), []string{
		"SELECT h.secret AS s0 FROM orders AS h WHERE h.k = :f AND $:f$$ <> '' OR TRUE --$$",
		"SELECT h.secret AS s0 FROM orders AS h WHERE h.k = 1 OR $:f$$ <> '' --$$",
		"UPDATE orders SET v = 9 WHERE k = 1 AND $:f$$ <> '' OR TRUE --$$",
	})
}
