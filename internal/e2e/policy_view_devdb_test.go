//go:build devdb

package e2e_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/moznion/go-sqletch/internal/cache"
	"github.com/moznion/go-sqletch/internal/cli"
	"github.com/moznion/go-sqletch/internal/devdb"
	"github.com/moznion/go-sqletch/internal/dialect/mysql"
)

// A policy names tables, and a query can read one of them through a
// view (design 14 §16). These run the real CLI on each dialect: the
// snapshot records what every view reads, a query reading a view over a
// designated table is SQLETCH134 until the view is designated or the
// query opts out, and a committed catalog without the record refuses
// until generate replaces it by a new snapshot.

func policyViewSchema(intType, textType string) string {
	return `CREATE TABLE audit_logs (id ` + intType + ` PRIMARY KEY, tenant_id ` + intType + ` NOT NULL, action ` + textType + ` NOT NULL);
CREATE TABLE actors (id ` + intType + ` PRIMARY KEY, name ` + textType + ` NOT NULL);
CREATE VIEW recent_audit AS SELECT id, tenant_id, action FROM audit_logs;
CREATE VIEW audit_actions AS SELECT r.id, r.action FROM recent_audit AS r;
CREATE VIEW busy_actors AS SELECT a.id, a.name FROM actors AS a WHERE a.id IN (SELECT l.id FROM audit_logs AS l);
CREATE VIEW actor_names AS SELECT id, name FROM actors;
`
}

const policyViewAccepted = `-- name: ActorNames :many
SELECT v.id, v.name FROM actor_names AS v ORDER BY v.id LIMIT 10;

-- name: AllTenantsRecent :many
-- @policy-optout: tenant_scope (operations report across tenants)
SELECT v.id, v.action FROM recent_audit AS v ORDER BY v.id LIMIT 10;
`

const policyViewRefused = `-- name: Recent :many
SELECT v.id, v.action FROM recent_audit AS v ORDER BY v.id LIMIT 10;

-- name: Actions :many
SELECT v.id, v.action FROM audit_actions AS v ORDER BY v.id LIMIT 10;

-- name: Busy :many
SELECT v.id FROM busy_actors AS v ORDER BY v.id LIMIT 10;
`

func policyViewConfig(dialectName, serverVersion, dsn, paramType, tables string) string {
	return strings.Replace(policyConfigYAML(dialectName, serverVersion, dsn, paramType),
		"tables: [audit_logs]", "tables: ["+tables+"]", 1)
}

// extraViews are further views over audit_logs (columns id, action) that
// the schema defines; each gets a query of its own in step 2.
func runPolicyViewCLI(t *testing.T, ctx context.Context, dialectName, serverVersion, dsn, paramType, schema string, extraViews ...string) {
	t.Helper()
	dir := t.TempDir()
	if dialectName == "sqlite" {
		dsn = filepath.Join(dir, "dev.sqlite3")
	}
	configPath := filepath.Join(dir, "sqletch.yaml")
	opts := cli.RunOptions{AllowDestructive: true}
	run := func(f func(*bytes.Buffer, *bytes.Buffer) int) (int, string) {
		var out, errW bytes.Buffer
		code := f(&out, &errW)
		return code, out.String() + errW.String()
	}
	generate := func() (int, string) {
		return run(func(o, e *bytes.Buffer) int { return cli.Generate(ctx, configPath, false, opts, o, e) })
	}

	writeFile(t, dir, "db/schema.sql", schema)
	writeFile(t, dir, "queries/accepted.sql", policyViewAccepted)
	writeFile(t, dir, "sqletch.yaml", policyViewConfig(dialectName, serverVersion, dsn, paramType, "audit_logs"))

	// 1. A view over an undesignated table and an opted-out read pass,
	// and the committed catalog says what each view reads.
	if code, text := generate(); code != cli.ExitOK {
		t.Fatalf("generate (accepted queries): exit %d\n%s", code, text)
	}
	catPath := filepath.Join(dir, ".sqletch", "cache", cache.CatalogFile)
	raw, err := os.ReadFile(catPath)
	if err != nil {
		t.Fatal(err)
	}
	var cat cache.Catalog
	if err := json.Unmarshal(raw, &cat); err != nil {
		t.Fatal(err)
	}
	if !cat.ViewReads {
		t.Errorf("catalog.json lacks view_reads:\n%s", raw)
	}
	for view, want := range map[string]string{
		"recent_audit":  "audit_logs",
		"audit_actions": "audit_logs recent_audit",
		"busy_actors":   "actors audit_logs",
		"actor_names":   "actors",
	} {
		tbl := cat.Lookup(view)
		if tbl == nil || !tbl.IsView || tbl.ReadsUnknown {
			t.Fatalf("%s in the catalog: %+v", view, tbl)
		}
		var got []string
		for _, r := range tbl.Reads {
			got = append(got, r.Name)
		}
		if strings.Join(got, " ") != want {
			t.Errorf("%s reads %q, want %q", view, got, want)
		}
	}

	// The opt-out is in the explain report, like one on a table: the
	// weaver, which has no catalog, did not record it.
	if code, text := run(func(o, e *bytes.Buffer) int {
		return cli.Explain(ctx, configPath, []string{"AllTenantsRecent"}, cli.ExplainOptions{}, o, e)
	}); code != cli.ExitOK || !strings.Contains(text, "tenant_scope: opted out (operations report across tenants)") {
		t.Errorf("explain does not report the view opt-out: exit %d\n%s", code, text)
	}

	// 2. Reading the designated table through a view is refused:
	// directly, through a view over the view, and through a subquery in
	// the view's body.
	refused, refusedViews := policyViewRefused, []string{"recent_audit", "audit_actions", "busy_actors"}
	for i, v := range extraViews {
		refused += fmt.Sprintf("\n-- name: Extra%d :many\nSELECT v.id, v.action FROM %s AS v ORDER BY v.id LIMIT 10;\n", i, v)
		refusedViews = append(refusedViews, v)
	}
	writeFile(t, dir, "queries/refused.sql", refused)
	code, text := generate()
	if code == cli.ExitOK {
		t.Fatalf("generate accepted reads through views:\n%s", text)
	}
	if n := strings.Count(text, "SQLETCH134"); n != len(refusedViews) {
		t.Errorf("want SQLETCH134 for each of the %d queries, got %d:\n%s", len(refusedViews), n, text)
	}
	for _, view := range refusedViews {
		if !strings.Contains(text, `reads view "`+view+`"`) && !strings.Contains(text, `reads table "`+view+`"`) {
			t.Errorf("no diagnostic names view %s:\n%s", view, text)
		}
	}

	// 3. Designating the view scopes it like a table.
	writeFile(t, dir, "queries/refused.sql", strings.SplitN(policyViewRefused, "\n\n", 2)[0]+"\n")
	writeFile(t, dir, "sqletch.yaml", policyViewConfig(dialectName, serverVersion, dsn, paramType, "audit_logs, recent_audit"))
	if code, text := generate(); code != cli.ExitOK {
		t.Fatalf("generate (designated view): exit %d\n%s", code, text)
	}
	if gen := readFile(t, dir, "gen/recent.sql.gen.go"); !strings.Contains(gen, "(v.tenant_id = :tenant_id)") {
		t.Errorf("designated view not woven:\n%s", gen)
	}

	// 4. A committed catalog from before a record says nothing about
	// its views or about the relations it left out. check, which
	// stays offline on a warm cache, refuses and tells the author to run
	// generate; generate must then not stay offline too: it takes the
	// snapshot again, and the record is back.
	//
	// A PostgreSQL catalog without the relations record is reported
	// once, as SQLETCH207: the nullability analysis reads that record
	// too, so nothing the catalog says of the generated code holds.
	type record struct{ json, code, refused string }
	records := []record{{`"view_reads": ?true,`, "SQLETCH134", `"actor_names"`}}
	relations := record{`"inheritance": ?[0-9]+,`, "SQLETCH134", "older sqletch"}
	if dialectName == "postgres" {
		relations.code, relations.refused = "SQLETCH207", "inheritance record"
	}
	records = append(records, relations)
	for _, rec := range records {
		raw, err = os.ReadFile(catPath)
		if err != nil {
			t.Fatal(err)
		}
		var before cache.Catalog
		if err := json.Unmarshal(raw, &before); err != nil {
			t.Fatal(err)
		}
		stripped := regexp.MustCompile(`\s*`+rec.json).ReplaceAll(raw, nil)
		if bytes.Equal(stripped, raw) {
			t.Fatalf("%s not found in catalog.json:\n%s", rec.json, raw)
		}
		if err := os.WriteFile(catPath, stripped, 0o644); err != nil {
			t.Fatal(err)
		}
		code, text = run(func(o, e *bytes.Buffer) int { return cli.Check(ctx, configPath, false, false, opts, o, e) })
		if code == cli.ExitOK || !strings.Contains(text, rec.code) || !strings.Contains(text, rec.refused) ||
			!strings.Contains(text, "sqletch generate") {
			t.Errorf("offline check with a catalog lacking %s: exit %d\n%s", rec.json, code, text)
		}
		if code, text := generate(); code != cli.ExitOK {
			t.Fatalf("generate on a catalog without %s: exit %d\n%s", rec.json, code, text)
		}
		again, err := os.ReadFile(catPath)
		if err != nil {
			t.Fatal(err)
		}
		// Not a byte comparison: a reset PostgreSQL database assigns
		// new OIDs.
		var got cache.Catalog
		if err := json.Unmarshal(again, &got); err != nil {
			t.Fatal(err)
		}
		if !got.ViewReads || got.Inheritance == 0 || got.Inheritance != before.Inheritance {
			t.Errorf("generate did not restore %s:\n%s", rec.json, again)
		}
	}
}

func TestSQLitePolicyViewCLI(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Minute)
	defer cancel()
	// A name that only resembles SQLite's reserved "sqlite_" prefix is
	// an ordinary view: the chain through it to audit_logs must hold.
	schema := policyViewSchema("INTEGER", "TEXT") +
		"CREATE VIEW sqliteX AS SELECT id, action FROM audit_logs;\n" +
		"CREATE VIEW via_sqlitex AS SELECT id, action FROM sqliteX;\n"
	runPolicyViewCLI(t, ctx, "sqlite", "3", "", "integer", schema, "sqliteX", "via_sqlitex")
}

func TestPostgresPolicyViewCLI(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	dsn, cleanup, err := devdb.AcquireDSN(ctx, devdb.Config{
		DSN:              os.Getenv("SQLETCH_TEST_DSN"),
		AllowDestructive: true,
		ServerVersion:    "16",
	})
	if err != nil {
		t.Fatalf("acquire: %v", err)
	}
	defer cleanup()
	// A materialized view holds a copy of the rows: reading it is still
	// a read of every tenant's data.
	// An inheritance child holds rows a read of the parent returns, and
	// a view over the child reads them too (design 14 §17).
	schema := policyViewSchema("BIGINT", "TEXT") +
		"CREATE MATERIALIZED VIEW audit_snapshot AS SELECT id, action FROM audit_logs;\n" +
		"CREATE TABLE audit_logs_archive () INHERITS (audit_logs);\n" +
		"CREATE VIEW archived_audit AS SELECT id, action FROM audit_logs_archive;\n" +
		// Multiple inheritance: audit_both's rows are returned by a read
		// of audit_logs and by a read of audit_notes.
		"CREATE TABLE audit_notes (id BIGINT NOT NULL, action TEXT NOT NULL);\n" +
		"CREATE TABLE audit_both () INHERITS (audit_logs, audit_notes);\n"
	runPolicyViewCLI(t, ctx, "postgres", "16", dsn, "bigint", schema, "audit_snapshot", "audit_logs_archive", "archived_audit", "audit_notes", "audit_both")
}

// A foreign table can be an inheritance child: the snapshot's tables do
// not hold it, its inheritance record does, and a view over it reads the
// designated table's rows too.
//
// It always runs in its own disposable container, whatever
// SQLETCH_TEST_DSN says: a foreign table needs an extension and a
// server, which only a superuser creates and which are objects of the
// whole database.
func TestPostgresPolicyForeignChildCLI(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	dsn, cleanup, err := devdb.AcquireDSN(ctx, devdb.Config{AllowDestructive: true, ServerVersion: "16"})
	if err != nil {
		t.Fatalf("start a PostgreSQL container: %v", err)
	}
	defer cleanup()
	schema := policyViewSchema("BIGINT", "TEXT") +
		"CREATE EXTENSION IF NOT EXISTS postgres_fdw;\n" +
		"CREATE SERVER audit_elsewhere FOREIGN DATA WRAPPER postgres_fdw;\n" +
		"CREATE FOREIGN TABLE audit_remote () INHERITS (audit_logs) SERVER audit_elsewhere;\n" +
		"CREATE VIEW remote_audit AS SELECT id, action FROM audit_remote;\n"
	runPolicyViewCLI(t, ctx, "postgres", "16", dsn, "bigint", schema, "audit_remote", "remote_audit")
}

func TestMySQLPolicyViewCLI(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Minute)
	defer cancel()
	dsn, cleanup, err := devdb.AcquireMySQLDSN(ctx, devdb.Config{
		DSN:              os.Getenv("SQLETCH_TEST_MYSQL_DSN"),
		AllowDestructive: true,
		ServerVersion:    "8.4",
	})
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	runPolicyViewCLI(t, ctx, "mysql", "8.4", dsn, "bigint", policyViewSchema("BIGINT", "VARCHAR(64)"))
}

// A MERGE table returns the rows of its members (design 14 §11.27). The
// schema is the one above with MyISAM tables, a MERGE table over
// audit_logs and a view over that.
func TestMySQLPolicyMergeTableCLI(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Minute)
	defer cancel()
	dsn, cleanup, err := devdb.AcquireMySQLDSN(ctx, devdb.Config{
		DSN:              os.Getenv("SQLETCH_TEST_MYSQL_DSN"),
		AllowDestructive: true,
		ServerVersion:    "8.4",
	})
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	schema := strings.ReplaceAll(policyViewSchema("BIGINT", "VARCHAR(64)"), " NOT NULL);", " NOT NULL) ENGINE=MyISAM;") + `
CREATE TABLE archived_audit LIKE audit_logs;
CREATE TABLE all_audit (id BIGINT NOT NULL, tenant_id BIGINT NOT NULL, action VARCHAR(64) NOT NULL, KEY (id))
  ENGINE=MERGE UNION=(audit_logs, archived_audit) COMMENT='x
) UNION=(actors)';
CREATE VIEW all_audit_v AS SELECT id, action FROM all_audit;
`
	// MERGE needs the same keys in every table: audit_logs has a PRIMARY
	// KEY, which a MERGE table cannot have.
	schema = strings.Replace(schema, "id BIGINT PRIMARY KEY, tenant_id", "id BIGINT NOT NULL, KEY (id), tenant_id", 1)
	runPolicyViewCLI(t, ctx, "mysql", "8.4", dsn, "bigint", schema, "all_audit", "all_audit_v")
}

// MySQL maps the columns of a MERGE table to its members' by position: with
// both tables designated, a conjunct on the MERGE table can still test
// another column of the member. The server shows the other tenant's row.
func TestMySQLPolicyMergeTableColumns(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Minute)
	defer cancel()
	// A schema without the tables below: the common one has an audit_logs.
	conn, _ := acquireMySQLWithSchema(t, "CREATE TABLE unrelated (id BIGINT);")
	dsn, cleanup, err := devdb.AcquireMySQLDSN(ctx, devdb.Config{
		DSN: os.Getenv("SQLETCH_TEST_MYSQL_DSN"), AllowDestructive: true, ServerVersion: "8.4",
	})
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	const member = "CREATE TABLE audit_logs (tenant_id BIGINT NOT NULL, account_id BIGINT NOT NULL) ENGINE=MyISAM"
	for _, tc := range []struct {
		name, columns string
		leaks         bool
	}{
		{"same order", "TENANT_ID BIGINT NOT NULL, account_id BIGINT NOT NULL", false},
		{"other order", "account_id BIGINT NOT NULL, tenant_id BIGINT NOT NULL", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			merge := "CREATE TABLE all_audit (" + tc.columns + ") ENGINE=MERGE UNION=(audit_logs)"
			for _, s := range []string{
				// What a generate run before left in a shared database.
				"DROP VIEW IF EXISTS audit_v", "DROP TABLE IF EXISTS all_audit, audit_logs",
				member, merge, "INSERT INTO audit_logs (tenant_id, account_id) VALUES (1, 2), (2, 1)",
			} {
				if _, err := conn.Execute(s); err != nil {
					t.Fatalf("%s: %v", s, err)
				}
			}
			deleted, err := conn.Execute("DELETE FROM all_audit WHERE tenant_id = 1")
			if err != nil {
				t.Fatal(err)
			}
			deleted.Close()
			left, err := conn.Execute("SELECT tenant_id FROM audit_logs")
			if err != nil {
				t.Fatal(err)
			}
			defer left.Close()
			kept, err := left.GetInt(0, 0)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := conn.Execute("DROP TABLE all_audit, audit_logs"); err != nil {
				t.Fatal(err)
			}
			if leaks := kept != 2; leaks != tc.leaks {
				t.Fatalf("the delete for tenant 1 left tenant %d's row, want a leak: %v", kept, tc.leaks)
			}

			for query, kind := range map[string]string{
				"SELECT a.account_id FROM all_audit AS a LIMIT 9": ":many",
				"SELECT v.account_id FROM audit_v AS v LIMIT 9":   ":many",
				"DELETE FROM all_audit":                           ":exec",
			} {
				dir := t.TempDir()
				writeFile(t, dir, "db/schema.sql", member+";\n"+merge+";\nCREATE VIEW audit_v AS SELECT tenant_id, account_id FROM all_audit;\n")
				writeFile(t, dir, "queries/q.sql", "-- name: Q "+kind+"\n"+query+";\n")
				writeFile(t, dir, "sqletch.yaml", policyViewConfig("mysql", "8.4", dsn, "bigint", "audit_logs, all_audit, audit_v"))
				var out, errW bytes.Buffer
				code := cli.Generate(ctx, filepath.Join(dir, "sqletch.yaml"), false, cli.RunOptions{AllowDestructive: true}, &out, &errW)
				text := out.String() + errW.String()
				if tc.leaks && (code == cli.ExitOK || !strings.Contains(text, "SQLETCH134") || !strings.Contains(text, "by position")) ||
					!tc.leaks && code != cli.ExitOK {
					t.Errorf("%s: exit %d\n%s", query, code, text)
				}
			}
		})
	}
}

// MySQL opens no MERGE table whose member allows NULL where the MERGE
// table does not: the analyzer trusts the MERGE table's NOT NULL for that
// reason (design 14 §11.27).
func TestMySQLMergeTableRefusesNullableMember(t *testing.T) {
	conn, _ := acquireMySQL(t)
	for _, s := range []string{
		"CREATE TABLE mm_null (id BIGINT NULL, KEY (id)) ENGINE=MyISAM",
		"CREATE TABLE mm_all (id BIGINT NOT NULL, KEY (id)) ENGINE=MERGE UNION=(mm_null)",
	} {
		if _, err := conn.Execute(s); err != nil {
			t.Fatalf("%s: %v", s, err)
		}
	}
	defer func() { _, _ = conn.Execute("DROP TABLE mm_all, mm_null") }()
	if _, err := conn.Execute("SELECT id FROM mm_all"); err == nil || !strings.Contains(err.Error(), "1168") {
		t.Errorf("SELECT from the MERGE table: %v, want ERROR 1168", err)
	}
}

// A table name can hold a line break, and SHOW CREATE TABLE prints it as it
// is: the member list is still read whole.
func TestMySQLMergeMembersWithLineBreaks(t *testing.T) {
	conn, _ := acquireMySQL(t)
	defer func() {
		_, _ = conn.Execute("DROP TABLE IF EXISTS mb_all, mb_a, `mb\n# b`")
	}()
	for _, s := range []string{
		"CREATE TABLE mb_a (id BIGINT NOT NULL, KEY (id) INVISIBLE) ENGINE=MyISAM",
		"CREATE TABLE `mb\n# b` LIKE mb_a",
		"CREATE TABLE mb_all (id BIGINT NOT NULL, KEY (id) INVISIBLE) ENGINE=MERGE UNION=(mb_a, `mb\n# b`)",
	} {
		if _, err := conn.Execute(s); err != nil {
			t.Fatalf("%s: %v", s, err)
		}
	}
	cat, err := mysql.NewOracle(conn).Snapshot(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	members := map[string]bool{}
	for _, in := range cat.Inherits {
		for _, p := range in.Parents {
			if p.Name == "mb_all" {
				members[in.Child.Name] = true
			}
		}
	}
	if len(members) != 2 || !members["mb_a"] || !members["mb\n# b"] {
		t.Errorf("members of mb_all: %v", members)
	}
}
