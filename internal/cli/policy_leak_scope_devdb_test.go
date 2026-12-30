//go:build devdb

package cli

import (
	"testing"

	"github.com/moznion/go-sqletch/runtime"
)

// The server dialects of the deterministic leak enumerations
// (policy_leak_scope_test.go). The name enumeration is thinned: its
// PostgreSQL run takes about 25 minutes in full (SQLETCH_LEAK_FULL=1).

// requireRLSComparisons runs f and requires the row-level-security
// oracle (rlsDiff) to have compared at least min statements in it, a
// third of them on a non-empty result.
func requireRLSComparisons(t *testing.T, min int64, f func()) {
	t.Helper()
	c0, r0, s0 := rlsCompared.Load(), rlsWithRows.Load(), rlsSkipped.Load()
	f()
	c, r, s := rlsCompared.Load()-c0, rlsWithRows.Load()-r0, rlsSkipped.Load()-s0
	t.Logf("row-level-security oracle: %d compared (%d with rows), %d not runnable under the role", c, r, s)
	if c < min || r*3 < c {
		t.Errorf("the row-level-security oracle compared too little: %d statements (%d with rows), want at least %d", c, r, min)
	}
}

func TestPolicyWeaveNoLeak_NameCollisions_Postgres(t *testing.T) {
	requireRLSComparisons(t, 300, func() {
		checkNameCollisions(t, postgresLeakDialect, newPostgresLeakEngine(t), 97, 300)
	})
}

func TestPolicyWeaveNoLeak_NameCollisions_MySQL(t *testing.T) {
	checkNameCollisions(t, mysqlLeakDialectFor(), newMySQLLeakEngine(t), 97, 50)
}

func TestPolicyWeaveNoLeak_Statements_Postgres(t *testing.T) {
	d := postgresLeakDialect
	requireRLSComparisons(t, 150, func() {
		if n := checkStatements(t, d, newPostgresLeakEngine(t), hiddenReadsCommon, hiddenReadsPostgres, ineffectiveConjuncts, constructCases); n < 120 {
			t.Errorf("only %d statements were woven: the lists no longer exercise the weaver", n)
		}
	})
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

// The tree-bind property on the server dialects: numbered placeholders
// on PostgreSQL, one `?` per occurrence on MySQL.
func TestPolicyWeaveNoLeak_TreeBinds_Postgres(t *testing.T) {
	eng := newPostgresLeakEngine(t)
	checkFixtureMirror(t, postgresLeakDialect, eng)
	h := newTreeBinds(t, postgresLeakDialect, eng, runtime.StyleDollar)
	checkFixedTreeCases(t, h)
	checkTreeBindCorpus(t, h, 1000)
}

func TestPolicyWeaveNoLeak_TreeBinds_MySQL(t *testing.T) {
	d, eng := mysqlLeakDialectFor(), newMySQLLeakEngine(t)
	checkFixtureMirror(t, d, eng)
	h := newTreeBinds(t, d, eng, runtime.StyleQuestion)
	checkFixedTreeCases(t, h)
	checkTreeBindCorpus(t, h, 1000)
}

// The policy-set property on the server dialects.
func TestPolicyWeaveNoLeak_PolicySet_Postgres(t *testing.T) {
	eng := newPostgresLeakEngine(t)
	checkFixedMultiCases(t, postgresLeakDialect, eng)
	checkMultiCorpus(t, postgresLeakDialect, eng, 600)
}

func TestPolicyWeaveNoLeak_PolicySet_MySQL(t *testing.T) {
	d, eng := mysqlLeakDialectFor(), newMySQLLeakEngine(t)
	checkFixedMultiCases(t, d, eng)
	checkMultiCorpus(t, d, eng, 600)
}

// Keyword-named operands in statements MySQL accepts (see
// policy_keyword_operand_test.go).
func TestPolicyWeaveNoLeak_KeywordOperands_MySQL(t *testing.T) {
	checkKeywordOperands(t, mysqlLeakDialectFor(), newMySQLLeakEngine(t), kwBetween, kwInterval)
}
