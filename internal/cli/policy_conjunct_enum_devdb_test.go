//go:build devdb

package cli

import "testing"

// The server dialects of the conjunct enumeration
// (policy_conjunct_enum_test.go).

func TestPolicyWeaveNoLeak_Conjuncts_Postgres(t *testing.T) {
	eng := newPostgresLeakEngine(t)
	// The batches are large and run once: compiling them costs more than
	// running them.
	if err := eng.exec("SET jit = off", nil); err != nil {
		t.Fatal(err)
	}
	requireConjuncts(t, postgresLeakDialect, eng, 2000)
}

func TestPolicyWeaveNoLeak_Conjuncts_MySQL(t *testing.T) {
	requireConjuncts(t, mysqlLeakDialectFor(), newMySQLLeakEngine(t), 2000)
}

func TestConjunctBatches_Postgres(t *testing.T) {
	requireConjBatches(t, postgresLeakDialect, newPostgresLeakEngine(t))
}

func TestConjunctBatches_MySQL(t *testing.T) {
	requireConjBatches(t, mysqlLeakDialectFor(), newMySQLLeakEngine(t))
}
