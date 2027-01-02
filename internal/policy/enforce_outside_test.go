package policy

import (
	"strings"
	"testing"

	"github.com/moznion/go-sqletch/internal/cache"
	"github.com/moznion/go-sqletch/internal/diagnostics"
	"github.com/moznion/go-sqletch/internal/dialect"
)

// outsideCatalog holds the designated orders and the undesignated
// accounts in schema; on PostgreSQL also a foreign table far, one named
// like accounts in another schema, and a view over far.
func outsideCatalog(profile dialect.LexerProfile, schema string) *cache.Catalog {
	cat := &cache.Catalog{Inheritance: dialect.RelationsVersion(profile), ViewReads: true, ViewReadsVersion: dialect.ViewReadsVersion(profile), Tables: []cache.Table{
		{Schema: schema, Name: "accounts", OID: 1},
		{Schema: schema, Name: "orders", OID: 2},
	}}
	if schema == "public" {
		cat.Tables = append(cat.Tables,
			cache.Table{Schema: "public", Name: "far_view", OID: 3, IsView: true, Reads: []cache.RelName{{Schema: "public", Name: "far"}}},
			cache.Table{Schema: "public", Name: "pg_view", OID: 4, IsView: true, Reads: []cache.RelName{{Schema: "information_schema", Name: "tables"}}},
			cache.Table{Schema: "public", Name: "twice", OID: 5},
			cache.Table{Schema: "public", Name: "report", OID: 6, IsView: true, Reads: []cache.RelName{{Schema: "information_schema", Name: "custom_view"}}},
			cache.Table{Schema: "public", Name: "report_view", OID: 7, IsView: true, Reads: []cache.RelName{{Schema: "information_schema", Name: "custom_view"}, {Schema: "public", Name: "report"}}},
		)
		cat.ForeignTables = []cache.RelName{{Schema: "ext", Name: "twice"}, {Schema: "public", Name: "far"}}
	}
	if schema == "main" {
		// The SQLite record also lists the WITH entries of a view's body.
		cat.Tables = append(cat.Tables, cache.Table{Schema: "main", Name: "with_view", OID: 3, IsView: true,
			Reads: []cache.RelName{{Name: "c"}, {Name: "sqlite_master"}, {Schema: "main", Name: "accounts"}}})
	}
	return cat
}

func (k dialectKit) enforceOutside(t *testing.T, sql, schema string, pol Policy) []diagnostics.Diagnostic {
	t.Helper()
	q := k.scan(t, sql)
	_, r := k.render(t, q)
	tree, err := k.fe.Parse(r.SQL)
	if err != nil {
		t.Fatalf("%s: %v", sql, err)
	}
	return EnforceWithCatalog(k.profile, k.fe, []Policy{pol}, q, tree, r, outsideCatalog(k.profile, schema))
}

// A relation the snapshot does not hold can be a view over a designated
// table: a read the policy governs is refused (design 14 §20).
func TestEnforceOutside_Refused(t *testing.T) {
	all := Policy{Name: "tenant_scope", Tables: []string{"orders"}, Predicate: "{}.tenant_id = 1"}
	updateOnly := all
	updateOnly.Kinds = []dialect.StmtKind{dialect.StmtUpdate}
	deleteOnly := all
	deleteOnly.Kinds = []dialect.StmtKind{dialect.StmtDelete}
	selectOnly := all
	selectOnly.Kinds = []dialect.StmtKind{dialect.StmtSelect}
	for _, tc := range []struct {
		dialect, sql, name string
		pol                Policy
	}{
		{"mysql", "SELECT v.id FROM reporting.v_orders AS v LIMIT 1", "reporting.v_orders", all},
		{"mysql", "SELECT v.id FROM reporting.accounts AS v LIMIT 1", "reporting.accounts", all}, // accounts of app says nothing
		{"mysql", "SELECT v.id FROM APP.accounts AS v LIMIT 1", "APP.accounts", all},             // another database where names keep their case
		{"mysql", "SELECT a.id FROM accounts AS a WHERE a.id IN (SELECT v.id FROM reporting.v AS v) LIMIT 1", "reporting.v", all},
		{"mysql", "WITH c AS (SELECT v.id FROM reporting.v AS v) SELECT c.id FROM c LIMIT 1", "reporting.v", all},
		{"mysql", "WITH v AS (SELECT a.id FROM accounts AS a) SELECT x.id FROM reporting.v AS x JOIN v ON v.id = x.id LIMIT 1", "reporting.v", all},
		{"mysql", "WITH a AS (SELECT b.id FROM b), b AS (SELECT 1 AS id) SELECT a.id FROM a LIMIT 1", "b", all}, // not yet in scope
		{"mysql", "UPDATE accounts AS a JOIN reporting.v AS v ON v.id = a.id SET a.id = 1", "reporting.v", updateOnly},
		{"mysql", "DELETE a FROM accounts AS a JOIN reporting.v AS v ON v.id = a.id", "reporting.v", all},
		{"mysql", "SELECT u.id FROM mysql.orders_v AS u LIMIT 1", "mysql.orders_v", all}, // a user's view in the system database
		{"mysql", "SELECT u.id FROM SYS.version AS u LIMIT 1", "SYS.version", all},
		{"sqlite", "SELECT v.id FROM recent AS v LIMIT 1", "recent", all},
		{"sqlite", `SELECT v.id FROM "temp".accounts AS v LIMIT 1`, "temp.accounts", all},
		{"sqlite", "SELECT a.id FROM accounts AS a WHERE a.id IN recent LIMIT 1", "recent", all},
		{"sqlite", "UPDATE accounts SET id = 1 WHERE id IN (SELECT v.id FROM recent AS v)", "recent", updateOnly},
		{"sqlite", "WITH a AS (WITH recent AS (SELECT 1 AS id) SELECT r.id FROM recent AS r) SELECT b.id FROM recent AS b LIMIT 1", "recent", all},
		{"postgres", "SELECT f.id FROM far AS f", "far", all},
		{"postgres", "SELECT f.id FROM public.far AS f", "public.far", all},
		{"postgres", "SELECT f.id FROM far_view AS f", "far_view", all},
		{"postgres", "SELECT r.id FROM report AS r", "report", all}, // a user's view in a schema the snapshot leaves out
		{"postgres", "SELECT r.id FROM report_view AS r", "report_view", all},
		{"mysql", "INSERT INTO app.accounts (id) SELECT a.id FROM reporting.accounts AS a", "reporting.accounts", all},
		{"mysql", "INSERT INTO reporting.log (id) SELECT l.id FROM reporting.log AS l", "reporting.log", all},
		{"mysql", "INSERT INTO reporting.accounts (id) SELECT a.id FROM app.accounts AS a ON DUPLICATE KEY UPDATE id = 1", "reporting.accounts", all},
		{"mysql", "UPDATE reporting.accounts AS r JOIN app.accounts AS a ON a.id = r.id SET r.id = 1", "reporting.accounts", updateOnly},
		{"postgres", "INSERT INTO ext.twice (id) SELECT t.id FROM ext.twice AS t", "ext.twice", all}, // written and read
		{"postgres", "INSERT INTO ext.twice (id) WITH c AS (SELECT t.id FROM ext.twice AS t) SELECT c.id FROM c", "ext.twice", all},
		{"sqlite", "SELECT p.rowid FROM pragma_foreign_key_check('orders') AS p", "pragma_foreign_key_check", all},
		{"sqlite", "SELECT p.integrity_check FROM main.pragma_Integrity_Check('orders') AS p", "main.pragma_Integrity_Check", all},
		{"sqlite", "SELECT p.quick_check FROM pragma_quick_check AS p", "pragma_quick_check", all},
		{"sqlite", `SELECT p.id FROM "temp".pragma_table_info AS p`, "temp.pragma_table_info", all},
		{"sqlite", `SELECT j.value FROM "temp".json_each('[1]') AS j`, "temp.json_each", all},
		{"sqlite", `INSERT INTO "temp".log (id) SELECT l.id FROM "temp".log AS l`, "temp.log", all},
		{"postgres", "WITH d AS (DELETE FROM public.far RETURNING id) INSERT INTO ext.far (id) SELECT d.id FROM d", "public.far", deleteOnly},
		// A nested INSERT's target that something else reads too, and a
		// conflict arm.
		{"postgres", "WITH d AS (INSERT INTO ext.far (id) SELECT f.id FROM ext.far AS f RETURNING id) SELECT d.id FROM d", "ext.far", all},
		{"postgres", "WITH d AS (INSERT INTO ext.far (id) VALUES (1) RETURNING id) SELECT f.id FROM ext.far AS f", "ext.far", all},
		{"postgres", "WITH d AS (INSERT INTO ext.far (id) VALUES (1) RETURNING (SELECT max(f.id) FROM ext.far AS f) AS id) SELECT d.id FROM d", "ext.far", all},
		{"postgres", "WITH d AS (INSERT INTO ext.far (id) VALUES (1)) INSERT INTO ext.far (id) SELECT f.id FROM ext.far AS f", "ext.far", all},
		{"postgres", "WITH d AS (INSERT INTO public.far (id) VALUES (1)) SELECT f.id FROM far AS f", "far", all},
		{"postgres", "WITH d AS (INSERT INTO ext.far (id) VALUES (1) ON CONFLICT (id) DO UPDATE SET id = 2) SELECT 1 AS id", "ext.far", all},
		{"postgres", "WITH d AS (INSERT INTO ext.far (id) VALUES (1) ON CONFLICT (id) DO UPDATE SET id = 2) SELECT 1 AS id", "ext.far", updateOnly},
		{"postgres", "WITH d AS (INSERT INTO ext.far (id) VALUES (1)), e AS (DELETE FROM ext.far) SELECT 1 AS id", "ext.far", deleteOnly},
		{"postgres", "WITH d AS (INSERT INTO ext.far (id) VALUES (1) RETURNING id) SELECT d.id FROM d\n@choose(sort)\n@case(up)\nORDER BY (SELECT max(a.id) FROM accounts AS a)\n@case(far)\nORDER BY (SELECT max(f.id) FROM ext.far AS f)\n@default\nORDER BY d.id\n@end", "ext.far", all},
		{"postgres", "WITH e AS (DELETE FROM ext.far) SELECT 1 AS id", "ext.far", selectOnly}, // as for a designated table
		{"postgres", "WITH d AS (INSERT INTO ext.far (id) VALUES (1) ON CONFLICT (id) DO UPDATE SET id = 2 RETURNING id) SELECT d.id FROM d", "ext.far", selectOnly},
		// The WITH entry reads the target it is named like.
		// A MERGE matches its target's rows, whatever it does then.
		{"postgres", "WITH d AS (MERGE INTO ext.far AS f USING accounts AS a ON f.id = a.id WHEN NOT MATCHED THEN INSERT (id) VALUES (a.id) RETURNING f.id) SELECT d.id FROM d", "ext.far", selectOnly},
		{"postgres", "WITH d AS (DELETE FROM accounts AS a USING ext.far AS f WHERE f.id = a.id RETURNING a.id) INSERT INTO log (id) SELECT d.id FROM d", "ext.far", deleteOnly},
		{"postgres", "WITH far AS (SELECT f.id FROM far AS f) INSERT INTO far (id) SELECT x.id FROM far AS x", "far", all},
		{"postgres", "SELECT f.id FROM twice AS f", "twice", all}, // either of two relations
		{"postgres", "SELECT f.id FROM ext.twice AS f", "ext.twice", all},
		{"postgres", "WITH far AS (SELECT 1 AS id) UPDATE far SET id = 2", "far", updateOnly}, // a target is never the WITH entry
		{"postgres", "SELECT v.id FROM information_schema.orders_v AS v", "information_schema.orders_v", all},
	} {
		k, schema := outsideKit(tc.dialect)
		diags := k.enforceOutside(t, tc.sql, schema, tc.pol)
		wantCodes(t, tc.dialect+": "+tc.sql, diags, diagnostics.CodePolicyViewRead)
		if len(diags) == 1 && !strings.Contains(diags[0].Message, `"`+tc.name+`"`) {
			t.Errorf("%s: the message does not name %s: %s", tc.sql, tc.name, diags[0].Message)
		}
	}
}

// What the snapshot holds, what the statement defines itself, the
// engine's own relations, a designated name and an ungoverned use pass.
func TestEnforceOutside_Accepted(t *testing.T) {
	all := Policy{Name: "tenant_scope", Tables: []string{"orders"}, Predicate: "{}.tenant_id = 1"}
	deleteOnly := all
	deleteOnly.Kinds = []dialect.StmtKind{dialect.StmtDelete}
	far := all
	far.Tables = []string{"orders", "v_orders", "recent", "far", "far_view"}
	for _, tc := range []struct {
		dialect, sql string
		pol          Policy
	}{
		{"mysql", "SELECT a.id FROM app.accounts AS a LIMIT 1", all},
		{"mysql", "SELECT t.TABLE_NAME FROM INFORMATION_SCHEMA.TABLES AS t LIMIT 1", all},
		{"mysql", "SELECT t.THREAD_ID FROM performance_schema.threads AS t LIMIT 1", all},
		{"mysql", "SELECT u.User FROM mysql.user AS u LIMIT 1", all},
		{"mysql", "SELECT v.id FROM reporting.v_orders AS v WHERE v.tenant_id = 1 LIMIT 1", far},
		{"mysql", "SELECT v.id FROM reporting.v_orders AS v LIMIT 1", deleteOnly},
		{"mysql", "INSERT INTO reporting.log (id) VALUES (1)", all},
		{"mysql", "INSERT INTO reporting.accounts (id) SELECT a.id FROM app.accounts AS a", all}, // the unknown one is only written
		{"mysql", "INSERT INTO reporting.accounts (id) SELECT a.id FROM app.accounts AS a\n@choose(sort)\n@case(up)\nORDER BY a.id\n@default\nORDER BY a.id DESC\n@end", all},
		{"sqlite", `INSERT INTO "temp".accounts (id) SELECT a.id FROM main.accounts AS a`, all},
		{"sqlite", "SELECT v.id FROM with_view AS v LIMIT 1", all},
		{"postgres", "INSERT INTO ext.twice (id) SELECT a.id FROM public.twice AS a", all},
		{"postgres", "WITH d AS (DELETE FROM public.twice RETURNING id) INSERT INTO ext.twice (id) SELECT d.id FROM d", deleteOnly},
		// A WITH entry of the target's name is no read of the target.
		{"postgres", "WITH far AS (SELECT 1 AS id) INSERT INTO far (id) SELECT x.id FROM far AS x", all},
		{"sqlite", "WITH log AS (SELECT 1 AS id) INSERT INTO log (id) SELECT x.id FROM log AS x", all},
		{"mysql", "INSERT INTO log (id) WITH log AS (SELECT 1 AS id) SELECT x.id FROM log AS x", all},
		// Nor is the target of a nested INSERT.
		{"postgres", "WITH d AS (INSERT INTO ext.far (id) VALUES (1)) SELECT 1 AS id", all},
		{"postgres", "WITH d AS (INSERT INTO ext.far (id) VALUES (1) ON CONFLICT DO NOTHING RETURNING id) SELECT d.id FROM d", all},
		{"postgres", "WITH d AS (INSERT INTO ext.far (id) VALUES (1)), e AS (INSERT INTO ext.far (id) VALUES (2)) INSERT INTO ext.far (id) VALUES (3)", all},
		{"postgres", "WITH d AS (INSERT INTO ext.far (id) VALUES (1) RETURNING id) SELECT d.id FROM d\n@choose(sort)\n@case(up)\nORDER BY d.id\n@default\nORDER BY d.id DESC\n@end", all},
		{"mysql", "WITH c AS (SELECT a.id FROM accounts AS a) SELECT c.id FROM c LIMIT 1", all},
		{"mysql", "WITH c AS (SELECT 1 AS id), d AS (SELECT c.id FROM c) SELECT d.id FROM d WHERE d.id IN (SELECT c.id FROM c) LIMIT 1", all},
		{"mysql", "WITH RECURSIVE c AS (SELECT 1 AS id UNION ALL SELECT c.id + 1 FROM c WHERE c.id < 3) SELECT c.id FROM c LIMIT 1", all},
		{"mysql", "SELECT a.id FROM accounts AS a WHERE a.id IN (WITH c AS (SELECT 1 AS id) SELECT c.id FROM c) LIMIT 1", all},
		{"mysql", "DELETE a FROM accounts AS a JOIN accounts AS b ON b.id = a.id", all}, // a names the FROM item
		{"mysql", "SELECT a.id FROM accounts AS a LIMIT 1 FOR UPDATE OF a", all},
		{"sqlite", "SELECT a.id FROM MAIN.accounts AS a LIMIT 1", all},
		{"sqlite", "SELECT m.name FROM SQLITE_MASTER AS m LIMIT 1", all},
		{"sqlite", "SELECT j.value FROM json_each('[1]') AS j LIMIT 1", all},
		{"sqlite", "SELECT p.name FROM pragma_table_info('orders') AS p LIMIT 1", all},
		{"sqlite", "SELECT j.value FROM MAIN.json_each('[1]') AS j LIMIT 1", all},
		{"sqlite", "SELECT p.schema_version FROM pragma_schema_version AS p LIMIT 1", all},
		{"sqlite", "SELECT p.encoding FROM main.pragma_encoding AS p LIMIT 1", all},
		{"sqlite", "WITH a AS (SELECT b.id FROM b), b AS (SELECT 1 AS id) SELECT A.id FROM A LIMIT 1", all},
		{"sqlite", "WITH c AS (SELECT 1 AS id) SELECT a.id FROM accounts AS a WHERE a.id IN c LIMIT 1", all},
		{"sqlite", "WITH c AS (SELECT 1 AS id) DELETE FROM accounts WHERE id IN (SELECT c.id FROM c)", all},
		{"postgres", "SELECT c.relname FROM pg_class AS c", all},
		{"postgres", "SELECT c.relname FROM pg_catalog.pg_class AS c", all},
		{"postgres", "SELECT t.table_name FROM information_schema.tables AS t", all},
		{"postgres", "SELECT v.id FROM pg_view AS v", all},
		{"postgres", "SELECT a.id FROM public.twice AS a", all},
		{"postgres", "SELECT a.id FROM accounts AS a FOR UPDATE OF a", all},
		{"postgres", "WITH RECURSIVE a AS (SELECT b.id FROM b), b AS (SELECT 1 AS id) SELECT a.id FROM a", all},
		{"postgres", "WITH c AS (DELETE FROM accounts RETURNING id) SELECT c.id FROM c", all},
		{"postgres", "WITH c AS (SELECT 1 AS id) INSERT INTO accounts (id) SELECT c.id FROM c", all},
		{"postgres", "SELECT f.id FROM far AS f WHERE f.tenant_id = 1", far},
	} {
		k, schema := outsideKit(tc.dialect)
		wantCodes(t, tc.dialect+": "+tc.sql, k.enforceOutside(t, tc.sql, schema, tc.pol))
	}
}

// A relation that only another rendering names counts, also when the
// maximal one has a table of the same name.
func TestEnforceOutside_OtherRendering(t *testing.T) {
	pol := Policy{Name: "tenant_scope", Tables: []string{"orders"}, Predicate: "{}.tenant_id = 1"}
	const sql = `SELECT a.id FROM accounts AS a
@choose(sort)
@case(here)
ORDER BY (SELECT max(x.id) FROM accounts AS x)
@case(there)
ORDER BY (SELECT max(x.id) FROM reporting.accounts AS x)
@default
ORDER BY a.id
@end
LIMIT 1`
	k, schema := outsideKit("mysql")
	wantCodes(t, sql, k.enforceOutside(t, sql, schema, pol), diagnostics.CodePolicyViewRead)
}

func outsideKit(name string) (dialectKit, string) {
	switch name {
	case "mysql":
		return mysqlKit, "app"
	case "sqlite":
		return sqliteKit, "main"
	}
	return pgKit, "public"
}
