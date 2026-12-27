//go:build devdb

package cli

import (
	"testing"

	"github.com/moznion/go-sqletch/runtime"
)

// The server dialects of the deterministic leak enumerations
// (policy_leak_scope_test.go). The name enumeration is thinned: its
// PostgreSQL run takes about 25 minutes in full (SQLETCH_LEAK_FULL=1).

func TestPolicyWeaveNoLeak_NameCollisions_Postgres(t *testing.T) {
	checkNameCollisions(t, postgresLeakDialect, newPostgresLeakEngine(t), 97, 300)
}

func TestPolicyWeaveNoLeak_NameCollisions_MySQL(t *testing.T) {
	checkNameCollisions(t, mysqlLeakDialectFor(), newMySQLLeakEngine(t), 97, 50)
}

func TestPolicyWeaveNoLeak_Statements_Postgres(t *testing.T) {
	d := postgresLeakDialect
	if n := checkStatements(t, d, newPostgresLeakEngine(t), hiddenReadsCommon, hiddenReadsPostgres, ineffectiveConjuncts, constructCases); n < 120 {
		t.Errorf("only %d statements were woven: the lists no longer exercise the weaver", n)
	}
}

func TestPolicyWeaveNoLeak_Statements_MySQL(t *testing.T) {
	d := mysqlLeakDialectFor()
	if n := checkStatements(t, d, newMySQLLeakEngine(t), hiddenReadsCommon, hiddenReadsMySQL, ineffectiveConjuncts, constructCases); n < 80 {
		t.Errorf("only %d statements were woven: the lists no longer exercise the weaver", n)
	}
}

func TestPolicyWeaveNoLeak_FilterTrees_Postgres(t *testing.T) {
	eng := newPostgresLeakEngine(t)
	requireFilterTreeRows(t, checkFilterTrees(t, postgresLeakDialect, eng, runtime.StyleDollar))
	checkFilterTreeBindOrder(t, postgresLeakDialect, eng, runtime.StyleDollar)
}

func TestPolicyWeaveNoLeak_FilterTrees_MySQL(t *testing.T) {
	d, eng := mysqlLeakDialectFor(), newMySQLLeakEngine(t)
	requireFilterTreeRows(t, checkFilterTrees(t, d, eng, runtime.StyleQuestion))
	checkFilterTreeBindOrder(t, d, eng, runtime.StyleQuestion)
}
