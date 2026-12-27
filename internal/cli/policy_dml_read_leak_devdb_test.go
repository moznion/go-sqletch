//go:build devdb

package cli

import "testing"

func TestPolicyWeaveNoLeak_DMLReads_Servers(t *testing.T) {
	checkDMLReads(t, postgresLeakDialect, newPostgresLeakEngine(t))
	checkDMLReads(t, mysqlLeakDialectFor(), newMySQLLeakEngine(t))
}
