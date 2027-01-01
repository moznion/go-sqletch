//go:build devdb

package cli

import "testing"

func TestPolicyWeaveNoLeak_PredicateComment_Postgres(t *testing.T) {
	checkPredicates(t, postgresLeakDialect, newPostgresLeakEngine(t), commentPredicates, append(commentSetOps, commentStatements...))
}

func TestPolicyWeaveNoLeak_PredicateComment_MySQL(t *testing.T) {
	// MySQL opens a comment with `#` too.
	preds := append([]string{"{}.tenant_id = :tid # the caller's tenant"}, commentPredicates...)
	checkPredicates(t, mysqlLeakDialectFor(), newMySQLLeakEngine(t), preds, commentStatements)
}
