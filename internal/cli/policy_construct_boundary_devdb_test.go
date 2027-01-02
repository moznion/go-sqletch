//go:build devdb

package cli

import "testing"

func TestPolicyWeaveNoLeak_ConstructBoundaries_Postgres(t *testing.T) {
	checkConstructBoundaries(t, postgresLeakDialect, newPostgresLeakEngine(t))
}

func TestPolicyWeaveNoLeak_ConstructBoundaries_MySQL(t *testing.T) {
	checkConstructBoundaries(t, mysqlLeakDialectFor(), newMySQLLeakEngine(t))
}
