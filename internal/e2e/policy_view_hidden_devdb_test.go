//go:build devdb

package e2e_test

import (
	"bytes"
	"context"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/go-mysql-org/go-mysql/client"
	sqldriver "github.com/go-sql-driver/mysql"

	"github.com/moznion/go-sqletch/internal/cache"
	"github.com/moznion/go-sqletch/internal/cli"
	"github.com/moznion/go-sqletch/internal/devdb"
	"github.com/moznion/go-sqletch/internal/dialect/mysql"
)

// MySQL hides VIEW_TABLE_USAGE rows from an account that lacks SHOW VIEW
// on the view or every privilege on the table. The snapshot must not take
// a hidden row for a view that reads nothing (design 14 §16.2): it reads
// the view's body too, and calls a view unknown when that is hidden.
func TestMySQLHiddenViewReads(t *testing.T) {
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
	exec := func(sql string) {
		t.Helper()
		if _, err := root.Execute(sql); err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
	}
	for _, s := range []string{
		"CREATE TABLE audit_logs (id BIGINT PRIMARY KEY, tenant_id BIGINT NOT NULL, action VARCHAR(64) NOT NULL, tags JSON)",
		"CREATE TABLE actors (id BIGINT PRIMARY KEY, name VARCHAR(64) NOT NULL)",
		"CREATE VIEW v_logs AS SELECT id, action FROM audit_logs",
		"CREATE VIEW v_over AS SELECT id, action FROM v_logs",
		"CREATE VIEW v_join AS SELECT a.id, l.action FROM actors AS a, (audit_logs AS l LEFT JOIN actors AS b ON b.id = l.id)",
		"CREATE VIEW v_cte AS WITH c AS (SELECT id, action FROM audit_logs) SELECT c.id, c.action FROM c WHERE c.id IN (SELECT id FROM actors)",
		"CREATE VIEW v_json AS SELECT l.id, j.v AS action FROM audit_logs AS l JOIN JSON_TABLE(l.tags, '$[*]' COLUMNS (v VARCHAR(64) PATH '$')) AS j",
		"CREATE VIEW v_union AS SELECT q.id, q.action FROM ((SELECT j.v AS id, 'x' AS action FROM JSON_TABLE('[1]', '$[*]' COLUMNS (v BIGINT PATH '$')) AS j LIMIT 1) UNION ALL SELECT id, action FROM audit_logs) AS q",
		"CREATE VIEW v_actors AS SELECT id, name AS action FROM actors",
		"CREATE VIEW v_const AS SELECT 1 AS id, 'x' AS action",
		"CREATE USER reader@'%' IDENTIFIED BY 'reader-pw'",
		"GRANT SELECT ON sqletch.* TO reader@'%'", // no SHOW VIEW
		"CREATE USER partial@'%' IDENTIFIED BY 'partial-pw'",
		"GRANT SELECT, SHOW VIEW ON sqletch.v_join TO partial@'%'",
		"GRANT SELECT, SHOW VIEW ON sqletch.v_json TO partial@'%'",
		"GRANT SELECT, SHOW VIEW ON sqletch.v_union TO partial@'%'",
		"GRANT SELECT, SHOW VIEW ON sqletch.v_const TO partial@'%'",
		"GRANT SELECT ON sqletch.actors TO partial@'%'", // audit_logs stays hidden
	} {
		exec(s)
	}
	snapshot := func(user, pw string) map[string]string {
		t.Helper()
		conn := connectMySQL(t, ctx, rootDSN, user, pw)
		cat, err := mysql.NewOracle(conn).Snapshot(ctx)
		if err != nil {
			t.Fatalf("snapshot as %q: %v", user, err)
		}
		return viewReadsText(cat)
	}
	for _, tc := range []struct {
		user, pw string
		want     map[string]string
	}{
		{"", "", map[string]string{
			"v_logs": "audit_logs", "v_over": "audit_logs v_logs", "v_join": "actors audit_logs", "v_cte": "actors audit_logs",
			"v_json": "audit_logs", "v_union": "audit_logs", "v_actors": "actors", "v_const": "",
		}},
		{"reader", "reader-pw", map[string]string{
			"v_logs": "unknown", "v_over": "unknown", "v_join": "unknown", "v_cte": "unknown",
			"v_json": "unknown", "v_union": "unknown", "v_actors": "unknown", "v_const": "unknown",
		}},
		{"partial", "partial-pw", map[string]string{
			"v_join": "actors audit_logs unknown", "v_json": "audit_logs unknown", "v_union": "audit_logs unknown", "v_const": "",
		}},
	} {
		if got := snapshot(tc.user, tc.pw); fmt.Sprint(got) != fmt.Sprint(tc.want) {
			t.Errorf("as %q:\n got %v\nwant %v", tc.user, got, tc.want)
		}
	}

	// The CLI with the account that cannot see the bodies, on a database
	// it did not create (the schema file is blank): a query on a view is
	// refused, whatever the view reads.
	dir := t.TempDir()
	parsed.User, parsed.Passwd = "reader", "reader-pw"
	writeFile(t, dir, "db/schema.sql", "\n")
	writeFile(t, dir, "sqletch.yaml", policyViewConfig("mysql", "8.4", parsed.FormatDSN(), "bigint", "audit_logs"))
	writeFile(t, dir, "queries/q.sql", "-- name: Logs :many\nSELECT v.id, v.action FROM v_logs AS v ORDER BY v.id LIMIT 10;\n")
	var out, errW bytes.Buffer
	code := cli.Generate(ctx, filepath.Join(dir, "sqletch.yaml"), false, cli.RunOptions{AllowDestructive: true}, &out, &errW)
	if text := out.String() + errW.String(); code == cli.ExitOK || !strings.Contains(text, "SQLETCH134") || !strings.Contains(text, `"v_logs"`) {
		t.Errorf("generate as reader: exit %d, want SQLETCH134 for v_logs\n%s", code, text)
	}
}

// viewReadsText lists what each view reads, by name.
func viewReadsText(cat *cache.Catalog) map[string]string {
	out := map[string]string{}
	for _, tbl := range cat.Tables {
		if !tbl.IsView {
			continue
		}
		var words []string
		for _, r := range tbl.Reads {
			words = append(words, r.Name)
		}
		if tbl.ReadsUnknown {
			words = append(words, "unknown")
		}
		out[tbl.Name] = strings.Join(words, " ")
	}
	return out
}

func connectMySQL(t *testing.T, ctx context.Context, dsn, user, pw string) *client.Conn {
	t.Helper()
	p, err := sqldriver.ParseDSN(dsn)
	if err != nil {
		t.Fatal(err)
	}
	if user != "" {
		p.User, p.Passwd = user, pw
	}
	conn, err := client.ConnectWithContext(ctx, p.Addr, p.User, p.Passwd, p.DBName, 0)
	if err != nil {
		t.Fatalf("connect as %q: %v", p.User, err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	return conn
}
