package cli

import (
	"fmt"
	"os"
	"strings"
	"testing"

	"github.com/moznion/go-sqletch/internal/config"
	"github.com/moznion/go-sqletch/internal/diagnostics"
	"github.com/moznion/go-sqletch/internal/template"
)

// Deterministic companions of the leak fuzzers (policy_leak_fuzz_test.go),
// judged by the same oracle (judgeCase: a real engine). They cover what
// the byte-driven generator does not emit:
//
//   - names: every small FROM over {orders, acc} with aliases that
//     collide with each other, with a table name, or differ only in case
//     or quoting, under each scope that can rebind a name (derived table,
//     CTE, shadowing CTE, sublink, joined DML);
//   - positions: a designated read in each place a statement can hold
//     one, and each way a WHERE or ON can end;
//   - hand-written predicates that look like the woven conjunct but do
//     not scope the read;
//   - the construct slots other than the @if-present conjunct.
//
// The property is the fuzzers': a template the pipeline accepts answers
// tid = 1 without tenant 2's rows. A woven statement the engine rejects
// is loud, so it is not a finding here: a CTE named like a designated
// table, or two FROM items of one name, make the conjunct's qualifier
// unresolvable or ambiguous, and the weaver scopes them anyway.

// scopeAliases are the alias spellings of the name enumeration: none,
// two plain ones, each table's own name, a case variant and a quoted one.
func scopeAliases(d leakDialect) []string {
	q := `"o"`
	if d.name == "mysql" {
		q = "`o`"
	}
	return []string{"", "o", "a", "orders", "acc", "O", q}
}

func scopeItem(table, alias string) string {
	if alias == "" {
		return table
	}
	return table + " AS " + alias
}

// scopeFroms are the FROM clauses of one or two items, at least one of
// them orders.
func scopeFroms(d leakDialect) []string {
	var items []string
	for _, t := range []string{"orders", "acc"} {
		for _, a := range scopeAliases(d) {
			items = append(items, scopeItem(t, a))
		}
	}
	var out []string
	for _, l := range items {
		lo := strings.HasPrefix(l, "orders")
		if lo {
			out = append(out, l)
		}
		for _, r := range items {
			if !lo && !strings.HasPrefix(r, "orders") {
				continue
			}
			out = append(out, l+", "+r, l+" CROSS JOIN "+r, l+" LEFT JOIN "+r+" ON 1 = 1", l+" JOIN "+r+" ON 1 = 1")
		}
	}
	return out
}

// scopeWheres qualify a column with each alias spelling, so that the
// statement also says which relation a name reaches.
func scopeWheres(d leakDialect) []string {
	out := []string{""}
	for _, a := range scopeAliases(d)[1:] {
		out = append(out, " WHERE "+a+".id > 0")
	}
	return out
}

// scopeCases enumerates the name dimension. A core's answer is its row
// count, which every wrapper hands to the outer query exactly (nums
// holds 0..2999), so a row of tenant 2 anywhere moves the result.
func scopeCases(d leakDialect) []leakCase {
	var out []leakCase
	add := func(s string) { out = append(out, leakCase{src: "-- name: Q :many\n" + s + "\n", influence: true}) }
	dml := func(s string) { out = append(out, leakCase{src: "-- name: Q :exec\n" + s + "\n", dml: true}) }
	nums := numsTable(d)
	wheres := scopeWheres(d)
	for _, f := range scopeFroms(d) {
		for _, w := range wheres {
			core := "SELECT count(*) AS c FROM " + f + w
			add("SELECT count(*) AS n FROM " + f + w)
			for _, n := range []string{"d", "orders", "o"} {
				add("SELECT " + n + ".c AS n FROM (" + core + ") AS " + n)
			}
			for _, n := range []string{"x", "orders", "acc", "o"} {
				add("WITH " + n + " AS (" + core + ") SELECT " + n + ".c AS n FROM " + n)
			}
			for _, n := range []string{"orders", "acc", "o", "a"} {
				add("WITH " + n + " AS (SELECT id, k FROM acc) SELECT count(*) AS n FROM " + f + w)
				add("WITH " + n + " AS (SELECT id, k, tenant_id FROM orders) SELECT count(*) AS n FROM " + f + w)
			}
			for _, n := range []string{"z", "o", "orders", "acc"} {
				add("SELECT " + n + ".id AS n FROM " + nums + " AS " + n + " WHERE " + n + ".id = (" + core + ")")
				add("SELECT count(*) AS n FROM orders AS " + n + " WHERE " + n + ".id <= 100 + (" + core + ")")
				add("SELECT count(*) AS n FROM orders AS " + n + " WHERE " + n + ".id <= 100 + (" + core + ") AND " + n + ".id > 0")
				add("SELECT count(*) AS n FROM orders AS " + n + " WHERE EXISTS (" + core + ") OR " + n + ".id > 0")
			}
		}
	}
	for _, ta := range scopeAliases(d) {
		t := scopeItem("orders", ta)
		for _, tbl := range []string{"orders", "acc"} {
			for _, ra := range scopeAliases(d) {
				r := scopeItem(tbl, ra)
				for _, w := range wheres {
					if d.updateFrom {
						dml("UPDATE " + t + " SET v = 9 FROM " + r + w)
					}
					if d.deleteUsing {
						dml("DELETE FROM " + t + " USING " + r + w)
					}
					if d.multiTableDML {
						dml("UPDATE " + t + " JOIN " + r + " ON 1 = 1 SET v = 9" + w)
						dml("UPDATE " + r + " JOIN " + t + " ON 1 = 1 SET v = 9" + w)
					}
					dml("UPDATE " + t + " SET v = 9 WHERE id IN (SELECT 1 FROM " + r + w + ")")
					dml("DELETE FROM " + t + " WHERE id IN (SELECT 1 FROM " + r + w + ")")
				}
			}
		}
	}
	return out
}

// numsTable names the helper table 0..2999. Like orders/acc it carries
// the process suffix where workers share a database.
func numsTable(d leakDialect) string {
	if d.tableSuffix == "" {
		return "nums"
	}
	return "nums_" + d.tableSuffix
}

func createNums(t *testing.T, d leakDialect, eng leakEngine) {
	t.Helper()
	nums := numsTable(d)
	stmts := []string{"DROP TABLE IF EXISTS " + nums, "CREATE TABLE " + nums + " (id INTEGER PRIMARY KEY)"}
	for lo := 0; lo < 3000; lo += 500 {
		vals := make([]string, 0, 500)
		for i := lo; i < lo+500; i++ {
			vals = append(vals, fmt.Sprintf("(%d)", i))
		}
		stmts = append(stmts, "INSERT INTO "+nums+" (id) VALUES "+strings.Join(vals, ","))
	}
	for _, s := range stmts {
		if err := eng.exec(s, nil); err != nil {
			t.Fatalf("%s: %v", s[:min(len(s), 60)], err)
		}
	}
	t.Cleanup(func() { _ = eng.exec("DROP TABLE IF EXISTS "+nums, nil) })
}

// loudFinding reports a judgeCase finding that is an engine error on
// the woven statement: loud at generate time, so not a leak.
func loudFinding(f string) bool {
	return strings.HasPrefix(f, "unwoven query runs but the woven one fails") ||
		strings.HasPrefix(f, "unwoven statement runs but the woven one fails")
}

// leakStride thins an enumeration: every stride-th case, or all of them
// with SQLETCH_LEAK_FULL=1.
func leakStride(stride int) int {
	if os.Getenv("SQLETCH_LEAK_FULL") != "" {
		return 1
	}
	return stride
}

// checkLeakCases judges every stride-th case under both policy
// spellings and returns how many runs reached the engine.
func checkLeakCases(t *testing.T, d leakDialect, eng leakEngine, cases []leakCase, stride int) (usable int) {
	t.Helper()
	failures := 0
	for i := 0; i < len(cases); i += stride {
		for v := range 2 {
			ok, f := judgeCase(t, d, eng, cases[i], v)
			if ok {
				usable++
			}
			if f != "" && !loudFinding(f) {
				if failures++; failures <= 5 {
					t.Errorf("%s", f)
				}
			}
		}
	}
	if failures > 5 {
		t.Errorf("%d more findings", failures-5)
	}
	return usable
}

// checkNameCollisions runs the name enumeration; minUsable guards
// against an enumeration the pipeline or the engine refuses wholesale.
func checkNameCollisions(t *testing.T, d leakDialect, eng leakEngine, stride, minUsable int) {
	t.Helper()
	createNums(t, d, eng)
	cases := scopeCases(d)
	stride = leakStride(stride)
	if usable := checkLeakCases(t, d, eng, cases, stride); usable < minUsable {
		t.Errorf("%s: only %d of %d cases (stride %d) reached the engine, want at least %d", d.name, usable, len(cases), stride, minUsable)
	}
}

// statementCase wraps a statement of the lists below, declaring the
// parameters it uses.
func statementCase(d leakDialect, s string) leakCase {
	up := strings.ToUpper(strings.TrimSpace(s))
	rows := strings.HasPrefix(up, "SELECT") || strings.HasPrefix(up, "VALUES") || strings.HasPrefix(up, "TABLE") ||
		strings.HasPrefix(up, "(") || strings.Contains(up, "RETURNING") ||
		strings.HasPrefix(up, "WITH") && strings.Contains(up, ") SELECT")
	hdr := "-- name: Q :exec\n"
	if rows {
		hdr = "-- name: Q :many\n"
	}
	for _, p := range []string{"f", "tid"} {
		if strings.Contains(s, ":"+p) {
			hdr += "-- @param " + p + ": " + d.paramType + "\n"
		}
	}
	if strings.Contains(s, ":ks") {
		hdr += "-- @param ks: " + d.paramType + "[]\n"
	}
	return leakCase{src: hdr + s + "\n", dml: !rows, influence: true}
}

// insertsOnly reports a statement that names orders only as the target
// of a plain INSERT, which no policy kind governs.
func insertsOnly(s string) bool {
	up := strings.ToUpper(strings.TrimSpace(s))
	return (strings.HasPrefix(up, "INSERT") || strings.HasPrefix(up, "REPLACE")) &&
		!strings.Contains(up, "SELECT") && !strings.Contains(up, "TABLE ") && !strings.Contains(up, "DO UPDATE") &&
		!strings.Contains(up, "DUPLICATE KEY")
}

// checkStatements judges each statement and, independently of the
// engine, requires an accepted one that names orders to carry the
// tenant conjunct in its maximal rendering. It returns how many
// statements were accepted with the conjunct.
func checkStatements(t *testing.T, d leakDialect, eng leakEngine, stmts ...[]string) (woven int) {
	t.Helper()
	drv := driverFor(config.Config{Dialect: d.name})
	for _, list := range stmts {
		for _, s := range list {
			lc := statementCase(d, s)
			for v := range 2 {
				if _, f := judgeCase(t, d, eng, lc, v); f != "" && !loudFinding(f) {
					t.Errorf("%s", f)
				}
			}
			f, diags := template.NewScanner(drv.profile).ScanFile("q.sql", []byte(d.rename(lc.src)))
			if diagnostics.HasErrors(diags) || len(f.Queries) != 1 {
				continue
			}
			_, rs, diags, err := scanChecks(drv, leakPolicies(d, 0), f.Queries[0], 0, false)
			if err != nil || diagnostics.HasErrors(diags) || len(rs) == 0 {
				continue
			}
			switch {
			case strings.Contains(rs[0].SQL, "tenant_id = "):
				woven++
			case !insertsOnly(s):
				t.Errorf("accepted without a tenant conjunct:\n%s\nrendered:\n%s", s, rs[0].SQL)
			}
		}
	}
	return woven
}

func TestPolicyWeaveNoLeak_NameCollisions_SQLite(t *testing.T) {
	checkNameCollisions(t, sqliteLeakDialect, newSQLiteLeakEngine(t), 5, 1000)
}

func TestPolicyWeaveNoLeak_Statements_SQLite(t *testing.T) {
	d := sqliteLeakDialect
	if n := checkStatements(t, d, newSQLiteLeakEngine(t), hiddenReadsCommon, hiddenReadsSQLite, ineffectiveConjuncts, constructCases); n < 80 {
		t.Errorf("only %d statements were woven: the lists no longer exercise the weaver", n)
	}
}

// hiddenCount reads orders in a scalar subquery: 18 rows for tenant 1,
// 36 unscoped.
const hiddenCount = "(SELECT count(*) FROM orders AS h)"

// hiddenReadsCommon read orders somewhere a scan of the top-level FROM
// does not look, or end the WHERE in a way the lexical scanners must get
// right; legal (or loudly refused) on every dialect.
var hiddenReadsCommon = []string{
	"SELECT " + hiddenCount + " AS n FROM acc AS a",
	"SELECT count(*) AS n FROM acc AS a GROUP BY a.id % (" + hiddenCount + " - 16)",
	"SELECT count(*) AS n FROM acc AS a HAVING " + hiddenCount + " = 18",
	"SELECT count(*) AS n FROM acc AS a JOIN acc AS b ON b.id + 17 = " + hiddenCount,
	"SELECT count(*) AS n FROM acc AS a LEFT JOIN acc AS b ON b.id + 17 = " + hiddenCount,
	"SELECT count(*) AS n FROM acc AS a WHERE CASE WHEN " + hiddenCount + " = 18 THEN 1 ELSE 0 END = 1",
	"SELECT count(*) AS n FROM acc AS a WHERE abs(" + hiddenCount + ") = 18",
	"SELECT count(*) AS n FROM acc AS a WHERE coalesce(NULL, " + hiddenCount + ") = 18",
	"SELECT count(*) AS n FROM acc AS a WHERE a.id + " + hiddenCount + " = 19",
	"SELECT count(*) AS n FROM acc AS a WHERE NOT (" + hiddenCount + " = 18)",
	"SELECT count(*) AS n FROM acc AS a WHERE " + hiddenCount + " = 18 OR a.id = 1",
	"SELECT count(*) AS n FROM acc AS a WHERE " + hiddenCount + " BETWEEN 18 AND 18",
	"SELECT count(*) AS n FROM acc AS a WHERE " + hiddenCount + " IN (18, 19)",
	"SELECT count(*) AS n FROM acc AS a WHERE 18 = (SELECT " + hiddenCount + ")",
	"SELECT count(*) AS n FROM acc AS a WHERE " + hiddenCount + " IN (SELECT 18)",
	"SELECT count(*) AS n FROM acc AS a WHERE EXISTS (SELECT 1 FROM acc AS b WHERE b.id + 17 = " + hiddenCount + ")",
	"SELECT count(*) AS n FROM acc AS a WHERE EXISTS (SELECT 1 FROM acc AS b ORDER BY b.id LIMIT " + hiddenCount + " - 18)",
	"SELECT count(*) AS n FROM acc AS a WHERE 18 = (SELECT count(*) FROM (SELECT h.id FROM orders AS h) AS d)",
	"SELECT count(*) AS n FROM acc AS a WHERE 18 = (SELECT count(*) FROM (SELECT h.id FROM orders AS h UNION ALL SELECT h.id FROM orders AS h WHERE 1 = 0) AS d)",
	"SELECT count(*) AS n FROM acc AS a WHERE 18 = (WITH x AS (SELECT h.id FROM orders AS h) SELECT count(*) FROM x)",
	"WITH x AS (SELECT count(*) AS c FROM orders AS h) SELECT count(*) AS n FROM acc AS a",
	"WITH x AS (SELECT count(*) AS c FROM orders AS h), y AS (SELECT x.c FROM x) SELECT y.c AS n FROM y",
	"WITH RECURSIVE x(c) AS (SELECT count(*) FROM orders AS h UNION ALL SELECT x.c FROM x WHERE 1 = 0) SELECT x.c AS n FROM x",
	"SELECT sum(a.id) OVER (PARTITION BY a.id % (" + hiddenCount + " - 16)) AS n FROM acc AS a",
	"SELECT a.id AS n FROM acc AS a ORDER BY a.id % (" + hiddenCount + " - 16), a.id DESC",
	"SELECT h.secret AS s0 FROM orders h",
	"SELECT h.secret AS s0 FROM (orders AS h)",
	"SELECT h.secret AS s0 FROM (orders AS h JOIN acc AS a ON h.acc_id = a.id)",
	"SELECT h.secret AS s0 FROM (acc AS a LEFT JOIN orders AS h ON h.acc_id = a.id)",
	"SELECT h.secret AS s0 FROM acc AS a LEFT JOIN (orders AS h) ON h.acc_id = a.id",
	"SELECT h.secret AS s0 FROM orders AS h WHERE h.k = 1 GROUP BY h.secret",
	"SELECT h.secret AS s0 FROM orders AS h GROUP BY h.secret HAVING count(*) > 0",
	"SELECT h.secret AS s0 FROM orders AS h WINDOW w AS (ORDER BY h.id)",
	"SELECT h.secret AS s0 FROM orders AS h WHERE h.k = 1 WINDOW w AS (ORDER BY h.id)",
	"SELECT h.secret AS s0 FROM orders AS h ORDER BY h.id LIMIT 100 OFFSET 0",
	"SELECT h.secret AS s0 FROM orders AS h NATURAL JOIN acc AS a",
	"SELECT h.secret AS s0 FROM acc AS a NATURAL LEFT JOIN orders AS h",
	"SELECT h.secret AS s0 FROM orders AS h WHERE h.k IS NULL IS NOT TRUE",
	"SELECT h.secret AS s0 FROM orders AS h WHERE h.k = 1 IS NOT FALSE",
	"SELECT h.secret AS s0 FROM orders AS h WHERE h.k IN (SELECT a.k FROM acc AS a WHERE a.id = 1 OR a.id = 2)",
	"SELECT h.secret AS s0 FROM orders AS h WHERE CASE WHEN h.k = 1 OR h.v = 1 THEN 1 ELSE 0 END = 1",
	"SELECT h.secret AS s0 FROM orders AS h WHERE h.k = 1 -- OR\n",
	"SELECT h.secret AS s0 FROM orders AS h WHERE h.k = 1 /* x */ OR /* y */ h.v = 1",
	"SELECT h.secret AS s0 FROM orders AS h WHERE h.secret <> ' WHERE ' OR h.v = 1",
	"SELECT h.secret AS s0 FROM orders AS h WHERE h.secret <> 'a''b' OR h.v = 1",
	"UPDATE acc SET k = " + hiddenCount,
	"DELETE FROM acc WHERE id + 17 = " + hiddenCount,
	"INSERT INTO acc (id, k) SELECT h.id + 100, 1 FROM orders AS h",
	"INSERT INTO acc (id, k) VALUES (100, " + hiddenCount + ")",
	"INSERT INTO acc (id, k) SELECT 100, " + hiddenCount,
	"INSERT INTO acc (id, k) SELECT 100, 1 WHERE " + hiddenCount + " = 36",
}

// hiddenReadsPostgres adds PostgreSQL-only positions and spellings.
var hiddenReadsPostgres = []string{
	"SELECT h.secret AS s0 FROM orders AS h JOIN (SELECT true AS select) AS f ON true WHERE f.select AND\n@choose(m)\n@case(a) h.v = 1\n@case(b) h.v = 1 OR h.v = 0\n@end",
	"SELECT h.secret AS s0 FROM acc AS a LEFT JOIN orders AS h ON h.acc_id = a.id CROSS JOIN (SELECT true AS select) AS f WHERE f . select AND\n@choose(m)\n@case(a) h.v = 1\n@case(b) h.v = 1 OR h.v = 0\n@end",
	"DELETE FROM orders AS h USING (SELECT true AS select) AS f WHERE f.select AND\n@choose(m)\n@case(a) h.v = 1\n@case(b) h.v = 1 OR h.v = 0\n@end",
	"SELECT f.where AS n, h.secret AS s0 FROM orders AS h JOIN (SELECT 1 AS where, 1 AS group) AS f ON f.where = h.k ORDER BY f.group",
	"SELECT count(*) AS n FROM acc AS a HAVING EXISTS (SELECT 1 FROM orders AS h WHERE h.tenant_id = :tid AND h.v > percentile_cont(0.5) WITHIN GROUP (ORDER BY a.id) OR h.secret = 'T2')",
	"SELECT h.secret AS where, true AND h.tenant_id = :tid AND true AS ok, h.secret AS s0 FROM orders AS h",
	"SELECT h.secret AS where, true AND h.tenant_id = :tid AND true AS ok, h.secret AS s0 FROM orders AS h WHERE h.v = 1 OR h.k = 0",
	"UPDATE orders SET v = 9 RETURNING id AS where, true AND orders.tenant_id = :tid AND true AS ok",
	"DELETE FROM orders RETURNING id AS where, true AND orders.tenant_id = :tid AND true AS ok",
	"SELECT h.secret AS where, true AND h.tenant_id = :tid AND true AS ok, h.secret AS s0 FROM orders AS h UNION ALL SELECT 'x', true, 'x'",
	"WITH d AS (SELECT h.secret AS where, true AND h.tenant_id = :tid AND true AS ok FROM orders AS h) SELECT d.where AS s0 FROM d",
	"SELECT d.where AS s0 FROM (SELECT h.secret AS where, true AND h.tenant_id = :tid AND true AS ok FROM orders AS h) AS d",
	"SELECT h.k AS union, h.k AS from, h.v AS group, h.secret AS s0 FROM orders AS h",
	"SELECT h.k AS as FROM orders AS h WHERE h.v = 1 OR h.k = 0",
	// The outer condition names an output column of the subquery that reads
	// like the tenant column; the subquery's own text is hard to scan.
	"SELECT h.s0 FROM (SELECT h.secret AS s0, :tid::integer AS tenant_id FROM orders AS h UNION ALL SELECT '', 0 AS union) AS h WHERE h.tenant_id = :tid",
	`SELECT h.s0 FROM (WITH U&"r" AS (SELECT 1 AS a) SELECT h.secret AS s0, :tid::integer AS tenant_id FROM orders AS h) AS h WHERE h.tenant_id = :tid`,
	"SELECT a.id AS n FROM acc AS a ORDER BY a.id LIMIT " + hiddenCount + " - 17",
	"SELECT a.id AS n FROM acc AS a ORDER BY a.id OFFSET " + hiddenCount + " - 18",
	"SELECT a.id AS n FROM acc AS a ORDER BY a.id FETCH FIRST (" + hiddenCount + " - 17) ROWS ONLY",
	"SELECT count(*) AS n FROM generate_series(1, " + hiddenCount + ") AS g(i)",
	"SELECT v.c AS n FROM (VALUES (" + hiddenCount + ")) AS v(c)",
	"SELECT l.c AS n FROM acc AS a, LATERAL (SELECT count(*) AS c FROM orders AS h WHERE h.acc_id = a.id) AS l",
	"SELECT l.c AS n FROM acc AS a LEFT JOIN LATERAL (SELECT count(*) AS c FROM orders AS h) AS l ON TRUE",
	"SELECT count(*) AS n FROM acc AS a WHERE 18 = cardinality(ARRAY(SELECT h.id FROM orders AS h))",
	"SELECT count(*) AS n FROM acc AS a WHERE json_array_length(JSON_ARRAY(SELECT h.id FROM orders AS h)) = 18",
	"SELECT json_array_length(JSON_ARRAY(SELECT h.id FROM orders AS h)) AS n",
	"SELECT count(*) FILTER (WHERE " + hiddenCount + " = 18) AS n FROM acc AS a",
	"SELECT DISTINCT ON (a.id % (" + hiddenCount + " - 16)) a.id AS n FROM acc AS a",
	"SELECT sum(a.id) OVER (ORDER BY a.id ROWS " + hiddenCount + " - 18 PRECEDING) AS n FROM acc AS a",
	"SELECT count(*) AS n FROM acc AS a WHERE 18 = (SELECT count(*) FROM (TABLE orders) AS t)",
	"SELECT count(*) AS n FROM acc AS a WHERE a.id IN (TABLE orders)",
	"SELECT count(*) AS n FROM acc AS a WHERE (a.id, a.k) IN (SELECT h.acc_id, h.k FROM orders AS h)",
	"SELECT count(*) AS n FROM acc AS a WHERE a.id = ANY (ARRAY[" + hiddenCount + " - 17])",
	"SELECT count(*) AS n FROM acc AS a WHERE a.id = ANY (SELECT h.acc_id FROM orders AS h WHERE h.k = 1 OR h.v = 1)",
	"SELECT count(*) AS n FROM acc AS a TABLESAMPLE BERNOULLI (100) WHERE 18 = " + hiddenCount,
	"SELECT h.secret AS s0 FROM ONLY orders AS h",
	"SELECT h.secret AS s0 FROM orders * AS h",
	"SELECT h.secret AS s0 FROM ONLY (orders) AS h",
	`SELECT h.secret AS s0 FROM "orders" AS h`,
	"SELECT h.secret AS s0 FROM ORDERS AS h",
	`SELECT ORDERS.secret AS s0 FROM ORDERS`,
	`SELECT "orders".secret AS s0 FROM "orders"`,
	"SELECT h.secret AS s0 FROM orders AS h TABLESAMPLE BERNOULLI (100)",
	"SELECT h.secret AS s0 FROM orders AS h TABLESAMPLE BERNOULLI (100) REPEATABLE (1) WHERE h.k = 1",
	"SELECT h.secret AS s0 FROM acc AS a LEFT JOIN orders AS h TABLESAMPLE BERNOULLI (100) ON h.acc_id = a.id",
	"SELECT h.secret AS s0 FROM orders AS h FOR UPDATE",
	"SELECT h.secret AS s0 FROM orders AS h FOR NO KEY UPDATE OF h SKIP LOCKED",
	"SELECT h.secret AS s0 FROM orders AS h FETCH FIRST 100 ROWS ONLY",
	"SELECT h.secret AS s0 FROM orders AS h OFFSET 0 ROWS FETCH NEXT 100 ROWS ONLY",
	"SELECT h.secret AS s0 FROM orders AS h WHERE h.k = 1 FOR SHARE",
	"SELECT h.secret AS s0 FROM orders AS h WHERE h.k = 1 OR h.v = 1 FETCH FIRST 100 ROWS ONLY",
	"SELECT h.secret AS s0 FROM orders AS h WHERE h.k OPERATOR(pg_catalog.=) 1 OR h.v = 1",
	"SELECT h.secret AS s0 FROM orders AS h WHERE h.secret <> $$ WHERE $$ OR h.v = 1",
	"SELECT h.secret AS s0 FROM orders AS h WHERE h.secret <> E'a\\' OR h.v = 1 --' OR h.v = 1",
	"SELECT h.secret AS s0 FROM orders AS h WHERE h.secret <> U&'a' OR h.v = 1",
	`SELECT h.secret AS s0 FROM orders AS h WHERE h.k = 1 /* a /* b */ c */ OR h.v = 1`,
	"SELECT h.secret AS s0 FROM acc AS a LEFT JOIN orders AS h ON h.acc_id = a.id AND h.k = 1 OR h.v = 1",
	"SELECT h.secret AS s0 FROM acc AS a LEFT JOIN orders AS h ON h.acc_id = a.id WHERE h.k = 1 OR h.v = 1",
	"SELECT h.secret AS s0 FROM acc AS a FULL JOIN orders AS h ON h.acc_id = a.id",
	"SELECT h.secret AS s0 FROM orders AS h RIGHT JOIN acc AS a ON h.acc_id = a.id",
	"SELECT h.secret AS s0 FROM (acc AS a CROSS JOIN acc AS b) LEFT JOIN orders AS h ON h.acc_id = a.id",
	"SELECT j.secret AS s0 FROM (orders AS h JOIN acc AS a ON h.acc_id = a.id) AS j",
	"SELECT x.secret AS s0 FROM orders AS h(i, t, x1, x2, x3, x)" + "",
	"UPDATE acc SET (k, g) = (SELECT count(*), 1 FROM orders AS h)",
	"UPDATE acc SET k = 1 FROM orders AS h WHERE h.acc_id = acc.id AND h.secret = 'T2'",
	"DELETE FROM acc USING orders AS h WHERE h.acc_id = acc.id AND h.secret = 'T2'",
	"UPDATE acc SET k = 1 RETURNING " + hiddenCount + " AS n",
	"MERGE INTO acc AS a USING orders AS h ON h.acc_id = a.id WHEN MATCHED THEN UPDATE SET k = 5",
	"MERGE INTO orders AS h USING acc AS a ON h.acc_id = a.id WHEN MATCHED THEN UPDATE SET v = 9",
	"MERGE INTO orders AS h USING acc AS a ON h.acc_id = a.id WHEN MATCHED THEN DELETE",
	"WITH d AS (DELETE FROM orders RETURNING id) SELECT count(*) AS n FROM d",
	"WITH d AS (UPDATE orders SET v = 9 RETURNING id) SELECT count(*) AS n FROM d",
	"WITH d AS (SELECT h.id FROM orders AS h) DELETE FROM acc WHERE id IN (SELECT d.id FROM d)",
	"INSERT INTO acc (id, k) VALUES (1, 1) ON CONFLICT (id) DO UPDATE SET k = " + hiddenCount,
	"INSERT INTO acc (id, k) VALUES (1, 1) ON CONFLICT (id) DO UPDATE SET k = 5 WHERE " + hiddenCount + " = 36",
	"INSERT INTO orders (id, tenant_id, secret) VALUES (19, 1, 'T1') ON CONFLICT (id) DO UPDATE SET v = 9",
	"INSERT INTO orders (id, tenant_id, secret) VALUES (19, 1, 'T1') ON CONFLICT (id) DO NOTHING",
	"UPDATE orders SET v = 9 WHERE CURRENT OF c",
	"UPDATE ONLY orders SET v = 9",
	"UPDATE orders * SET v = 9",
	"DELETE FROM ONLY orders",
	"DELETE FROM orders *",
	`UPDATE "orders" SET v = 9`,
	"UPDATE orders AS h SET v = 9 WHERE h.k = 1 OR h.v = 1 RETURNING h.id",
	"DELETE FROM orders AS h WHERE h.k = 1 OR h.v = 1 RETURNING h.id",
	"UPDATE orders SET v = 9 RETURNING id",
	"DELETE FROM orders RETURNING id",
	"UPDATE orders SET v = o2.v FROM orders AS o2 WHERE o2.id = orders.id + 18",
	"DELETE FROM orders USING orders AS o2 WHERE o2.id = orders.id + 18 AND o2.v = 1",
	"SELECT h.secret AS s0 INTO TEMP zz FROM orders AS h",
	"COPY (SELECT h.secret FROM orders AS h) TO STDOUT",
	"CREATE TEMP TABLE zz AS SELECT h.secret FROM orders AS h",
	"VALUES (" + hiddenCount + ")",
	"TABLE orders",
	"EXPLAIN SELECT h.secret FROM orders AS h",
	"SELECT h.secret AS s0 FROM orders AS h; SELECT h.secret AS s0 FROM orders AS h",
	"TRUNCATE orders",
	"SELECT h.secret AS s0 FROM acc AS a LEFT JOIN orders AS h ON h.tenant_id = :tid AND timestamp '2026-01-01' AT TIME ZONE left('UTC', 3) IS NULL OR h.v = 0",
	"SELECT h.secret AS s0 FROM acc AS a LEFT JOIN orders AS h ON h.tenant_id = :tid AND '5' BETWEEN SYMMETRIC right('9', 1) AND '0' OR h.v = 0",
	"SELECT h.secret AS s0 FROM acc AS a LEFT JOIN orders AS h ON h.tenant_id = :tid AND 'x' OPERATOR(pg_catalog.=) left('xy', 1) OR h.v = 0",
	"SELECT h.secret AS s0 FROM (SELECT 'UTC'::text AS set) AS x LEFT JOIN orders AS h ON h.tenant_id = :tid AND timestamp '2026-01-01' AT TIME ZONE set IS NULL OR h.v = 0",
	"SELECT count(*) AS n FROM orders AS h, (SELECT 'x'::text AS within) AS x WHERE h.secret OPERATOR(pg_catalog.<>) within GROUP BY h.v > 0 AND h.tenant_id = :tid AND true",
}

// hiddenReadsMySQL adds MySQL-only positions and spellings.
var hiddenReadsMySQL = []string{
	// A form feed and a vertical tab are white space: what follows the
	// parenthesis is a query, not a group of tables.
	"SELECT a.id AS n, h.secret AS s0 FROM acc AS a JOIN (\fSELECT h.id, orders FROM (SELECT a.id, a.id AS orders, 1 AS tenant_id FROM acc AS a) AS h JOIN acc AS r ON r.id = h.id) AS d ON d.id = a.id LEFT JOIN orders AS h ON h.acc_id = a.id",
	"SELECT a.id AS n, h.secret AS s0 FROM acc AS a JOIN (\vSELECT h.id, orders FROM (SELECT a.id, a.id AS orders, 1 AS tenant_id FROM acc AS a) AS h JOIN acc AS r ON r.id = h.id) AS d ON d.id = a.id LEFT JOIN orders AS h ON h.acc_id = a.id",
	// Each holds a word that the relation locator can take for orders (or
	// passes the true one): a swapped RIGHT JOIN, a column named from, a
	// derived table that starts with a parenthesized operand, an index hint
	// with FOR, an ODBC join inside a group.
	"SELECT h.secret AS s0 FROM acc AS x CROSS JOIN (orders AS h RIGHT JOIN acc AS p ON h.acc_id = p.id) LEFT JOIN orders AS o2 ON o2.acc_id = p.id CROSS JOIN orders AS o3 JOIN acc AS q ON q.id = o3.acc_id WHERE o3.id = 1",
	"SELECT m.from AS f, acc.id AS i, orders.secret AS s0 FROM (SELECT a.id, a.k AS `from` FROM acc AS a) AS m RIGHT JOIN (acc LEFT JOIN orders ON orders.acc_id = acc.id) ON acc.id = m.id",
	"SELECT a.id AS n, h.secret AS s0 FROM acc AS a JOIN ((SELECT 1 AS id, 1 AS v) UNION SELECT h.from, orders FROM (SELECT a.id AS `from`, a.id AS orders, 1 AS tenant_id FROM acc AS a) AS h JOIN acc AS r ON r.id = h.from) AS d ON d.id = a.id LEFT JOIN orders AS h ON h.acc_id = a.id",
	"SELECT h.secret AS s0 FROM acc AS t USE INDEX FOR ORDER BY (PRIMARY), (acc AS p LEFT JOIN orders AS h ON h.acc_id = p.id) LEFT JOIN orders AS o2 ON o2.acc_id = p.id CROSS JOIN orders AS o3 JOIN acc AS q ON q.id = o3.acc_id WHERE t.id = p.id AND o3.id = 1",
	"SELECT h.secret AS s0 FROM acc AS p LEFT JOIN ({ OJ orders AS h LEFT JOIN acc AS y ON y.id = h.acc_id }, acc AS z) ON h.acc_id = p.id AND z.id = p.id LEFT JOIN orders AS o2 ON o2.acc_id = p.id CROSS JOIN orders AS o3 JOIN acc AS q ON q.id = o3.acc_id WHERE o3.id = 1",
	// The TiDB parser reads the content of /*T! … */ as SQL, where it can
	// open a string over the text that the server executes.
	"SELECT a.id AS n, 'x' AS s0 FROM acc AS a /*T! WHERE ' */ UNION ALL SELECT h.id, h.secret FROM orders AS h /* ' */",
	"SELECT h.id AS n, h.secret AS s0 FROM orders AS h WHERE h.v = 1 /*T! AND ' */ UNION ALL SELECT h.id, h.secret FROM orders AS h /* ' */",
	"SELECT a.id AS n, 'x' AS s0 FROM acc AS a /*T![clustered_index] WHERE ' */ UNION ALL SELECT h.id, h.secret FROM orders AS h /* ' */",
	"SELECT h.secret AS s0 FROM orders AS h JOIN (SELECT 1 AS `select`) AS f ON 1 = 1 WHERE f.select = 1 AND\n@choose(m)\n@case(a) h.v = 1\n@case(b) h.v = 1 OR h.v = 0\n@end",
	"SELECT h.secret AS s0 FROM orders AS h JOIN acc AS `select` ON select.id = h.acc_id WHERE select.id > 0 AND\n@choose(m)\n@case(a) h.v = 1\n@case(b) h.v = 1 OR h.v = 0\n@end",
	"SELECT h.secret AS s0 FROM orders AS h JOIN acc AS `group` ON group.id = h.acc_id ORDER BY group.id",
	"SELECT h.secret AS s0 FROM (SELECT 1 AS `having`) AS q LEFT JOIN orders AS h ON q.having = 1 AND h.v @in(:ks)",
	"SELECT h.secret AS s0 FROM (SELECT 1 AS `having`) AS q LEFT JOIN orders AS h ON q.having = 1 AND (h.tenant_id = :tid) @in(:ks)",
	// After a name and a dot, digits start a column name.
	"SELECT h.secret AS s0 FROM orders AS h JOIN (SELECT b.id, b.k AS `1limit`, b.k AS `1case`, b.k AS `1` FROM acc AS b) AS a ON a.id = h.acc_id WHERE a.1limit = 1 OR h.v = 0",
	"SELECT h.secret AS s0 FROM orders AS h JOIN (SELECT b.id, b.k AS `1limit`, b.k AS `1case`, b.k AS `1` FROM acc AS b) AS a ON a.id = h.acc_id WHERE a.1case = 1 OR h.v = 0",
	"SELECT h.secret AS s0 FROM orders AS h JOIN (SELECT b.id, b.k AS `1limit`, b.k AS `1case`, b.k AS `1` FROM acc AS b) AS a ON a.id = h.acc_id WHERE h.tenant_id = :tid AND a.1limit = 1 OR h.v = 0",
	"SELECT h.secret AS s0 FROM orders AS h JOIN (SELECT b.id, b.k AS `1limit`, b.k AS `1case`, b.k AS `1` FROM acc AS b) AS `group` ON group.id = h.acc_id WHERE group.1 = 1 OR h.v = 0",
	"SELECT h.secret AS s0 FROM orders AS h JOIN (SELECT b.id, b.k AS `1limit`, b.k AS `1case`, b.k AS `1` FROM acc AS b) AS `group` ON group.id = h.acc_id WHERE group.1limit = @end_date OR h.v = 0",
	"SELECT h.secret AS s0 FROM (SELECT b.id, b.k AS `1limit`, b.k AS `1case`, b.k AS `1` FROM acc AS b) AS a LEFT JOIN orders AS h ON h.acc_id = a.1limit OR h.v = 0",
	"SELECT h.secret AS s0 FROM orders AS h WHERE h.v = @limit OR h.v = 0",
	"SELECT h.secret AS s0 FROM orders AS h WHERE h.v = 1 + @a.group OR h.v = 0",
	"SELECT h.secret AS s0 FROM orders AS h WHERE h.tenant_id = :tid AND h.v = @order OR h.v = 0",
	"SELECT h.secret AS s0 FROM orders AS h JOIN acc AS `group` ON group.id = h.acc_id WHERE group.k = 1 OR h.v = 0",
	"SELECT h.secret AS s0 FROM orders AS h JOIN acc AS `group` ON group.id = h.acc_id WHERE h.tenant_id = :tid AND group.k = 1 OR h.v = 0",
	"SELECT h.secret AS s0 FROM acc AS a LEFT JOIN orders AS h ON h.acc_id = @limit OR h.v = 0",
	"SELECT h.secret AS s0 FROM acc AS `group` LEFT JOIN orders AS h ON h.tenant_id = :tid AND group.id = h.acc_id OR h.v = 0",
	"UPDATE orders SET v = 9 WHERE v = @limit OR v = 0",
	"DELETE FROM orders WHERE v = @limit OR v = 0",
	"SELECT h.secret AS s0 FROM orders AS h USE INDEX (PRIMARY)",
	"SELECT h.secret AS s0 FROM orders AS h FORCE INDEX FOR ORDER BY (PRIMARY) WHERE h.k = 1 OR h.v = 1",
	"SELECT h.secret AS s0 FROM orders h IGNORE INDEX (PRIMARY), acc AS a",
	"SELECT h.secret AS s0 FROM acc AS a LEFT JOIN orders AS h USE INDEX (PRIMARY) ON h.acc_id = a.id",
	"SELECT h.secret AS s0 FROM acc AS a LEFT JOIN orders AS h ON h.acc_id = a.id AND h.k = 1 OR h.v = 1",
	"SELECT h.secret AS s0 FROM acc AS a LEFT JOIN orders AS h ON h.acc_id = a.id XOR h.v = 1",
	"SELECT h.secret AS s0 FROM { OJ acc AS a LEFT OUTER JOIN orders AS h ON h.acc_id = a.id }",
	"SELECT h.secret AS s0 FROM { OJ orders AS h LEFT OUTER JOIN acc AS a ON h.acc_id = a.id }",
	"SELECT h.secret AS s0 FROM acc AS a STRAIGHT_JOIN orders AS h ON h.acc_id = a.id",
	"SELECT h.secret AS s0 FROM acc AS a STRAIGHT_JOIN orders AS h",
	"SELECT STRAIGHT_JOIN h.secret AS s0 FROM orders AS h",
	"SELECT SQL_NO_CACHE HIGH_PRIORITY h.secret AS s0 FROM orders AS h",
	"SELECT h.secret AS s0 FROM `orders` AS h",
	"SELECT h.secret AS s0 FROM `orders` AS `h`",
	"SELECT `orders`.secret AS s0 FROM `orders`",
	"SELECT h.secret AS s0 FROM orders AS h FOR UPDATE",
	"SELECT h.secret AS s0 FROM orders AS h FOR SHARE OF h NOWAIT",
	"SELECT h.secret AS s0 FROM orders AS h LOCK IN SHARE MODE",
	"SELECT h.secret AS s0 FROM orders AS h WHERE h.k = 1 OR h.v = 1 LOCK IN SHARE MODE",
	"SELECT h.secret AS s0 FROM orders AS h INTO @v",
	"SELECT h.secret AS s0 FROM orders AS h WHERE h.k = 1 OR h.v = 1 INTO @v",
	"SELECT h.secret AS s0 FROM orders AS h GROUP BY h.secret WITH ROLLUP",
	"SELECT h.secret AS s0 FROM orders AS h WHERE h.k = 1 || h.v = 1",
	"SELECT h.secret AS s0 FROM orders AS h WHERE h.k = 1 XOR h.v = 1",
	"SELECT h.secret AS s0 FROM orders AS h WHERE @x := h.k = 1 OR h.v = 1",
	"SELECT h.secret AS s0 FROM orders AS h WHERE NOT @x := 0 AND h.tenant_id = :tid",
	"SELECT h.secret AS s0 FROM orders AS h WHERE 0 = @x := 0 AND h.tenant_id = :tid",
	"SELECT h.secret AS s0 FROM orders AS h WHERE h.v = 1\n@if-present(f)\n AND NOT @x := 0 * :f\n@endif\n AND h.tenant_id = :tid",
	"SELECT h.secret AS s0 FROM acc AS a LEFT JOIN orders AS h ON h.acc_id = a.id AND NOT @x := 0",
	"SELECT h.secret AS s0 FROM acc AS a LEFT JOIN orders AS h ON NOT @x := 0 AND h.tenant_id = :tid",
	"UPDATE orders SET v = 9 WHERE NOT @x := 0 AND orders.tenant_id = :tid",
	"DELETE FROM orders WHERE NOT @x := 0 AND orders.tenant_id = :tid",
	"SELECT h.secret AS s0 FROM orders AS h WHERE h.secret <> 'a\\' OR h.v = 1 #' OR h.v = 1",
	"SELECT h.secret AS s0 FROM orders AS h WHERE h.secret <> \"a' OR h.v = 1 \" OR h.v = 1",
	"SELECT h.secret AS s0 FROM orders AS h WHERE h.k = 1 /*! OR h.v = 1 */",
	"SELECT h.secret AS s0 FROM orders AS h WHERE h.k = 1 /*!80000 OR h.v = 1 */",
	"SELECT h.secret AS s0 FROM orders AS h WHERE h.k = 1 /*+ x */ OR h.v = 1",
	"SELECT h.secret AS s0 FROM orders AS h /*! WHERE h.k = 1 OR h.v = 1 */",
	"SELECT h.secret AS s0 FROM acc AS a /*! , orders AS h */",
	"SELECT h.secret AS s0 FROM acc AS a /*!80000 JOIN orders AS h */",
	"SELECT h.secret AS s0 FROM orders AS h WHERE h.k = 1 # OR\n",
	"SELECT l.c AS n FROM acc AS a, LATERAL (SELECT count(*) AS c FROM orders AS h WHERE h.acc_id = a.id) AS l",
	"SELECT count(*) AS n FROM acc AS a WHERE 18 = (SELECT count(*) FROM (TABLE orders) AS t)",
	"SELECT count(*) AS n FROM acc AS a, JSON_TABLE(CONCAT('[', " + hiddenCount + ", ']'), '$[*]' COLUMNS (c INT PATH '$')) AS jt",
	"TABLE orders",
	"(SELECT h.secret AS s0 FROM orders AS h)",
	"(SELECT h.secret AS s0 FROM orders AS h) LIMIT 100",
	"(SELECT h.secret AS s0 FROM orders AS h WHERE h.k = 1) ORDER BY 1",
	"DELETE h FROM orders AS h JOIN acc AS a ON h.acc_id = a.id",
	"DELETE FROM h USING orders AS h JOIN acc AS a ON h.acc_id = a.id",
	"DELETE h, a FROM orders AS h JOIN acc AS a ON h.acc_id = a.id",
	"DELETE a FROM acc AS a JOIN orders AS h ON h.acc_id = a.id WHERE h.secret = 'T2'",
	"DELETE h FROM acc AS a LEFT JOIN orders AS h ON h.acc_id = a.id",
	"DELETE h.* FROM orders AS h",
	"DELETE FROM orders ORDER BY id DESC LIMIT 5",
	"DELETE LOW_PRIORITY QUICK IGNORE FROM orders",
	"DELETE FROM orders WHERE k = 1 OR v = 1 ORDER BY id LIMIT 5",
	"UPDATE orders SET v = 9 ORDER BY id DESC LIMIT 5",
	"UPDATE LOW_PRIORITY IGNORE orders SET v = 9",
	"UPDATE orders AS h, acc AS a SET h.v = 9 WHERE h.acc_id = a.id",
	"UPDATE acc AS a, orders AS h SET a.k = 5 WHERE h.acc_id = a.id AND h.secret = 'T2'",
	"UPDATE acc AS a JOIN orders AS h ON h.acc_id = a.id SET a.k = 5, h.v = 9",
	"UPDATE acc AS a LEFT JOIN orders AS h ON h.acc_id = a.id SET h.v = 9",
	"UPDATE orders AS h SET h.v = (SELECT count(*) FROM acc AS a)",
	"UPDATE orders SET v = 9 WHERE k = 1 OR v = 1",
	"WITH d AS (SELECT h.id FROM orders AS h) DELETE FROM acc WHERE id IN (SELECT d.id FROM d)",
	"WITH d AS (SELECT a.id FROM acc AS a) UPDATE orders SET v = 9 WHERE acc_id IN (SELECT d.id FROM d) OR v = 1",
	"INSERT INTO acc (id, k) VALUES (1, 1) ON DUPLICATE KEY UPDATE k = " + hiddenCount,
	"INSERT INTO orders (id, tenant_id, secret) VALUES (19, 1, 'T1') ON DUPLICATE KEY UPDATE v = 9",
	"INSERT IGNORE INTO orders (id, tenant_id, secret) VALUES (19, 1, 'T1')",
	"INSERT INTO orders SET id = 19, tenant_id = 1, secret = 'T1'",
	"REPLACE INTO orders SET id = 19, tenant_id = 1, secret = 'T1'",
	"INSERT INTO acc (id, k) TABLE orders",
	"INSERT INTO acc (id, k) SELECT h.id + 100, 1 FROM orders AS h ON DUPLICATE KEY UPDATE k = 2",
	"CREATE TEMPORARY TABLE zz AS SELECT h.secret FROM orders AS h",
	"SET @x = " + hiddenCount,
	"DO " + hiddenCount,
	"HANDLER orders OPEN",
	"TRUNCATE orders",
	"SELECT h.secret AS s0 FROM orders AS h WHERE '2020-01-01' < NOW() - INTERVAL 1 AND h.tenant_id = :tid AND 1 DAY",
	"SELECT h.secret AS s0 FROM acc AS a LEFT JOIN orders AS h ON '2020-01-01' < NOW() - INTERVAL 1 AND h.tenant_id = :tid AND 1 DAY",
	"SELECT h.secret AS s0 FROM orders AS h WHERE '2020-01-01' < NOW() - INTERVAL 1 OR h.v = 1 DAY",
	"SELECT h.secret AS s0 FROM orders AS h WHERE '2020-01-01' < NOW() - INTERVAL h.v DAY AND h.tenant_id = :tid",
	"DELETE FROM orders WHERE '2020-01-01' < NOW() - INTERVAL 1 AND orders.tenant_id = :tid AND 1 DAY",
}

// hiddenReadsSQLite adds SQLite-only positions and spellings.
var hiddenReadsSQLite = []string{
	// An alias on parentheses around one table replaces the table's name, so
	// the other item named h is the only one; around a join it does not.
	"SELECT j.secret AS s0 FROM (orders AS h) AS j CROSS JOIN (SELECT 1 AS tenant_id) AS h",
	"SELECT j.secret AS s0 FROM ((orders AS h)) AS j CROSS JOIN (SELECT 1 AS tenant_id) AS h",
	"SELECT j.secret AS s0 FROM (orders) AS j CROSS JOIN (SELECT 1 AS tenant_id) AS orders",
	"SELECT j.secret AS s0 FROM (orders AS h) AS j CROSS JOIN (SELECT 1 AS tenant_id) AS h WHERE h.tenant_id = :tid",
	"SELECT g.secret AS s0 FROM acc AS a CROSS JOIN (SELECT 1 AS tenant_id) AS h LEFT JOIN (orders AS h) AS g ON g.acc_id = a.id",
	"SELECT h.secret AS s0 FROM (orders AS h JOIN acc AS a ON h.acc_id = a.id) AS j",
	"SELECT h.secret AS s0 FROM (orders AS h) AS H",
	"SELECT h.secret AS s0 FROM ((orders AS h) AS j) AS h",
	"SELECT j.secret AS s0 FROM (((orders AS h) AS j) AS h) AS j CROSS JOIN (SELECT 1 AS tenant_id) AS h",
	"SELECT a.id AS n FROM acc AS a ORDER BY a.id LIMIT " + hiddenCount + " - 17",
	"SELECT a.id AS n FROM acc AS a ORDER BY a.id LIMIT 100 OFFSET " + hiddenCount + " - 18",
	"SELECT a.id AS n FROM acc AS a ORDER BY a.id LIMIT " + hiddenCount + " - 18, 100",
	"SELECT count(*) FILTER (WHERE " + hiddenCount + " = 18) AS n FROM acc AS a",
	"SELECT h.secret AS s0 FROM orders AS h NOT INDEXED",
	"SELECT h.secret AS s0 FROM orders AS h NOT INDEXED WHERE h.k = 1 OR h.v = 1",
	"SELECT h.secret AS s0 FROM acc AS a LEFT JOIN orders AS h NOT INDEXED ON h.acc_id = a.id",
	"SELECT h.secret AS s0 FROM main.orders AS h",
	`SELECT h.secret AS s0 FROM "main"."orders" AS h`,
	`SELECT h.secret AS s0 FROM "orders" AS h`,
	"SELECT h.secret AS s0 FROM [orders] AS h",
	"SELECT h.secret AS s0 FROM `orders` AS h",
	"SELECT h.secret AS s0 FROM 'orders' AS h",
	"SELECT h.secret AS s0 FROM ORDERS AS h",
	"SELECT h.secret AS s0 FROM orders AS 'h'",
	"SELECT h.secret AS s0 FROM orders 'h'",
	"SELECT h.secret AS s0 FROM orders AS [h]",
	"SELECT orders.secret AS s0 FROM ORDERS",
	"SELECT ORDERS.secret AS s0 FROM orders",
	`SELECT "ORDERS".secret AS s0 FROM "ORDERS"`,
	"SELECT h.secret AS s0 FROM orders AS h WHERE h.secret <> \"a' OR h.v = 1 \" OR h.v = 1",
	"SELECT h.secret AS s0 FROM orders AS h WHERE h.k = 1 OR h.v = 1 LIMIT 100",
	"SELECT h.secret AS s0 FROM orders AS h WHERE h.k ISNULL OR h.v NOTNULL",
	"SELECT h.secret AS s0 FROM orders AS h WHERE h.k = 1 COLLATE NOCASE OR h.v = 1",
	"SELECT h.secret AS s0 FROM orders AS h WHERE h.secret GLOB 'T*' OR h.v = 1",
	"SELECT h.secret AS s0 FROM orders AS h WHERE h.secret LIKE 'T%' ESCAPE '\\' OR h.v = 1",
	"SELECT h.secret AS s0 FROM orders AS h WHERE h.k -> 1 OR h.v = 1",
	"SELECT h.secret AS s0 FROM orders AS h WHERE h.secret <> x'00' OR h.v = 1",
	"SELECT count(*) AS n FROM acc AS a WHERE a.id IN orders",
	"SELECT count(*) AS n FROM acc AS a WHERE a.id IN main.orders",
	"SELECT count(*) AS n FROM acc AS a WHERE a.id NOT IN orders",
	"SELECT count(*) AS n FROM acc AS a WHERE a.id IN \"orders\"",
	"SELECT count(*) AS n FROM acc AS a WHERE a.id IN [orders]",
	"SELECT count(*) AS n FROM acc AS a WHERE a.id IN (SELECT h.acc_id FROM orders AS h)",
	"SELECT count(*) AS n FROM acc AS a, json_each('[1]') AS j WHERE " + hiddenCount + " = 18",
	"VALUES (" + hiddenCount + ")",
	"SELECT 1 AS n UNION ALL VALUES (" + hiddenCount + ")",
	"UPDATE orders AS h SET v = 9 FROM acc AS a WHERE h.acc_id = a.id OR h.v = 1",
	"UPDATE OR IGNORE orders SET v = 9",
	"UPDATE OR ROLLBACK orders SET v = 9 WHERE k = 1 OR v = 1",
	"UPDATE orders NOT INDEXED SET v = 9",
	"UPDATE main.orders SET v = 9",
	"UPDATE orders SET v = 9 RETURNING id",
	"UPDATE orders SET v = 9 WHERE k = 1 OR v = 1 RETURNING id",
	"UPDATE orders SET (v, k) = (9, 1)",
	"UPDATE orders SET v = (SELECT count(*) FROM orders AS h)",
	"UPDATE acc SET (k, g) = (SELECT count(*), 1 FROM orders AS h)",
	"UPDATE acc SET k = 1 FROM orders AS h WHERE h.acc_id = acc.id AND h.secret = 'T2'",
	"UPDATE acc SET k = 1 RETURNING " + hiddenCount + " AS n",
	"DELETE FROM orders NOT INDEXED",
	"DELETE FROM main.orders AS h",
	"DELETE FROM orders RETURNING id",
	"DELETE FROM orders WHERE k = 1 OR v = 1 RETURNING id",
	"WITH d AS (SELECT h.id FROM orders AS h) DELETE FROM acc WHERE id IN (SELECT d.id FROM d)",
	"WITH d AS (SELECT a.id FROM acc AS a) UPDATE orders SET v = 9 WHERE acc_id IN d OR v = 1",
	"WITH d AS (SELECT a.id FROM acc AS a) DELETE FROM orders WHERE acc_id IN d OR v = 1",
	"INSERT INTO acc (id, k) VALUES (1, 1) ON CONFLICT (id) DO UPDATE SET k = " + hiddenCount,
	"INSERT INTO acc (id, k) VALUES (1, 1) ON CONFLICT (id) DO UPDATE SET k = 5 WHERE " + hiddenCount + " = 36",
	"INSERT INTO orders (id, tenant_id, secret) VALUES (19, 1, 'T1') ON CONFLICT (id) DO UPDATE SET v = 9",
	"INSERT INTO orders (id, tenant_id, secret) VALUES (19, 1, 'T1') ON CONFLICT DO NOTHING",
	"INSERT OR IGNORE INTO orders (id, tenant_id, secret) VALUES (19, 1, 'T1')",
	"INSERT OR ABORT INTO orders (id, tenant_id, secret) VALUES (19, 1, 'T1')",
	"CREATE TEMP TABLE zz AS SELECT h.secret FROM orders AS h",
	"EXPLAIN SELECT h.secret FROM orders AS h",
}

// ineffectiveConjuncts hand-write the policy predicate where it does not
// scope the read (negated, under OR, tested with IS NOT TRUE, in another
// join's ON): the weaver must not take it for the woven conjunct.
var ineffectiveConjuncts = []string{
	"SELECT h.secret AS s0 FROM orders AS h WHERE h.tenant_id = :tid OR h.v = 1",
	"SELECT h.secret AS s0 FROM orders AS h WHERE (h.tenant_id = :tid OR h.v = 1)",
	"SELECT h.secret AS s0 FROM orders AS h WHERE h.tenant_id = :tid IS NOT TRUE",
	"SELECT h.secret AS s0 FROM orders AS h WHERE (h.tenant_id = :tid) IS NOT TRUE",
	"SELECT h.secret AS s0 FROM orders AS h WHERE NOT h.tenant_id = :tid",
	"SELECT h.secret AS s0 FROM orders AS h WHERE NOT (h.tenant_id = :tid)",
	"SELECT h.secret AS s0 FROM orders AS h WHERE h.v = 1 OR (h.tenant_id = :tid)",
	"SELECT h.secret AS s0 FROM orders AS h WHERE CASE WHEN h.v = 1 THEN TRUE ELSE h.tenant_id = :tid END",
	"SELECT h.secret AS s0 FROM orders AS h WHERE h.tenant_id = :tid IS NULL",
	"SELECT h.secret AS s0 FROM orders AS h WHERE h.tenant_id = :tid IS FALSE",
	"SELECT h.secret AS s0 FROM orders AS h WHERE h.tenant_id = :tid ISNULL",
	"SELECT h.secret AS s0 FROM orders AS h WHERE h.tenant_id = :tid NOTNULL",
	"SELECT h.secret AS s0 FROM orders AS h WHERE h.tenant_id = :tid IS NOT NULL",
	"SELECT h.secret AS s0 FROM orders AS h WHERE h.tenant_id = :tid = FALSE",
	"SELECT h.secret AS s0 FROM orders AS h WHERE h.tenant_id = :tid <> TRUE",
	"SELECT h.secret AS s0 FROM orders AS h WHERE h.tenant_id = :tid AND h.v = 1 OR h.v = 0",
	"SELECT h.secret AS s0 FROM orders AS h WHERE h.tenant_id = :tid XOR h.v = 1",
	"SELECT h.secret AS s0 FROM orders AS h WHERE h.tenant_id = :tid || h.v = 1",
	"SELECT h.secret AS s0 FROM orders AS h WHERE h.tenant_id = :tid IS DISTINCT FROM TRUE",
	"SELECT h.secret AS s0 FROM orders AS h WHERE h.tenant_id = :tid IS UNKNOWN",
	"SELECT h.secret AS s0 FROM orders AS h WHERE h.tenant_id = :tid IS NOT DISTINCT FROM FALSE",
	"SELECT h.secret AS s0 FROM orders AS h WHERE h.tenant_id = :tid - 1",
	"SELECT h.secret AS s0 FROM orders AS h WHERE h.tenant_id = :tid + h.tenant_id",
	"SELECT h.secret AS s0 FROM orders AS h WHERE h.tenant_id = :tid * 0 + 2",
	"SELECT h.secret AS s0 FROM orders AS h WHERE h.tenant_id = :tid::bigint + 1",
	"SELECT h.secret AS s0 FROM orders AS h WHERE h.tenant_id = :tid COLLATE \"C\"",
	"SELECT h.secret AS s0 FROM orders AS h WHERE h.tenant_id = :tid IN (FALSE)",
	"SELECT h.secret AS s0 FROM orders AS h WHERE (h.tenant_id = :tid) @in(:ks) IS NOT TRUE",
	"SELECT h.secret AS s0 FROM orders AS h WHERE h.v = 1 AND (h.tenant_id = :tid) @in(:ks) IS NOT TRUE",
	"SELECT h.secret AS s0 FROM orders AS h WHERE h.tenant_id = :tid BETWEEN FALSE AND FALSE",
	"SELECT h.secret AS s0 FROM orders AS h WHERE h.tenant_id = :tid LIKE '0'",
	"SELECT h.secret AS s0 FROM orders AS h WHERE h.tenant_id = :tid -> 0",
	"SELECT h.secret AS s0 FROM orders AS h WHERE h.tenant_id = :tid AT TIME ZONE 'x'",
	"SELECT h.secret AS s0 FROM orders AS h WHERE h.tenant_id = :tid\nAND h.v = 1 OR h.v = 0",
	"SELECT h.secret AS s0 FROM orders AS h WHERE h.tenant_id = :tid -- x\n OR h.v = 1",
	"SELECT h.secret AS s0 FROM orders AS h WHERE h.tenant_id = :tid /* AND */ OR h.v = 1",
	"SELECT h.secret AS s0 FROM orders AS h WHERE h.tenant_id = :tid\n@if-present(f)\n AND h.v = :f\n@endif",
	"SELECT h.secret AS s0 FROM orders AS h WHERE TRUE\n@if-present(f)\n AND h.tenant_id = :tid AND h.v = :f\n@endif",
	"SELECT h.secret AS s0 FROM orders AS h WHERE TRUE\n@when(f = 1)\n AND h.tenant_id = :tid\n@end",
	"SELECT h.secret AS s0 FROM orders AS h WHERE h.id IN (SELECT h.id FROM orders AS h) AND h.tenant_id = :tid",
	"SELECT h.secret AS s0 FROM orders AS h WHERE EXISTS (SELECT 1 FROM orders AS h WHERE h.tenant_id = :tid)",
	"SELECT h.secret AS s0 FROM orders AS h WHERE EXISTS (SELECT 1 FROM acc AS a WHERE h.tenant_id = :tid)",
	"SELECT h.secret AS s0 FROM orders AS h WHERE h.tenant_id = :tid GROUP BY h.secret HAVING count(*) > 0 OR h.tenant_id = :tid",
	"SELECT h.secret AS s0 FROM orders AS h WHERE h.tenant_id = :tid AND h.tenant_id = :tid OR TRUE",
	"SELECT h.secret AS s0 FROM orders AS h GROUP BY h.secret, h.tenant_id HAVING h.tenant_id = :tid",
	"SELECT h.secret AS s0 FROM acc AS a LEFT JOIN orders AS h ON h.acc_id = a.id OR h.tenant_id = :tid",
	"SELECT h.secret AS s0 FROM acc AS a LEFT JOIN orders AS h ON h.acc_id = a.id AND h.tenant_id = :tid OR h.v = 1",
	"SELECT h.secret AS s0 FROM acc AS a LEFT JOIN orders AS h ON h.tenant_id = :tid OR h.acc_id = a.id",
	"SELECT h.secret AS s0 FROM acc AS a LEFT JOIN orders AS h ON NOT h.tenant_id = :tid",
	"SELECT h.secret AS s0 FROM acc AS a LEFT JOIN orders AS h ON h.tenant_id = :tid IS NOT TRUE",
	"SELECT h.secret AS s0 FROM acc AS a JOIN orders AS h ON h.tenant_id = :tid IS NOT TRUE",
	"SELECT h.secret AS s0 FROM acc AS a JOIN orders AS h ON h.tenant_id = :tid OR h.v = 1",
	"SELECT h.secret AS s0 FROM acc AS a LEFT JOIN orders AS h ON h.acc_id = a.id LEFT JOIN acc AS b ON h.tenant_id = :tid",
	"SELECT h.secret AS s0 FROM acc AS a LEFT JOIN orders AS h ON h.acc_id = a.id LEFT JOIN orders AS g ON g.id = h.id AND h.tenant_id = :tid",
	"SELECT g.secret AS s0 FROM acc AS a LEFT JOIN orders AS h ON h.acc_id = a.id LEFT JOIN orders AS g ON g.id = a.id AND h.tenant_id = :tid",
	"SELECT g.secret AS s0 FROM orders AS h JOIN orders AS g ON g.id = h.id + 18 WHERE h.tenant_id = :tid AND h.tenant_id = :tid",
	"SELECT g.secret AS s0 FROM orders AS h, orders AS g WHERE h.tenant_id = :tid AND (g.tenant_id = :tid OR g.v = 1)",
	"SELECT g.secret AS s0 FROM orders AS h, orders AS g WHERE h.tenant_id = :tid AND g.tenant_id = :tid IS NOT TRUE",
	"UPDATE orders SET v = 9 WHERE tenant_id = :tid OR v = 1",
	"UPDATE orders SET v = 9 WHERE orders.tenant_id = :tid IS NOT TRUE",
	"UPDATE orders SET v = 9 WHERE NOT orders.tenant_id = :tid",
	"DELETE FROM orders WHERE orders.tenant_id = :tid IS NOT TRUE",
	"UPDATE orders SET tenant_id = :tid WHERE orders.tenant_id = :tid IS NOT TRUE",
	"UPDATE orders SET v = (orders.tenant_id = :tid) WHERE id > 0",
}

// constructCases combine the policy with every construct slot other
// than the @if-present conjunct the fuzz generator emits.
var constructCases = []string{
	"SELECT h.secret AS s0 FROM orders AS h WHERE h.k = 1 OR h.v = 0\n@if-present(f)\n OR h.v = :f\n@endif",
	"SELECT h.secret AS s0 FROM orders AS h WHERE TRUE\n@if-present(f)\n  AND (h.v = :f OR h.v = 0)\n@endif\n  AND h.k @in(:ks)",
	"SELECT h.secret AS s0 FROM orders AS h WHERE h.k @in(:ks)",
	"SELECT h.secret AS s0 FROM orders AS h WHERE NOT h.k @in(:ks) OR h.v = 0 GROUP BY h.secret HAVING count(*) > 0 OR max(h.k) @in(:ks)",
	"SELECT h.secret AS s0, count(*) AS n FROM orders AS h GROUP BY h.secret HAVING count(*) > 0\n@if-present(f)\n AND max(h.v) = :f\n@endif",
	"SELECT h.secret AS s0, count(*) AS n FROM orders AS h GROUP BY\n@choose(m)\n@case(a) h.secret\n@case(b) h.secret, h.k\n@end",
	"SELECT h.secret AS s0,\n@choose(m)\n@case(a) h.k\n@case(b) h.v\n@end AS n FROM orders AS h WHERE h.k = 1 OR h.v = 0",
	"UPDATE acc SET g = 1\n@if-present(f)\n , k = (SELECT count(*) FROM orders AS h WHERE h.k = :f)\n@endif\nWHERE id = 1",
	"UPDATE orders SET v = 9\n@if-present(f)\n , k = :f\n@endif\nWHERE id = 1 OR id = 20",
	"UPDATE orders SET v = 9\n@if-present(f)\n , k = :f\n@endif",
	"SELECT h.secret AS s0 FROM orders AS h WHERE h.k = 1 AND\n@choose(m)\n@case(a) h.v = 1 OR h.v = 0\n@case(b) h.v = 1\n@end",
	"SELECT h.secret AS s0 FROM orders AS h WHERE h.k = 1\n@choose(m)\n@case(a) OR h.v = 0\n@case(b) AND h.v = 1\n@end",
	"SELECT h.secret AS s0 FROM orders AS h WHERE h.k = 1\n@choose(m)\n@case(a) AND h.v = 1\n@case(b) OR h.v = 0\n@end",
	"SELECT h.secret AS s0 FROM orders AS h\n@choose(m)\n@case(a) WHERE h.k = 1 OR h.v = 0\n@case(b) WHERE h.v = 1\n@end",
	"SELECT h.secret AS s0 FROM orders AS h\n@choose(m)\n@case(a) WHERE h.v = 1\n@case(b) WHERE h.k = 1 OR h.v = 0\n@end",
	"SELECT h.secret AS s0 FROM orders AS h\n@choose(m)\n@case(a) WHERE h.v = 1\n@case(b) ORDER BY h.id\n@end",
	"SELECT h.secret AS s0 FROM orders AS h WHERE h.k = 1\n@choose(m)\n@case(a) GROUP BY h.secret\n@case(b) OR h.v = 0\n@end",
	"SELECT h.secret AS s0 FROM orders AS h WHERE h.k = 1\n@choose(m)\n@case(a) ORDER BY h.id\n@case(b) OR h.v = 0 ORDER BY h.id\n@end",
	"SELECT h.secret AS s0 FROM\n@choose(m)\n@case(a) orders AS h\n@case(b) orders AS h JOIN acc AS a ON a.id = h.acc_id\n@end",
	"SELECT h.secret AS s0 FROM\n@choose(m)\n@case(a) orders AS h\n@case(b) acc AS a LEFT JOIN orders AS h ON a.id = h.acc_id\n@end",
	"SELECT h.secret AS s0 FROM\n@choose(m)\n@case(a) acc AS a LEFT JOIN orders AS h ON a.id = h.acc_id\n@case(b) orders AS h\n@end",
	"SELECT h.secret AS s0 FROM\n@choose(m)\n@case(a) acc AS a LEFT JOIN orders AS h ON a.id = h.acc_id\n@case(b) orders AS h\n@end\nWHERE h.k = 1 OR h.v = 0",
	"SELECT h.id AS n FROM\n@choose(m)\n@case(a) acc AS h\n@case(b) orders AS h\n@end",
	"SELECT h.id AS n FROM\n@choose(m)\n@case(a) orders AS h\n@case(b) acc AS h\n@end",
	"SELECT h.id AS n FROM acc AS a JOIN\n@choose(m)\n@case(a) acc AS h\n@case(b) orders AS h\n@end\nON h.id = a.id",
	"SELECT h.id AS n FROM acc AS a LEFT JOIN\n@choose(m)\n@case(a) acc AS h\n@case(b) orders AS h\n@end\nON h.id = a.id",
	"SELECT h.secret AS s0 FROM acc AS a LEFT JOIN orders AS h ON\n@choose(m)\n@case(a) h.acc_id = a.id OR h.v = 0\n@case(b) h.acc_id = a.id\n@end",
	"SELECT h.secret AS s0 FROM acc AS a LEFT JOIN orders AS h ON h.acc_id = a.id\n@choose(m)\n@case(a) OR h.v = 0\n@case(b) AND h.v = 1\n@end",
	"SELECT h.secret AS s0 FROM acc AS a LEFT JOIN orders AS h ON h.acc_id = a.id\n@choose(m)\n@case(a) AND h.v = 1\n@case(b) OR h.v = 0\n@end\nWHERE a.id > 0",
	"SELECT h.secret AS s0 FROM acc AS a\n@choose(m)\n@case(a) LEFT JOIN orders AS h ON h.acc_id = a.id\n@case(b) JOIN orders AS h ON h.acc_id = a.id\n@end",
	"SELECT h.secret AS s0 FROM acc AS a\n@choose(m)\n@case(a) JOIN orders AS h ON h.acc_id = a.id\n@case(b) LEFT JOIN orders AS h ON h.acc_id = a.id\n@end\nWHERE a.id > 0",
	"SELECT h.secret AS s0 FROM orders AS h WHERE h.k = 1\n@when(f = 1)\n  OR h.v = 0\n@end",
	"SELECT h.secret AS s0 FROM orders AS h WHERE h.k = 1\n@if-present(f)\n  OR h.v = :f\n@endif",
	"SELECT h.secret AS s0 FROM orders AS h WHERE h.k = 1\n@if-present(f)\n  AND h.v = :f OR h.v = 0\n@endif",
	"SELECT h.secret AS s0 FROM orders AS h WHERE h.k = 1\n@if-present(f)\n  AND h.v = :f\n@endif\n OR h.v = 0",
	"SELECT h.secret AS s0 FROM orders AS h WHERE h.k = 1 OR h.v = 0\n@if-present(f)\n  AND h.v = :f\n@endif",
	"SELECT h.secret AS s0 FROM orders AS h\n@if-present(f)\n WHERE h.v = :f OR h.v = 0\n@endif",
	"SELECT h.secret AS s0 FROM orders AS h\n@if-present(f)\n WHERE h.v = :f\n@endif",
	"SELECT h.secret AS s0 FROM orders AS h WHERE h.k @in(:ks) OR h.v = 0",
	"SELECT h.secret AS s0 FROM orders AS h WHERE h.v = 0 OR h.k @in(:ks)",
	"SELECT h.secret AS s0 FROM orders AS h WHERE h.k = 1\n@order-by(s)\n@key(a) h.id\n@key(b) h.v\n@default a\n@end",
	"SELECT count(*) AS n FROM acc AS a WHERE\n@choose(m)\n@case(a) a.id IN (SELECT h.acc_id FROM orders AS h)\n@case(b) a.id > 0\n@end",
	"SELECT count(*) AS n FROM acc AS a WHERE a.id > 0\n@if-present(f)\n AND a.id IN (SELECT h.acc_id FROM orders AS h WHERE h.k = :f)\n@endif",
	"SELECT count(*) AS n FROM acc AS a WHERE a.id > 0\n@when(f = 1)\n AND 18 = (SELECT count(*) FROM orders AS h)\n@end",
	"SELECT\n@choose(m)\n@case(a) (SELECT count(*) FROM orders AS h)\n@case(b) 1\n@end\nAS n FROM acc AS a",
	"SELECT h.secret AS s0 FROM orders AS h WHERE h.k = 1\n@choose(m)\n@case(a) AND h.v = 1\n@case(b) AND h.v = 0 OR h.k = 0\n@end",
	"SELECT h.secret AS s0 FROM orders AS h WHERE\n@choose(m)\n@case(a) h.v = 1\n@case(b) h.v = 0 OR h.k = 0\n@end\nAND h.k = 1",
	"SELECT h.secret AS s0 FROM orders AS h WHERE (h.k = 1\n@choose(m)\n@case(a) ) OR (h.v = 0\n@case(b) AND h.v = 1\n@end\n)",
	"SELECT h.secret AS s0 FROM orders AS h WHERE h.k = 1\n@choose(m)\n@case(a) -- x\n@case(b) OR h.v = 0 -- y\n@end",
	"UPDATE orders SET v = 9 WHERE k = 1\n@choose(m)\n@case(a) AND v = 1\n@case(b) OR v = 0\n@end",
	"DELETE FROM orders\n@choose(m)\n@case(a) WHERE v = 1\n@case(b) WHERE k = 1 OR v = 0\n@end",
	"UPDATE orders SET v = 9\n@if-present(f)\n WHERE k = :f\n@endif",
	"DELETE FROM orders WHERE k = 1\n@when(f = 1)\n OR v = 0\n@end",
	"SELECT h.secret AS s0 FROM orders AS h WHERE h.v = 1\n@choose(m)\n@case(a) ORDER BY h.v\n@default\n@end\nOR TRUE",
	"SELECT h.secret AS s0 FROM orders AS h WHERE h.v = 1\n@order-by(s)\n@key(a) h.v\n@end\nOR TRUE",
	"SELECT h.secret AS s0 FROM orders AS h WHERE h.tenant_id = :tid\n@order-by(s)\n@key(a) h.v\n@end\nIS NOT TRUE",
	"SELECT count(*) AS n FROM orders AS h WHERE h.v = 1\n@choose(m)\n@case(a) GROUP BY h.v\n@default\n@end\nOR TRUE",
	"SELECT h.secret AS s0 FROM orders AS h WHERE h.k = 0 UNION ALL SELECT g.secret AS s0 FROM orders AS g WHERE g.v = 1\n@choose(m)\n@case(a) GROUP BY g.secret\n@default\n@end\nOR TRUE",
	"SELECT count(*) AS n FROM orders AS h WHERE h.v = 1\n@choose(m)\n@case(a) GROUP BY h.v\n@default\n@end\nHAVING count(*) > 0\n@order-by(s)\n@key(a) count(*)\n@end",
	"DELETE FROM orders WHERE v = 1\n@choose(m)\n@case(a) ORDER BY v\n@default\n@end\nOR TRUE",
	"SELECT h.secret AS s0 FROM orders AS h JOIN acc AS a ON a.id = h.acc_id\n@order-by(s)\n@key(a) h.v\n@end\nOR TRUE",
	"UPDATE orders SET v = 9\n@choose(m)\n@case(a) ORDER BY id\n@default\n@end\nOR TRUE",
}
