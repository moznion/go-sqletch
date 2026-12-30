//go:build devdb

package e2e_test

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	gomysqlclient "github.com/go-mysql-org/go-mysql/client"
	"github.com/ncruces/go-sqlite3"
	"github.com/testcontainers/testcontainers-go"
	tcmysql "github.com/testcontainers/testcontainers-go/modules/mysql"

	"github.com/moznion/go-sqletch/internal/ast"
	"github.com/moznion/go-sqletch/internal/devdb"
	"github.com/moznion/go-sqletch/internal/dialect"
	"github.com/moznion/go-sqletch/internal/dialect/mysql"
	"github.com/moznion/go-sqletch/internal/dialect/sqlite"
	"github.com/moznion/go-sqletch/internal/nullability"
	"github.com/moznion/go-sqletch/internal/template"
)

// The analyzer compares names the way the engine does. In every case
// below the engine resolves the variant spelling and returns NULL in the
// first column, which therefore must be judged nullable; the unit table
// (internal/nullability/namefold_test.go) covers the grants.

const nameFoldSchemaSQL = `
CREATE TABLE ta (id INTEGER NOT NULL PRIMARY KEY, n INTEGER NOT NULL, r INTEGER);
CREATE TABLE tb (id INTEGER NOT NULL PRIMARY KEY, n INTEGER NOT NULL, r INTEGER);
CREATE TABLE tu (id INTEGER NOT NULL PRIMARY KEY, R INTEGER);
CREATE VIEW vw AS SELECT x.id AS id, tb.n AS n FROM ta AS x LEFT JOIN tb ON tb.id = x.r;
`

var nameFoldSeed = []string{
	"INSERT INTO ta VALUES (1, 0, 1), (2, 1, NULL), (3, 1, 9)",
	"INSERT INTO tb VALUES (1, 1, 7), (4, 0, 2)",
	"INSERT INTO tu VALUES (1, 1), (2, 5)",
}

type nameFoldCase struct{ name, sql string }

// Resolved by SQLite, and by MySQL under lower_case_table_names=1.
var nameFoldRelationCases = []nameFoldCase{
	{"table", "SELECT y.n AS o FROM ta AS x LEFT JOIN TA AS y ON y.id = x.r"},
	{"table in derived", "SELECT y.n AS o FROM ta AS x LEFT JOIN (SELECT ta.n AS n, ta.id AS id FROM TA AS ta) AS y ON y.id = x.r"},
	{"cte", "WITH c AS (SELECT tb.n AS n FROM ta AS x LEFT JOIN tb ON tb.id = x.r) SELECT q.n AS o FROM C AS q JOIN tb AS z ON 1 = 1"},
	{"cte in cte", "WITH c AS (SELECT tb.n AS n FROM ta AS x LEFT JOIN tb ON tb.id = x.r), d AS (SELECT C.n AS n FROM C) SELECT D.n AS o FROM D JOIN tb AS z ON 1 = 1"},
	{"view", "SELECT v.n AS o FROM VW AS v JOIN tb AS z ON 1 = 1"},
}

// Resolved by SQLite and by MySQL under every setting: the bare `r` is the
// column USING merged, not the null-extended tu.R.
var nameFoldUsingCases = []nameFoldCase{
	{"bare column merged with a derived table",
		"SELECT y.R AS o FROM (SELECT x.id AS r FROM ta AS x) AS d LEFT JOIN tu AS y USING (r) WHERE r IS NOT NULL"},
	{"bare column merged with a cte",
		"WITH c AS (SELECT x.id AS r FROM ta AS x) SELECT y.R AS o FROM c LEFT JOIN tu AS y USING (r) WHERE r IS NOT NULL"},
}

// A hazardous body, or a clean one that reads a later CTE, names the CTE in
// another case. SQLite attributes the column through both names to tl.b; it
// sees through a scalar subquery only for some types, BLOB among them.
const nameFoldBlobSQL = "CREATE TABLE tl (id INTEGER NOT NULL PRIMARY KEY, b BLOB NOT NULL); INSERT INTO tl VALUES (1, x'aa');"

var nameFoldCTEBodyCases = []nameFoldCase{
	{"hazardous body reads a cte",
		"WITH c AS (SELECT t.id AS id, t.b AS b FROM tl AS t), d AS (SELECT (SELECT q.b FROM C AS q WHERE q.id = x.id + 99) AS b FROM ta AS x) SELECT d.b AS o FROM d JOIN tl AS z ON 1 = 1"},
	{"hazardous body reads chained ctes",
		"WITH a AS (SELECT t.id AS id, t.b AS b FROM tl AS t), c AS (SELECT q.id AS id, q.b AS b FROM A AS q), d AS (SELECT (SELECT q.b FROM C AS q WHERE q.id = x.id + 99) AS b FROM ta AS x) SELECT d.b AS o FROM d JOIN tl AS z ON 1 = 1"},
	{"hazardous body reads a cte shadowing a table",
		"WITH TB AS (SELECT t.id AS id, t.b AS b FROM tl AS t), d AS (SELECT (SELECT q.b FROM tb AS q WHERE q.id = x.id + 99) AS b FROM ta AS x) SELECT d.b AS o FROM d JOIN tl AS z ON 1 = 1"},
	{"hazardous body reads a later cte",
		"WITH d AS (SELECT (SELECT q.b FROM C AS q WHERE q.id = x.id + 99) AS b FROM ta AS x), c AS (SELECT t.id AS id, t.b AS b FROM tl AS t) SELECT d.b AS o FROM d JOIN tl AS z ON 1 = 1"},
	{"clean body null-extends a later cte",
		"WITH a AS (SELECT q.b AS b FROM ta AS x LEFT JOIN C AS q ON q.id = x.r), c AS (SELECT t.id AS id, t.b AS b FROM tl AS t) SELECT a.b AS o FROM a JOIN tl AS z ON 1 = 1"},
	{"clean body reads a later hazardous cte",
		"WITH a AS (SELECT q.b AS b FROM C AS q), c AS (SELECT (SELECT t.b FROM tl AS t WHERE t.id = 99) AS b FROM ta AS x) SELECT a.b AS o FROM a JOIN tl AS z ON 1 = 1"},
	{"later cte shadowing a table",
		"WITH a AS (SELECT q.b AS b FROM tu AS x LEFT JOIN TA AS q ON q.id = x.id + 1), ta AS (SELECT t.id AS id, t.b AS b FROM tl AS t) SELECT a.b AS o FROM a JOIN tl AS z ON 1 = 1"},
	{"later cte behind is not null",
		"WITH a AS (SELECT q.b AS b FROM C AS q), c AS (SELECT t.b AS b FROM ta AS x LEFT JOIN tl AS t ON t.id = x.r) SELECT a.b AS o FROM a JOIN tl AS z ON 1 = 1 WHERE z.b IS NOT NULL"},
}

// MySQL resolves the names in a CTE's body in the scope of each reference,
// so a nested WITH beside the reference redefines them: k reads ta, whose
// clean instance z would vouch for the column. DISTINCT materializes d.
var mysqlReboundCTECases = []nameFoldCase{
	{"cte body rebound at its reference",
		"WITH k AS (SELECT y.id AS id, y.n AS n FROM tb AS y), d AS (WITH tb AS (SELECT t.id AS id, t.n AS n FROM ta AS t) SELECT DISTINCT k.n AS n FROM tu AS p LEFT JOIN k ON k.id = p.id + 90) SELECT d.n AS o FROM d JOIN ta AS z ON 1 = 1"},
	{"cte body rebound through another cte",
		"WITH j AS (SELECT y.id AS id, y.n AS n FROM tb AS y), k AS (SELECT j.id AS id, j.n AS n FROM j), d AS (WITH tb AS (SELECT t.id AS id, t.n AS n FROM ta AS t) SELECT DISTINCT k.n AS n FROM tu AS p LEFT JOIN k ON k.id = p.id + 90) SELECT d.n AS o FROM d JOIN ta AS z ON 1 = 1"},
	{"redefinition reads a cte inside the rebound body",
		"WITH k AS (WITH e AS (SELECT t.id AS id, t.n AS n FROM ta AS t) SELECT y.id AS id, y.n AS n FROM tb AS y), d AS (WITH tb AS (SELECT e.id AS id, e.n AS n FROM e) SELECT DISTINCT k.n AS n FROM tu AS p LEFT JOIN k ON k.id = p.id + 90) SELECT d.n AS o FROM d JOIN ta AS z ON 1 = 1"},
}

// runNameFoldCase describes, judges and executes one query. exec reports,
// for the first column, whether any row was NULL.
func runNameFoldCase(t *testing.T, tc nameFoldCase, p dialect.LexerProfile, fe dialect.Frontend, o dialect.Oracle,
	compile func(*testing.T, string) *template.QueryTemplate, exec func(*testing.T, string) bool) {

	t.Helper()
	ctx := context.Background()
	cat, err := o.Snapshot(ctx)
	if err != nil {
		t.Fatal(err)
	}
	rs, err := ast.Renderings(p, compile(t, "-- name: Q :many\n"+tc.sql+"\n"))
	if err != nil {
		t.Fatal(err)
	}
	desc, err := o.Describe(ctx, rs[0].SQL)
	if err != nil {
		t.Fatalf("describe: %v", err)
	}
	verdicts, err := nullability.AnalyzeAllVerdicts(p, fe, rs[:1], []dialect.Desc{desc}, cat, nil)
	if err != nil {
		t.Fatal(err)
	}
	if desc.Columns[0].SrcRel == 0 {
		t.Fatal("the engine attributes the column to no table; the case proves nothing")
	}
	if !exec(t, rs[0].SQL) {
		t.Fatal("the engine returned no NULL; the case proves nothing")
	}
	if v := verdicts[0]; !v.Nullable {
		t.Errorf("SOUNDNESS VIOLATION: column claimed non-nullable (%s) but execution returned NULL", v.Reason)
	}
}

func TestNullabilityNameFold_SQLite(t *testing.T) {
	conn, _ := acquireSQLiteWithSchema(t, nameFoldSchemaSQL)
	if err := conn.Exec(nameFoldBlobSQL + strings.Join(nameFoldSeed, ";")); err != nil {
		t.Fatal(err)
	}
	for _, tc := range slices.Concat(nameFoldRelationCases, nameFoldUsingCases, nameFoldCTEBodyCases, []nameFoldCase{
		{"bare column merged with a derived table, table spelled apart",
			"SELECT y.r AS o FROM (SELECT x.id AS r FROM ta AS x) AS d LEFT JOIN TB AS y USING (r) WHERE r IS NOT NULL"},
	}) {
		t.Run(tc.name, func(t *testing.T) {
			runNameFoldCase(t, tc, sqlite.Profile{}, sqlite.Frontend{}, sqlite.NewOracle(conn), compileSQLite,
				func(t *testing.T, sql string) bool {
					stmt, _, err := conn.Prepare(sql)
					if err != nil {
						t.Fatal(err)
					}
					defer func() { _ = stmt.Close() }()
					sawNull := false
					for stmt.Step() {
						sawNull = sawNull || stmt.ColumnType(0) == sqlite3.NULL
					}
					if err := stmt.Err(); err != nil {
						t.Fatal(err)
					}
					return sawNull
				})
		})
	}
}

func runMySQLNameFold(t *testing.T, conn *gomysqlclient.Conn, cases []nameFoldCase) {
	t.Helper()
	for _, s := range nameFoldSeed {
		if _, err := conn.Execute(s); err != nil {
			t.Fatal(err)
		}
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			runNameFoldCase(t, tc, mysql.Profile{}, mysql.Frontend{}, mysql.NewOracle(conn), compileMySQL,
				func(t *testing.T, sql string) bool {
					res, err := conn.Execute(sql)
					if err != nil {
						t.Fatal(err)
					}
					defer res.Close()
					sawNull := false
					for _, row := range res.Values {
						sawNull = sawNull || row[0].Value() == nil
					}
					return sawNull
				})
		})
	}
}

// The default server (lower_case_table_names=0): relation names are
// exact, so `C` is a table no CTE `c` hides, while column names fold.
func TestNullabilityNameFold_MySQL(t *testing.T) {
	conn, _ := acquireMySQLWithSchema(t, "DROP VIEW IF EXISTS vw;"+nameFoldSchemaSQL+
		"CREATE TABLE C (id INTEGER NOT NULL PRIMARY KEY, n INTEGER NOT NULL); INSERT INTO C VALUES (1, 1);")
	t.Cleanup(func() { _, _ = conn.Execute("DROP VIEW IF EXISTS vw") })
	runMySQLNameFold(t, conn, slices.Concat(nameFoldUsingCases, mysqlReboundCTECases, []nameFoldCase{
		{"cte does not hide a table spelled apart",
			"WITH a AS (SELECT C.n AS n FROM C), c AS (SELECT 1 AS n) SELECT q.n AS o, a.n AS p FROM a JOIN ta AS x ON 1 = 1 LEFT JOIN C AS q ON q.id = x.r"},
		{"outer cte behind a variant",
			"WITH c AS (SELECT tb.n AS n FROM ta AS x LEFT JOIN tb ON tb.id = x.r) SELECT d.n AS o FROM (WITH C AS (SELECT tb.n AS n FROM tb) SELECT c.n FROM c) AS d JOIN tb AS z ON 1 = 1"},
		{"bare column merged by using",
			"SELECT x.r AS o FROM ta AS x RIGHT JOIN tu AS y USING (r) WHERE r IS NOT NULL"},
		{"recursive list reads one of two ctes spelled apart",
			"WITH RECURSIVE c AS (SELECT t.id AS id, t.n AS n FROM tb AS t), C AS (SELECT 1 AS id, 1 AS n), d AS (SELECT DISTINCT q.n AS n FROM ta AS x LEFT JOIN c AS q ON q.id = x.r) SELECT d.n AS o FROM d JOIN tb AS z ON 1 = 1"},
	}))
}

// lower_case_table_names is fixed when the data directory is initialized,
// so this test always starts its own container; SQLETCH_TEST_MYSQL_DSN
// cannot provide the setting.
func TestNullabilityNameFold_MySQLLowerCaseTableNames(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	t.Cleanup(cancel)
	// A fixed password is acceptable only on loopback-bound ports.
	publish, err := devdb.LoopbackPublish(ctx, "3306/tcp", "33060/tcp")
	if err != nil {
		t.Fatal(err)
	}
	ctr, err := tcmysql.Run(ctx, "mysql:8.4",
		tcmysql.WithDatabase("sqletch"), tcmysql.WithUsername("sqletch"), tcmysql.WithPassword("sqletch"),
		testcontainers.WithCmd("--lower-case-table-names=1"), publish)
	testcontainers.CleanupContainer(t, ctr)
	if err != nil {
		t.Fatal(err)
	}
	dsn, err := ctr.ConnectionString(ctx)
	if err != nil {
		t.Fatal(err)
	}
	conn, cleanup, err := devdb.AcquireMySQL(ctx, devdb.Config{
		DSN: dsn, AllowDestructive: true, ServerVersion: "8.4", SchemaSQL: []string{nameFoldSchemaSQL},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(cleanup)
	runMySQLNameFold(t, conn, slices.Concat(nameFoldRelationCases, nameFoldUsingCases, mysqlReboundCTECases, []nameFoldCase{
		{"cte body rebound to a cte spelled apart",
			"WITH k AS (SELECT y.id AS id, y.n AS n FROM tb AS y), d AS (WITH TB AS (SELECT t.id AS id, t.n AS n FROM ta AS t) SELECT DISTINCT k.n AS n FROM tu AS p LEFT JOIN k ON k.id = p.id + 90) SELECT d.n AS o FROM d JOIN ta AS z ON 1 = 1"},
		{"inner cte spelled apart",
			"WITH c AS (SELECT tb.n AS n FROM tb) SELECT d.n AS o FROM (WITH C AS (SELECT tb.n AS n FROM ta AS x LEFT JOIN tb ON tb.id = x.r) SELECT c.n FROM c) AS d JOIN tb AS z ON 1 = 1"},
		{"bare column merged by using",
			"SELECT x.r AS o FROM ta AS x RIGHT JOIN TB AS y USING (r) WHERE r IS NOT NULL"},
		// DISTINCT materializes d, and MySQL attributes its column to tb.n.
		{"recursive list reads a cte spelled apart",
			"WITH RECURSIVE c AS (SELECT t.id AS id, t.n AS n FROM tb AS t), d AS (SELECT DISTINCT q.n AS n FROM ta AS x LEFT JOIN C AS q ON q.id = x.r) SELECT d.n AS o FROM d JOIN tb AS z ON 1 = 1"},
	}))
}
