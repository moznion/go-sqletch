//go:build devdb

package e2e_test

import (
	"bytes"
	"context"
	"path/filepath"
	"strings"
	"testing"
	"time"

	gomysql "github.com/go-mysql-org/go-mysql/client"
	sqldriver "github.com/go-sql-driver/mysql"
	"github.com/jackc/pgx/v5"

	"github.com/moznion/go-sqletch/internal/cli"
	"github.com/moznion/go-sqletch/internal/devdb"
)

// A relation the snapshot does not hold can be a view over a designated
// table (design 14 §20). outsideCase is one such query; refused says
// the policy must refuse it.
type outsideCase struct {
	name, body string // body: the query text after the name line
	refused    bool
}

// runOutsideSnapshot generates every case alone: a refused one must be
// SQLETCH134, pass with the opt-out, and the others must pass.
func runOutsideSnapshot(t *testing.T, ctx context.Context, dialectName, version, dsn, schema string, cases []outsideCase) {
	t.Helper()
	dir := t.TempDir()
	if dialectName == "sqlite" {
		dsn = filepath.Join(dir, "dev.sqlite3")
	}
	writeFile(t, dir, "db/schema.sql", schema)
	writeFile(t, dir, "sqletch.yaml", policyViewConfig(dialectName, version, dsn, "bigint", "audit_logs"))
	generate := func(src string) (int, string) {
		t.Helper()
		writeFile(t, dir, "queries/q.sql", src)
		var out, errW bytes.Buffer
		code := cli.Generate(ctx, filepath.Join(dir, "sqletch.yaml"), false, cli.RunOptions{AllowDestructive: true}, &out, &errW)
		return code, out.String() + errW.String()
	}
	for _, c := range cases {
		code, text := generate("-- name: Q :many\n" + c.body + "\n")
		if !c.refused {
			if code != cli.ExitOK {
				t.Errorf("%s: exit %d\n%s", c.name, code, text)
			}
			continue
		}
		if code == cli.ExitOK || strings.Count(text, "SQLETCH134") != 1 {
			t.Errorf("%s: want one SQLETCH134, got exit %d\n%s", c.name, code, text)
		}
		if code, text := generate("-- name: Q :many\n-- @policy-optout: tenant_scope (operations report)\n" + c.body + "\n"); code != cli.ExitOK {
			t.Errorf("%s with the opt-out: exit %d\n%s", c.name, code, text)
		}
	}
}

// rootMySQL connects as root to a container of its own: the tests here
// create databases and write into the system ones.
func rootMySQL(t *testing.T, ctx context.Context) *gomysql.Conn {
	conn, _, _, _ := rootMySQLDSN(t, ctx)
	return conn
}

func rootMySQLDSN(t *testing.T, ctx context.Context) (conn *gomysql.Conn, dsn, user, db string) {
	t.Helper()
	dsn, cleanup, err := devdb.AcquireMySQLDSN(ctx, devdb.Config{AllowDestructive: true, ServerVersion: "8.4"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(cleanup)
	cfg, err := sqldriver.ParseDSN(dsn)
	if err != nil {
		t.Fatal("unexpected container DSN form")
	}
	conn, err = gomysql.Connect(cfg.Addr, "root", cfg.Passwd, cfg.DBName)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	return conn, dsn, cfg.User, cfg.DBName
}

const outsideData = `INSERT INTO audit_logs (id, tenant_id, action) VALUES (1, 1, 'own'), (2, 2, 'other tenant')`

// The engine says what the refused query would return: the rows of
// every tenant, through a view of another database.
func TestMySQLPolicyOutsideSnapshotCLI(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Minute)
	defer cancel()
	conn, dsn, user, db := rootMySQLDSN(t, ctx)
	schema := policyViewSchema("BIGINT", "VARCHAR(64)") + "CREATE TABLE copies (id BIGINT PRIMARY KEY);\n"
	for _, s := range []string{
		"CREATE TABLE audit_logs (id BIGINT PRIMARY KEY, tenant_id BIGINT NOT NULL, action VARCHAR(64) NOT NULL)", outsideData,
		"CREATE DATABASE reporting",
		"CREATE TABLE reporting.copies (id BIGINT PRIMARY KEY)",
		"CREATE VIEW reporting.all_audit AS SELECT id, action AS name FROM " + db + ".audit_logs",
		"CREATE VIEW reporting.actors AS SELECT id, action AS name FROM " + db + ".audit_logs",
		"GRANT ALL ON *.* TO '" + user + "'@'%'",
	} {
		if _, err := conn.Execute(s); err != nil {
			t.Fatalf("%s: %v", s, err)
		}
	}
	for _, v := range []string{"all_audit", "actors"} {
		res, err := conn.Execute("SELECT v.id FROM reporting." + v + " AS v")
		if err != nil || res.RowNumber() != 2 {
			t.Fatalf("reporting.%s: %v, want the rows of both tenants", v, err)
		}
		res.Close()
	}
	runOutsideSnapshot(t, ctx, "mysql", "8.4", dsn, schema, []outsideCase{
		{"view of another database", "SELECT v.id, v.name FROM reporting.all_audit AS v ORDER BY v.id LIMIT 10;", true},
		{"same name as a local table", "SELECT v.id, v.name FROM reporting.actors AS v ORDER BY v.id LIMIT 10;", true},
		{"in a subquery", "SELECT a.id FROM actors AS a WHERE a.id IN (SELECT v.id FROM reporting.all_audit AS v) ORDER BY a.id LIMIT 10;", true},
		{"own database by name", "SELECT a.id FROM " + db + ".actors AS a ORDER BY a.id LIMIT 10;", false},
		{"INSERT beside a same-named read", "INSERT INTO reporting.copies (id) SELECT a.id FROM " + db + ".copies AS a;", false},
		{"system relation", "SELECT t.TABLE_NAME FROM information_schema.TABLES AS t LIMIT 10;", false},
		{"CTE", "WITH c AS (SELECT id FROM actors) SELECT c.id FROM c ORDER BY c.id LIMIT 10;", false},
	})
}

// On SQLite a relation outside main is one of the temp schema; the unit
// tests (internal/policy) hold the refused names.
func TestSQLitePolicyOutsideSnapshotCLI(t *testing.T) {
	runOutsideSnapshot(t, context.Background(), "sqlite", "3", "", policyViewSchema("INTEGER", "TEXT"), []outsideCase{
		{"main by name", "SELECT a.id FROM main.actors AS a ORDER BY a.id LIMIT 10;", false},
		{"system relation", "SELECT m.name FROM sqlite_master AS m LIMIT 10;", false},
		{"table function", "-- @column cid: integer\nSELECT p.cid FROM pragma_table_info('actors') AS p LIMIT 10;", false},
		{"table function in main", "-- @column v: text\nSELECT j.value AS v FROM main.json_each('[1]') AS j LIMIT 10;", false},
		{"pragma without arguments", "-- @column v: integer\nSELECT p.schema_version AS v FROM pragma_schema_version AS p LIMIT 10;", false},
		{"CTE", "WITH c AS (SELECT id FROM actors) SELECT c.id FROM c ORDER BY c.id LIMIT 10;", false},
	})
}

// A foreign table can show a designated table of any server.
func TestPostgresPolicyOutsideSnapshotCLI(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	dsn, cleanup, err := devdb.AcquireDSN(ctx, devdb.Config{AllowDestructive: true, ServerVersion: "16"})
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	schema := policyViewSchema("BIGINT", "TEXT") + `CREATE EXTENSION IF NOT EXISTS postgres_fdw;
CREATE SERVER elsewhere FOREIGN DATA WRAPPER postgres_fdw;
CREATE FOREIGN TABLE remote_audit (id BIGINT NOT NULL, name TEXT) SERVER elsewhere;
CREATE VIEW remote_view AS SELECT id, name FROM remote_audit;
CREATE VIEW information_schema.custom_view AS SELECT id, action AS name FROM audit_logs;
CREATE VIEW report AS SELECT id, name FROM information_schema.custom_view;
CREATE VIEW class_view AS SELECT relname FROM pg_class;
CREATE VIEW schema_view AS SELECT table_name FROM information_schema.tables;
`
	runOutsideSnapshot(t, ctx, "postgres", "16", dsn, schema, []outsideCase{
		{"foreign table", "SELECT r.id, r.name FROM remote_audit AS r ORDER BY r.id LIMIT 10;", true},
		{"view over a foreign table", "SELECT r.id, r.name FROM remote_view AS r ORDER BY r.id LIMIT 10;", true},
		{"view over a user's view in information_schema", "SELECT r.id, r.name FROM report AS r ORDER BY r.id LIMIT 10;", true},
		{"nested INSERT that reads its target", "WITH d AS (INSERT INTO remote_audit (id, name) SELECT r.id, r.name FROM remote_audit AS r RETURNING id) SELECT d.id FROM d LIMIT 10;", true},
		{"nested INSERT beside a read of its target", "WITH d AS (INSERT INTO remote_audit (id) VALUES (1)) SELECT r.id FROM remote_audit AS r LIMIT 10;", true},
		{"nested INSERT", "WITH d AS (INSERT INTO remote_audit (id) VALUES (1) RETURNING id) SELECT d.id FROM d LIMIT 10;", false},
		{"INSERT from a CTE of the target's name", "WITH remote_audit AS (SELECT a.id FROM actors AS a) INSERT INTO remote_audit (id) SELECT r.id FROM remote_audit AS r;", false},
		{"system relation", "SELECT c.relname FROM pg_class AS c ORDER BY c.relname LIMIT 10;", false},
		{"system relation, qualified", "SELECT c.relname FROM pg_catalog.pg_class AS c ORDER BY c.relname LIMIT 10;", false},
		{"system view", "SELECT t.table_name FROM information_schema.tables AS t LIMIT 10;", false},
		{"view over a system relation", "SELECT c.relname FROM class_view AS c LIMIT 10;", false},
		{"view over a system view", "SELECT c.table_name FROM schema_view AS c LIMIT 10;", false},
		{"CTE", "WITH c AS (SELECT id FROM actors) SELECT c.id FROM c ORDER BY c.id LIMIT 10;", false},
	})
}

// A read of a partitioned table returns the rows of its foreign
// partitions, here the designated table's own through a loopback server.
// That alone refuses nothing (design 14 §20.4); designating the parent
// scopes the read, and designating the partition refuses it.
func TestPostgresPolicyForeignPartitionCLI(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	dsn, cleanup, err := devdb.AcquireDSN(ctx, devdb.Config{AllowDestructive: true, ServerVersion: "16"})
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	conn, err := pgx.Connect(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close(ctx) }()
	// The credentials stay out of the schema file: the server keeps them
	// across the reset of the public schema.
	quote := func(s string) string { return "'" + strings.ReplaceAll(s, "'", "''") + "'" }
	c := conn.Config()
	if _, err := conn.Exec(ctx, `CREATE SCHEMA fdw; CREATE EXTENSION postgres_fdw SCHEMA fdw;
CREATE SERVER loopback FOREIGN DATA WRAPPER postgres_fdw OPTIONS (host 'localhost', port '5432', dbname `+quote(c.Database)+`);
CREATE USER MAPPING FOR CURRENT_USER SERVER loopback OPTIONS (user `+quote(c.User)+`, password `+quote(c.Password)+`)`); err != nil {
		t.Fatal(err)
	}

	dir := t.TempDir()
	writeFile(t, dir, "db/schema.sql", policyViewSchema("BIGINT", "TEXT")+`CREATE TABLE archive (id BIGINT NOT NULL, tenant_id BIGINT NOT NULL, action TEXT NOT NULL) PARTITION BY RANGE (id);
CREATE FOREIGN TABLE archive_far PARTITION OF archive FOR VALUES FROM (0) TO (100) SERVER loopback OPTIONS (table_name 'audit_logs');
`)
	writeFile(t, dir, "queries/q.sql", "-- name: Q :many\nSELECT a.id FROM archive AS a ORDER BY a.id LIMIT 10;\n")
	for _, tc := range []struct{ tables, want string }{
		{"audit_logs", ""},
		{"audit_logs, archive", ""},
		{"audit_logs, archive_far", "SQLETCH134"},
	} {
		writeFile(t, dir, "sqletch.yaml", policyViewConfig("postgres", "16", dsn, "bigint", tc.tables))
		var out, errW bytes.Buffer
		code := cli.Generate(ctx, filepath.Join(dir, "sqletch.yaml"), false, cli.RunOptions{AllowDestructive: true}, &out, &errW)
		text := out.String() + errW.String()
		if (code == cli.ExitOK) != (tc.want == "") || !strings.Contains(text, tc.want) {
			t.Errorf("tables [%s]: exit %d, want %q\n%s", tc.tables, code, tc.want, text)
			continue
		}
		if code == cli.ExitOK {
			woven := strings.Contains(readFile(t, dir, "gen/q.sql.gen.go"), "(a.tenant_id = :tenant_id)")
			if want := strings.Contains(tc.tables, "archive"); woven != want {
				t.Errorf("tables [%s]: woven = %v, want %v", tc.tables, woven, want)
			}
		}
	}

	if _, err := conn.Exec(ctx, outsideData); err != nil {
		t.Fatal(err)
	}
	var all, own int
	if err := conn.QueryRow(ctx, "SELECT count(*), count(*) FILTER (WHERE a.tenant_id = 1) FROM archive AS a").Scan(&all, &own); err != nil {
		t.Fatal(err)
	}
	if all != 2 || own != 1 {
		t.Errorf("archive returns %d rows, %d of tenant 1; want 2 and 1", all, own)
	}
}
