package nullability

import (
	"strings"
	"testing"
	"time"

	"github.com/moznion/go-sqletch/internal/ast"
	"github.com/moznion/go-sqletch/internal/dialect"
	"github.com/moznion/go-sqletch/internal/dialect/postgres"
	"github.com/moznion/go-sqletch/internal/dialect/sqlite"
	"github.com/moznion/go-sqletch/internal/template"
)

// A hazardous body poisons the base tables BEHIND the CTEs it names: the
// engine attributes the body's output through the CTE to them.

// analyzeOn is analyze with the dialect chosen by the caller.
func analyzeOn(t *testing.T, p dialect.LexerProfile, fe dialect.Frontend, sql string, cols ...dialect.ColumnDesc) []bool {
	t.Helper()
	f, diags := template.NewScanner(p).ScanFile("t.sql", []byte("-- name: Q :many\n"+sql+";\n"))
	if len(diags) != 0 {
		t.Fatalf("scan: %+v", diags)
	}
	rs, err := ast.Renderings(p, f.Queries[0])
	if err != nil {
		t.Fatal(err)
	}
	tree, err := fe.Parse(rs[0].SQL)
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan []bool, 1)
	go func() { done <- Analyze(p, tree, rs[0], dialect.Desc{Columns: cols}, cat(), nil) }()
	select {
	case got := <-done:
		return got
	case <-time.After(5 * time.Second):
		t.Fatal("Analyze did not terminate")
		return nil
	}
}

// Every query has one result column, attributed to orgs.name, and a
// clean instance of orgs that would vouch for it.
func TestAnalyze_PoisonFollowsCTENames(t *testing.T) {
	runCTECases(t, []cteCase{
		// ---- SQLite: a scalar subquery reads the CTE ----
		{"sqlite: sublink", `WITH c AS (SELECT o.id, o.name FROM orgs AS o),
     d AS (SELECT (SELECT c.name FROM c WHERE c.id = u.id + 99) AS name FROM users AS u)
SELECT d.name FROM d JOIN orgs AS z ON 1 = 1`, true},
		{"sqlite: sublink in a derived table", `WITH c AS (SELECT o.id, o.name FROM orgs AS o)
SELECT d.name FROM (SELECT (SELECT c.name FROM c WHERE c.id = u.id + 99) AS name FROM users AS u) AS d
JOIN orgs AS z ON 1 = 1`, true},
		{"sqlite: chained", `WITH a AS (SELECT o.id, o.name FROM orgs AS o),
     b AS (SELECT a.id, a.name FROM a),
     c AS (SELECT b.id, b.name FROM b),
     d AS (SELECT (SELECT c.name FROM c WHERE c.id = u.id + 99) AS name FROM users AS u)
SELECT d.name FROM d JOIN orgs AS z ON 1 = 1`, true},
		{"sqlite: the CTE shadows a base table", `WITH users AS (SELECT o.id, o.name FROM orgs AS o),
     d AS (SELECT (SELECT u.name FROM users AS u WHERE u.id = 99) AS name)
SELECT d.name FROM d JOIN orgs AS z ON 1 = 1`, true},
		// SQLite makes a whole WITH list visible in every body.
		{"sqlite: forward reference", `WITH d AS (SELECT (SELECT c.name FROM c WHERE c.id = u.id + 99) AS name FROM users AS u),
     c AS (SELECT o.id, o.name FROM orgs AS o)
SELECT d.name FROM d JOIN orgs AS z ON 1 = 1`, true},
		{"sqlite: forward reference below the body", `WITH d AS (SELECT q.name FROM (SELECT (SELECT c.name FROM c WHERE c.id = u.id + 99) AS name FROM users AS u) AS q),
     c AS (SELECT o.id, o.name FROM orgs AS o)
SELECT d.name FROM d JOIN orgs AS z ON 1 = 1`, true},
		{"sqlite: self-named", `WITH d AS (SELECT u.id, u.email AS name FROM users AS u UNION ALL SELECT c.id, c.name FROM d JOIN c ON c.id = d.id),
     c AS (SELECT o.id, o.name FROM orgs AS o)
SELECT d.name FROM d JOIN orgs AS z ON 1 = 1`, true},
		{"sqlite: another table's CTE", `WITH c AS (SELECT u.id, u.email FROM users AS u),
     d AS (SELECT (SELECT c.email FROM c WHERE c.id = u.id + 99) AS email FROM users AS u)
SELECT z.name FROM d JOIN orgs AS z ON 1 = 1`, false},
		{"sqlite: the hazardous body does not read the CTE", `WITH c AS (SELECT o.id, o.name FROM orgs AS o),
     d AS (SELECT (SELECT v.email FROM users AS v WHERE v.id = u.id + 99) AS email FROM users AS u)
SELECT c.name FROM d JOIN c ON 1 = 1`, false},
		{"sqlite: the sublink is not projected", `WITH c AS (SELECT o.id, o.name FROM orgs AS o),
     d AS (SELECT c.name FROM c WHERE EXISTS (SELECT 1 FROM c AS e WHERE e.id = c.id))
SELECT d.name FROM d JOIN orgs AS z ON 1 = 1`, false},

		// ---- PostgreSQL ----
		{"postgres: recursive list", `WITH RECURSIVE c AS (SELECT o.id, o.name FROM orgs AS o),
     d AS (SELECT c.name FROM users AS u LEFT JOIN c ON c.id = u.org_id)
SELECT d.name FROM d JOIN orgs AS z ON true`, true},
		{"postgres: recursive list, forward reference", `WITH RECURSIVE d AS (SELECT c.name FROM users AS u LEFT JOIN c ON c.id = u.org_id),
     c AS (SELECT o.id, o.name FROM orgs AS o)
SELECT d.name FROM d JOIN orgs AS z ON true`, true},
		{"postgres: forward reference from a nested WITH", `WITH RECURSIVE d AS (
       WITH e AS (SELECT c.name FROM users AS u LEFT JOIN c ON c.id = u.org_id UNION ALL SELECT 'x'), c AS (SELECT 1 AS one)
       SELECT e.name FROM e),
     c AS (SELECT o.id, o.name FROM orgs AS o)
SELECT d.name FROM d JOIN orgs AS z ON true`, true},
		{"postgres: set operation", `WITH c AS (SELECT o.id, o.name FROM orgs AS o),
     d AS (SELECT c.name FROM c UNION ALL SELECT NULL)
SELECT d.name FROM d JOIN orgs AS z ON true`, true},
		{"postgres: data-modifying body", `WITH c AS (SELECT o.id, o.name FROM orgs AS o),
     m AS (DELETE FROM users AS u USING c RIGHT JOIN users AS v ON c.id = v.org_id WHERE u.id = v.id RETURNING c.name)
SELECT m.name FROM m JOIN orgs AS z ON true`, true},
		{"postgres: through a data-modifying body", `WITH m AS (DELETE FROM orgs AS o RETURNING o.id, o.name),
     d AS (SELECT m.name FROM m UNION ALL SELECT NULL)
SELECT d.name FROM d JOIN orgs AS z ON true`, true},
		// PostgreSQL resolves a DML target to the table even when a CTE
		// has its name.
		{"postgres: DML target named like a CTE", `WITH orgs AS (SELECT u.id FROM users AS u),
     m AS (DELETE FROM orgs USING users AS u RETURNING name)
SELECT m.name FROM m JOIN public.orgs AS z ON true`, true},
		{"postgres: a data-modifying body naming itself", `WITH m AS (DELETE FROM m USING orgs AS o RETURNING o.name)
SELECT m.name FROM m JOIN orgs AS z ON true`, true},
		{"postgres: the nested CTE reads an outer one of its name", `WITH c AS (SELECT o.id, o.name FROM orgs AS o)
SELECT d.name FROM (
  WITH c AS (SELECT c.id, c.name FROM c)
  SELECT q.name FROM (SELECT c.name FROM c UNION ALL SELECT NULL) AS q) AS d
JOIN orgs AS z ON true`, true},
		{"postgres: an outer CTE null-extended beside a nested WITH", `WITH c AS (SELECT o.id, o.name FROM orgs AS o)
SELECT d.name FROM (
  WITH e AS (SELECT 1 AS one)
  SELECT c.name FROM e CROSS JOIN users AS u LEFT JOIN c ON c.id = u.org_id) AS d
JOIN orgs AS z ON true`, true},
		{"postgres: a qualified name is never a CTE", `WITH users AS (SELECT o.id, o.name FROM orgs AS o),
     d AS (SELECT u.id FROM public.users AS u UNION ALL SELECT 1)
SELECT z.name FROM d JOIN orgs AS z ON true`, false},
		{"postgres: another table's CTE", `WITH c AS (SELECT u.id FROM users AS u),
     d AS (SELECT c.id FROM c UNION ALL SELECT 1)
SELECT z.name FROM d JOIN orgs AS z ON true`, false},
		{"postgres: a nested CTE is not in scope in an outer body", `WITH c AS (SELECT u.id FROM users AS u)
SELECT z.name FROM (
  WITH users AS (SELECT o.id FROM orgs AS o)
  SELECT q.id FROM (SELECT c.id FROM c UNION ALL SELECT 1) AS q) AS d
JOIN orgs AS z ON true`, false},
		{"postgres: a nested CTE is not in scope beside its query", `SELECT z.name
FROM (WITH users AS (SELECT o.id FROM orgs AS o) SELECT u.id FROM users AS u) AS a
JOIN (SELECT u.id FROM users AS u UNION ALL SELECT 1) AS b ON true
JOIN orgs AS z ON true`, false},
		{"postgres: clean bodies only", `WITH c AS (SELECT o.id, o.name FROM orgs AS o),
     d AS (SELECT c.id, c.name FROM c)
SELECT d.name FROM d JOIN orgs AS z ON true`, false},
	})
}

// A CLEAN body that reads a definition later in its WITH list: SQLite
// binds the name to that CTE, whose hazards must not be lost.
func TestAnalyze_LaterCTEReadByCleanBody(t *testing.T) {
	runCTECases(t, []cteCase{
		{"sqlite: null-extended", `WITH a AS (SELECT c.name FROM users AS u LEFT JOIN c ON c.id = u.id + 99),
     c AS (SELECT o.id, o.name FROM orgs AS o)
SELECT a.name FROM a JOIN orgs AS z ON 1 = 1`, true},
		{"sqlite: hazardous", `WITH a AS (SELECT c.name FROM c),
     c AS (SELECT (SELECT o.name FROM orgs AS o WHERE o.id = 99) AS name FROM users AS u)
SELECT a.name FROM a JOIN orgs AS z ON 1 = 1`, true},
		{"sqlite: a second instance under IS NOT NULL", `WITH a AS (SELECT c.name FROM users AS u JOIN c ON 1 = 1),
     c AS (SELECT o.name FROM users AS u LEFT JOIN orgs AS o ON o.id = 99)
SELECT a.name FROM a JOIN orgs AS z ON 1 = 1 WHERE z.name IS NOT NULL`, true},
		{"sqlite: read below the body", `WITH a AS (SELECT q.name FROM users AS u LEFT JOIN (SELECT c.id, c.name FROM c) AS q ON q.id = u.id + 99),
     c AS (SELECT o.id, o.name FROM orgs AS o)
SELECT a.name FROM a JOIN orgs AS z ON 1 = 1`, true},
		{"sqlite: the later CTE shadows an earlier outer one", `WITH c AS (SELECT u.id, u.email AS name FROM users AS u),
     d AS (
  WITH a AS (SELECT c.name FROM users AS u LEFT JOIN c ON c.id = u.id + 99),
       c AS (SELECT o.id, o.name FROM orgs AS o)
  SELECT a.name FROM a)
SELECT d.name FROM d JOIN orgs AS z ON 1 = 1`, true},
		{"sqlite: the later CTE reads the table through a third one", `WITH a AS (SELECT c.name FROM users AS u LEFT JOIN c ON c.id = u.id + 99),
     c AS (SELECT b.id, b.name FROM b),
     b AS (SELECT o.id, o.name FROM orgs AS o)
SELECT a.name FROM a JOIN orgs AS z ON 1 = 1`, true},
		{"sqlite: the later CTE reads another table", `WITH a AS (SELECT c.id FROM c),
     c AS (SELECT u.id FROM users AS u)
SELECT z.name FROM a JOIN orgs AS z ON 1 = 1`, false},
		{"sqlite: the later CTE is shadowed where it is read", `WITH a AS (WITH c AS (SELECT u.id FROM users AS u) SELECT c.id FROM c),
     c AS (SELECT o.id FROM orgs AS o)
SELECT z.name FROM a JOIN orgs AS z ON 1 = 1`, false},
		{"sqlite: the later CTE is not read by an earlier body", `WITH a AS (SELECT u.id FROM users AS u),
     c AS (SELECT o.id, o.name FROM orgs AS o)
SELECT c.name FROM a JOIN c ON 1 = 1`, false},
		{"postgres: a qualified name is never the later CTE", `WITH a AS (SELECT u.id FROM public.users AS u),
     users AS (SELECT o.id FROM orgs AS o)
SELECT z.name FROM a JOIN orgs AS z ON true`, false},
		{"postgres: a CTE wrapping the table of its name", `WITH orgs AS (SELECT o.id, o.name FROM orgs AS o)
SELECT o.name FROM orgs AS o`, false},
		{"postgres: the same below the body", `WITH orgs AS (SELECT q.id, q.name FROM (WITH e AS (SELECT o.id, o.name FROM orgs AS o) SELECT e.id, e.name FROM e) AS q)
SELECT o.name FROM orgs AS o`, false},
	})
}

type cteCase struct {
	name string
	sql  string
	want bool
}

func runCTECases(t *testing.T, cases []cteCase) {
	t.Helper()
	orgsName := col("name", 200, 2)
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p, fe := dialect.LexerProfile(postgres.Profile{}), dialect.Frontend(postgres.Frontend{})
			if strings.HasPrefix(tc.name, "sqlite") {
				p, fe = sqlite.Profile{}, sqlite.Frontend{}
			}
			assertNullable(t, analyzeOn(t, p, fe, tc.sql, orgsName), []bool{tc.want})
		})
	}
}
