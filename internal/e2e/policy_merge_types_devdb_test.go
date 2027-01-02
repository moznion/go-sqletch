//go:build devdb

package e2e_test

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/moznion/go-sqletch/internal/cli"
	"github.com/moznion/go-sqletch/internal/devdb"
	"github.com/moznion/go-sqletch/internal/dialect/mysql"
)

// MySQL opens a MERGE table over a member whose column is stored alike and
// means something else, and a condition on the MERGE table then selects
// other rows than on the member. The server judges every pair: the same
// condition runs on both tables (design 14 §11.27).
func TestMySQLPolicyMergeTableTypes(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Minute)
	defer cancel()
	conn, _ := acquireMySQLWithSchema(t, "CREATE TABLE unrelated (id BIGINT);")
	dsn, cleanup, err := devdb.AcquireMySQLDSN(ctx, devdb.Config{
		DSN: os.Getenv("SQLETCH_TEST_MYSQL_DSN"), AllowDestructive: true, ServerVersion: "8.4",
	})
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	for _, tc := range []struct {
		name, member, merge string
		rows                string // tenant 1's value, tenant 2's value
		tenant, paramType   string // the value the condition asks for
		refused             bool
	}{
		{"enum", "ENUM('a','b')", "ENUM('a','b')", "('a',1),('b',2)", "'a'", "varchar", false},
		{"enum label order", "ENUM('a','b')", "ENUM('b','a')", "('a',1),('b',2)", "'a'", "varchar", true},
		{"set", "SET('a','b')", "SET('a','b')", "('a',1),('b',2)", "'a'", "varchar", false},
		{"set label order", "SET('a','b')", "SET('b','a')", "('a',1),('b',2)", "'a'", "varchar", true},
		{"bigint", "BIGINT", "BIGINT(20)", "(1,1),(2,2)", "1", "bigint", false},
		{"signedness", "BIGINT", "BIGINT UNSIGNED", "(1,1),(-1,2)", "18446744073709551615", "bigint", true},
		{"bigint and double", "BIGINT", "DOUBLE", "(1,1),(4607182418800017408,2)", "1", "bigint", true},
		{"int and binary", "INT", "BINARY(4)", "(1,1),(2,2)", "1", "bigint", true},
		{"collation", "VARCHAR(8) COLLATE utf8mb4_bin", "VARCHAR(8) COLLATE utf8mb4_bin", "('a',1),('A',2)", "'a'", "varchar", false},
		{"other collation", "VARCHAR(8) COLLATE utf8mb4_bin", "VARCHAR(8) COLLATE utf8mb4_0900_ai_ci", "('a',1),('A',2)", "'a'", "varchar", true},
		{"enum, other collation", "ENUM('a','A') COLLATE utf8mb4_bin", "ENUM('a','A') COLLATE utf8mb4_0900_as_cs", "('a',1),('A',2)", "'a'", "varchar", true},
		{"other character set", "VARCHAR(8) CHARACTER SET latin1", "VARCHAR(8) CHARACTER SET cp1251", "('€',1),('ˆ',2)", "'€'", "varchar", true}, // 0x80 and 0x88; cp1251 has € at 0x88
	} {
		t.Run(tc.name, func(t *testing.T) {
			member := "CREATE TABLE audit_logs (tenant_id " + tc.member + " NOT NULL, account_id BIGINT NOT NULL) ENGINE=MyISAM"
			merge := "CREATE TABLE all_audit (tenant_id " + tc.merge + " NOT NULL, account_id BIGINT NOT NULL) ENGINE=MERGE UNION=(audit_logs)"
			for _, s := range []string{
				// What a generate run before left in a shared database.
				"DROP VIEW IF EXISTS audit_v", "DROP TABLE IF EXISTS all_audit, audit_logs",
				member, merge, "INSERT INTO audit_logs (tenant_id, account_id) VALUES " + tc.rows,
			} {
				if _, err := conn.Execute(s); err != nil {
					t.Fatalf("%s: %v", s, err)
				}
			}
			accounts := func(table string) string {
				t.Helper()
				res, err := conn.Execute("SELECT COALESCE(GROUP_CONCAT(account_id ORDER BY account_id), '') FROM " + table + " WHERE tenant_id = " + tc.tenant)
				if err != nil {
					t.Fatal(err)
				}
				defer res.Close()
				s, err := res.GetString(0, 0)
				if err != nil {
					t.Fatal(err)
				}
				return strings.Clone(s)
			}
			// Labels that differ under both collations select the same rows:
			// that pair is refused although it is harmless.
			harmless := tc.name == "enum, other collation"
			if of, through := accounts("audit_logs"), accounts("all_audit"); (of != through) != (tc.refused && !harmless) {
				t.Fatalf("the condition selects %q from the member and %q through the MERGE table; the case shows nothing", of, through)
			}
			cat, err := mysql.NewOracle(conn).Snapshot(ctx)
			if err != nil {
				t.Fatal(err)
			}
			for _, tbl := range cat.Tables {
				for _, c := range tbl.Cols {
					character := tbl.Name != "unrelated" && c.Name == "tenant_id" && (strings.HasPrefix(c.TypeName, "varchar") || strings.HasPrefix(c.TypeName, "enum") || strings.HasPrefix(c.TypeName, "set"))
					if (c.Collation != "") != character {
						t.Errorf("%s.%s (%s) is recorded with collation %q", tbl.Name, c.Name, c.TypeName, c.Collation)
					}
				}
			}
			for _, query := range []string{
				":many\nSELECT a.account_id FROM all_audit AS a LIMIT 9",
				":many\nSELECT v.account_id FROM audit_v AS v LIMIT 9",
				":exec\nDELETE FROM all_audit",
			} {
				dir := t.TempDir()
				writeFile(t, dir, "db/schema.sql", member+";\n"+merge+";\nCREATE VIEW audit_v AS SELECT tenant_id, account_id FROM all_audit;\n")
				writeFile(t, dir, "queries/q.sql", "-- name: Q "+query+";\n")
				writeFile(t, dir, "sqletch.yaml", policyViewConfig("mysql", "8.4", dsn, tc.paramType, "audit_logs, all_audit, audit_v"))
				var out, errW bytes.Buffer
				code := cli.Generate(ctx, filepath.Join(dir, "sqletch.yaml"), false, cli.RunOptions{AllowDestructive: true}, &out, &errW)
				text := out.String() + errW.String()
				if refused := strings.Contains(text, "SQLETCH134") && strings.Contains(text, `column 1 of "all_audit"`); refused != tc.refused || (code == cli.ExitOK) == tc.refused {
					t.Errorf("%s: exit %d, want refused: %v\n%s", query, code, tc.refused, text)
				}
			}
		})
	}
}
