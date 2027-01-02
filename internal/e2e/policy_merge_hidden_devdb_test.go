//go:build devdb

package e2e_test

import (
	"bytes"
	"context"
	"path/filepath"
	"strings"
	"testing"
	"time"

	sqldriver "github.com/go-sql-driver/mysql"

	"github.com/moznion/go-sqletch/internal/cli"
	"github.com/moznion/go-sqletch/internal/devdb"
	"github.com/moznion/go-sqletch/internal/dialect/mysql"
)

// MySQL hides a column from an account without a right on it. An account
// that sees only the first column of a MERGE table and of its member, and
// reads the rest through a SQL SECURITY DEFINER view, must not take the two
// column lists for equal (design 14 §11.51).
func TestMySQLMergeTableHiddenColumns(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Minute)
	defer cancel()
	// A container of its own: the test creates accounts.
	dsn, cleanup, err := devdb.AcquireMySQLDSN(ctx, devdb.Config{ServerVersion: "8.4"})
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	parsed, err := sqldriver.ParseDSN(dsn)
	if err != nil {
		t.Fatal(err)
	}
	parsed.User = "root" // the container gives root the user's password
	rootDSN := parsed.FormatDSN()
	root := connectMySQL(t, ctx, rootDSN, "", "")
	for _, s := range []string{
		"CREATE TABLE audit_logs (id BIGINT NOT NULL, account_id BIGINT NOT NULL, tenant_id BIGINT NOT NULL) ENGINE=MyISAM",
		"CREATE TABLE all_audit (id BIGINT NOT NULL, tenant_id BIGINT NOT NULL, account_id BIGINT NOT NULL) ENGINE=MERGE UNION=(audit_logs)",
		"CREATE SQL SECURITY DEFINER VIEW audit_v AS SELECT id, tenant_id, account_id FROM all_audit",
		"INSERT INTO audit_logs (id, account_id, tenant_id) VALUES (1, 2, 1), (2, 1, 2)",
		// A member with a column more: no statement opens the MERGE table,
		// so equal visible lengths with all of its columns visible show
		// that none of the member's is hidden.
		"CREATE TABLE longer (id BIGINT NOT NULL, extra BIGINT NOT NULL) ENGINE=MyISAM",
		"CREATE TABLE all_longer (id BIGINT NOT NULL) ENGINE=MERGE UNION=(longer)",
		"CREATE USER part@'%' IDENTIFIED BY 'part-pw'",
		"GRANT SELECT, SHOW VIEW ON sqletch.audit_v TO part@'%'",
		// A right on the table makes SHOW CREATE TABLE work and shows no
		// column by itself.
		"GRANT SELECT (id), INDEX ON sqletch.audit_logs TO part@'%'",
		"GRANT SELECT (id), INDEX ON sqletch.all_audit TO part@'%'",
		"CREATE USER cols@'%' IDENTIFIED BY 'cols-pw'",
		"GRANT SELECT (id) ON sqletch.all_audit TO cols@'%'",
	} {
		if _, err := root.Execute(s); err != nil {
			t.Fatalf("%s: %v", s, err)
		}
	}
	if _, err := root.Execute("SELECT id FROM all_longer"); err == nil || !strings.Contains(err.Error(), "1168") {
		t.Errorf("a member with more columns: %v, want ERROR 1168", err)
	}
	part := connectMySQL(t, ctx, rootDSN, "part", "part-pw")
	res, err := part.Execute("SELECT id FROM audit_v WHERE tenant_id = 1")
	if err != nil {
		t.Fatal(err)
	}
	id, err := res.GetInt(0, 0)
	res.Close()
	if err != nil || id != 2 {
		t.Fatalf("the view returns row %d for tenant 1, %v; want the other tenant's row 2", id, err)
	}

	cat, err := mysql.NewOracle(part).Snapshot(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for name, hidden := range map[string]bool{"audit_logs": false, "all_audit": true} {
		if tbl := cat.Lookup(name); tbl == nil || len(tbl.Cols) != 1 || tbl.ColumnsHidden != hidden {
			t.Errorf("%s: %+v, want one column and hidden columns recorded: %v", name, tbl, hidden)
		}
	}
	rootCat, err := mysql.NewOracle(root).Snapshot(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if tbl := rootCat.Lookup("all_audit"); tbl == nil || len(tbl.Cols) != 3 || tbl.ColumnsHidden {
		t.Errorf("as root: %+v, want three columns and none hidden", tbl)
	}
	// With rights on columns alone the server prints no definition, and the
	// snapshot fails.
	if _, err := mysql.NewOracle(connectMySQL(t, ctx, rootDSN, "cols", "cols-pw")).Snapshot(ctx); err == nil || !strings.Contains(err.Error(), "all_audit") {
		t.Errorf("snapshot with column rights alone: %v, want an error about all_audit", err)
	}

	// The CLI on a database it did not create (the schema file is blank).
	dir := t.TempDir()
	parsed.User, parsed.Passwd = "part", "part-pw"
	writeFile(t, dir, "db/schema.sql", "\n")
	writeFile(t, dir, "sqletch.yaml", policyViewConfig("mysql", "8.4", parsed.FormatDSN(), "bigint", "audit_logs, all_audit, audit_v"))
	writeFile(t, dir, "queries/q.sql", "-- name: Logs :many\nSELECT v.id FROM audit_v AS v ORDER BY v.id LIMIT 10;\n")
	var out, errW bytes.Buffer
	code := cli.Generate(ctx, filepath.Join(dir, "sqletch.yaml"), false, cli.RunOptions{AllowDestructive: true}, &out, &errW)
	if text := out.String() + errW.String(); code == cli.ExitOK || !strings.Contains(text, "SQLETCH134") || !strings.Contains(text, "may not see every column") {
		t.Errorf("generate as part: exit %d, want SQLETCH134\n%s", code, text)
	}
}
