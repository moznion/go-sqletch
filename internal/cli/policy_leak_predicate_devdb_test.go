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

func TestPolicyWeaveNoLeak_PredicateLiteral_Postgres(t *testing.T) {
	preds := append([]string{"({}.tenant_id = :tid) = (length($x${}$x$) = 2)", quotedPlaceholder}, literalPredicates...)
	checkPredicates(t, postgresLeakDialect, newPostgresLeakEngine(t), preds, commentStatements)
}

func TestPolicyWeaveNoLeak_PredicateLiteral_MySQL(t *testing.T) {
	// A double-quoted text is a string on MySQL, a backquoted one a name.
	preds := append([]string{`({}.tenant_id = :tid) = (length("{}") = 2)`, "`{}`.tenant_id = :tid"}, literalPredicates...)
	checkPredicates(t, mysqlLeakDialectFor(), newMySQLLeakEngine(t), preds, commentStatements)
}
