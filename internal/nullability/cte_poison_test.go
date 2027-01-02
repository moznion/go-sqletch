package nullability

import (
	"fmt"
	"slices"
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
		{"sqlite: sublink in a VALUES body", `SELECT d.column1 FROM (VALUES ((SELECT o.name FROM orgs AS o WHERE o.id = 99))) AS d JOIN orgs AS z ON 1 = 1`, true},
		{"sqlite: sublink in a later row and column of a VALUES body", `WITH d AS (VALUES (1, 'x'), (2, ((SELECT o.name FROM orgs AS o WHERE o.id = 99))))
SELECT d.column2 FROM d JOIN orgs AS z ON 1 = 1`, true},
		{"sqlite: a VALUES body without a sublink", `SELECT z.name FROM (VALUES (1, 'x')) AS d JOIN orgs AS z ON 1 = 1`, false},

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

// The scopes of sibling definitions must not share memory: a definition
// that lists a later sibling as enclosing it would not count that sibling
// as a later one. Whether an append shares depends on the nesting depth.
func TestAnalyze_LaterCTEAtAnyDepth(t *testing.T) {
	body := `WITH a AS (SELECT c.name FROM users AS u LEFT JOIN c ON c.id = u.id + 99),
     c AS (SELECT o.id, o.name FROM orgs AS o)
SELECT a.name FROM a`
	var cases []cteCase
	for depth := range 9 {
		cases = append(cases, cteCase{fmt.Sprintf("sqlite: depth %d", depth),
			"WITH d AS (" + body + ") SELECT d.name FROM d JOIN orgs AS z ON 1 = 1", true})
		body = fmt.Sprintf("WITH l%d AS (%s) SELECT l%d.name FROM l%d", depth, body, depth, depth)
	}
	runCTECases(t, cases)
}

// MySQL resolves a CTE's body again at each reference, in the scope of the
// reference: a nested WITH there can redefine a name the body reads.
// Engine side: TestNullabilityNameFold_MySQL*.
func TestAnalyze_CTEBodyReboundAtReference(t *testing.T) {
	const (
		k       = "WITH k AS (SELECT y.id AS id, y.n AS n FROM tb AS y), "
		wrapsTA = "(SELECT t.id AS id, t.n AS n FROM ta AS t)"
		readsK  = "SELECT DISTINCT k.n AS n FROM tu AS p LEFT JOIN k ON k.id = p.id"
		tail    = " SELECT d.n FROM d JOIN ta AS z ON 1 = 1"
		clean   = " SELECT z.n FROM d JOIN ta AS z ON 1 = 1"
	)
	rebound := []foldCase{
		{name: "redefined beside the reference",
			sql: k + "d AS (WITH tb AS " + wrapsTA + " " + readsK + ")" + tail},
		{name: "redefined around the reference",
			sql: k + "d AS (WITH tb AS " + wrapsTA + " SELECT q.n AS n FROM (" + readsK + ") AS q)" + tail},
		{name: "read through another CTE",
			sql: "WITH j AS (SELECT y.id AS id, y.n AS n FROM tb AS y), k AS (SELECT j.id AS id, j.n AS n FROM j), d AS (WITH tb AS " + wrapsTA + " " + readsK + ")" + tail},
		{name: "read below the body",
			sql: "WITH k AS (SELECT q.id AS id, q.n AS n FROM (SELECT y.id AS id, y.n AS n FROM tb AS y) AS q), d AS (WITH tb AS " + wrapsTA + " " + readsK + ")" + tail},
		{name: "the redefinition reads the table through another CTE",
			sql: k + "d AS (WITH e AS " + wrapsTA + ", tb AS (SELECT e.id AS id, e.n AS n FROM e) " + readsK + ")" + tail},
		{name: "the redefinition reads a CTE inside the body",
			sql: "WITH k AS (WITH e AS " + wrapsTA + " SELECT y.id AS id, y.n AS n FROM tb AS y), d AS (WITH tb AS (SELECT e.id AS id, e.n AS n FROM e) " + readsK + ")" + tail},
		{name: "a hazardous derived table reads the CTE",
			sql: k + "d AS (WITH tb AS " + wrapsTA + " SELECT q.n AS n FROM (SELECT k.n AS n FROM k GROUP BY k.n WITH ROLLUP) AS q)" + tail},
	}
	n := []dialect.ColumnDesc{col("n", oidTA, 2)}
	for i := range rebound {
		rebound[i].cols, rebound[i].want = n, []bool{true}
	}
	runMySQLHazardCases(t, append(rebound, []foldCase{
		{name: "redefined in another case",
			sql:  k + "d AS (WITH TB AS " + wrapsTA + " " + readsK + ")" + tail,
			cols: n, want: []bool{true}},
		{name: "read in another case",
			sql:  "WITH k AS (SELECT y.id AS id, y.n AS n FROM TB AS y), d AS (WITH tb AS " + wrapsTA + " " + readsK + ")" + tail,
			cols: n, want: []bool{true}},
		{name: "the redefinition is not in scope at the reference",
			sql:  k + "e AS (WITH tb AS " + wrapsTA + " SELECT tb.n AS n FROM tb), d AS (" + readsK + ")" + clean,
			cols: n, want: []bool{false}},
		{name: "the body does not read the redefined name",
			sql:  k + "d AS (WITH tu AS " + wrapsTA + " SELECT k.n AS n FROM k)" + clean,
			cols: n, want: []bool{false}},
		{name: "a CTE wrapping the table of its name, read below a nested WITH",
			sql:  "WITH ta AS (SELECT t.id AS id, t.n AS n FROM ta AS t), d AS (WITH e AS (SELECT 1 AS one) SELECT ta.n AS n FROM ta JOIN e ON 1 = 1) SELECT d.n FROM d",
			cols: n, want: []bool{false}},
	}...))

	// The other engines bind the body where it is defined.
	lexical := []foldCase{rebound[0], rebound[2]}
	for i := range lexical {
		lexical[i].want = []bool{false}
	}
	t.Run("postgres", func(t *testing.T) { runFoldCases(t, postgres.Profile{}, postgres.Frontend{}, lexical) })
	t.Run("sqlite", func(t *testing.T) { runFoldCases(t, sqlite.Profile{}, sqlite.Frontend{}, lexical) })
}

// The names in these bodies compare like every other name (nameKeys): a
// hazard follows each CTE the name MAY denote, a later one included.
// caseVariantCTEHazards hold on every dialect that can treat the variants
// as one name; the clean instance z of ta would vouch for the column.
func caseVariantCTEHazards() []foldCase {
	const wrapsTA = "(SELECT t.id AS id, t.n AS n FROM ta AS t)"
	cases := []foldCase{
		{name: "hazardous body reads the CTE",
			sql: "WITH c AS " + wrapsTA + ", d AS (SELECT q.n AS n FROM C AS q UNION ALL SELECT x.r FROM tb AS x) SELECT d.n FROM d JOIN ta AS z ON 1 = 1"},
		{name: "hazardous body reads the CTE, defined in upper case",
			sql: "WITH C AS " + wrapsTA + ", d AS (SELECT q.n AS n FROM c AS q UNION ALL SELECT x.r FROM tb AS x) SELECT d.n FROM d JOIN ta AS z ON 1 = 1"},
		{name: "hazardous derived table reads the CTE",
			sql: "WITH c AS " + wrapsTA + " SELECT d.n FROM (SELECT q.n AS n FROM C AS q UNION ALL SELECT x.r FROM tb AS x) AS d JOIN ta AS z ON 1 = 1"},
		{name: "chained",
			sql: "WITH a AS " + wrapsTA + ", b AS (SELECT q.n AS n FROM A AS q), d AS (SELECT q.n AS n FROM B AS q UNION ALL SELECT x.r FROM tb AS x) SELECT d.n FROM d JOIN ta AS z ON 1 = 1"},
		{name: "the CTE shadows a table",
			sql: "WITH TB AS " + wrapsTA + ", d AS (SELECT q.n AS n FROM tb AS q UNION ALL SELECT NULL) SELECT d.n FROM d JOIN ta AS z ON 1 = 1"},
		{name: "hazardous body reads a later CTE",
			sql: "WITH d AS (SELECT q.n AS n FROM C AS q UNION ALL SELECT x.r FROM tb AS x), c AS " + wrapsTA + " SELECT d.n FROM d JOIN ta AS z ON 1 = 1"},
		{name: "clean body null-extends a later CTE",
			sql: "WITH a AS (SELECT q.n AS n FROM tb AS x LEFT JOIN C AS q ON q.id = x.r), c AS " + wrapsTA + " SELECT a.n FROM a JOIN ta AS z ON 1 = 1"},
		{name: "clean body reads a later hazardous CTE",
			sql: "WITH a AS (SELECT q.n AS n FROM C AS q), c AS (SELECT t.n AS n FROM ta AS t UNION ALL SELECT x.r FROM tb AS x) SELECT a.n FROM a JOIN ta AS z ON 1 = 1"},
		{name: "the later CTE reads the table through a third one",
			sql: "WITH a AS (SELECT q.n AS n FROM tb AS x LEFT JOIN C AS q ON q.id = x.r), c AS (SELECT q.id AS id, q.n AS n FROM B AS q), b AS " + wrapsTA + " SELECT a.n FROM a JOIN ta AS z ON 1 = 1"},
		{name: "the later CTE shadows a table",
			sql: "WITH a AS (SELECT q.n AS n FROM (SELECT 1 AS one) AS o LEFT JOIN TB AS q ON q.id = 99), tb AS " + wrapsTA + " SELECT a.n FROM a JOIN ta AS z ON 1 = 1"},
		{name: "a second instance behind a later CTE defeats IS NOT NULL",
			sql: "WITH a AS (SELECT q.n AS n FROM C AS q), c AS (SELECT t.n AS n FROM tb AS x LEFT JOIN ta AS t ON t.id = x.r) SELECT a.n FROM a JOIN ta AS z ON 1 = 1 WHERE z.n IS NOT NULL"},
		{name: "the body names the table in another case",
			sql: "WITH c AS (SELECT t.id AS id, t.n AS n FROM TA AS t), d AS (SELECT q.n AS n FROM C AS q UNION ALL SELECT x.r FROM tb AS x) SELECT d.n FROM d JOIN ta AS z ON 1 = 1"},
	}
	for i := range cases {
		cases[i].cols, cases[i].want = []dialect.ColumnDesc{col("n", oidTA, 2)}, []bool{true}
	}
	// USING merges the later CTE's r into the bare name, so the filter says
	// nothing about the null-extended tu.R.
	tu := foldTable("tu", oidUpper)
	tu.Cols[2].Name = "R"
	return append(cases, foldCase{name: "bare column merged with a column of a later CTE", cat: foldCatalog(tu),
		sql:  "WITH a AS (SELECT q.r AS r FROM C AS q), c AS (SELECT x.id AS r FROM ta AS x) SELECT y.R FROM A AS a LEFT JOIN tu AS y USING (r) WHERE r IS NOT NULL",
		cols: []dialect.ColumnDesc{col("R", oidUpper, 3)}, want: []bool{true}})
}

// caseVariantCTENeighbours differ from the hazards in what the CTE reads.
func caseVariantCTENeighbours() []foldCase {
	const wrapsTB = "(SELECT t.id AS id, t.n AS n FROM tb AS t)"
	n := []dialect.ColumnDesc{col("n", oidTA, 2)}
	return []foldCase{
		{name: "hazardous body reads another table's CTE",
			sql:  "WITH c AS " + wrapsTB + ", d AS (SELECT q.n AS n FROM C AS q UNION ALL SELECT 1) SELECT z.n FROM d JOIN ta AS z ON 1 = 1",
			cols: n, want: []bool{false}},
		{name: "clean body reads another table's later CTE",
			sql:  "WITH a AS (SELECT q.n AS n FROM C AS q), c AS " + wrapsTB + " SELECT z.n FROM a JOIN ta AS z ON 1 = 1",
			cols: n, want: []bool{false}},
		{name: "clean body reads an earlier CTE",
			sql:  "WITH c AS (SELECT t.id AS id, t.n AS n FROM ta AS t), d AS (SELECT q.id AS id FROM C AS q) SELECT z.n FROM d JOIN ta AS z ON 1 = 1",
			cols: n, want: []bool{false}},
	}
}

func TestAnalyze_SQLiteCTENameFold(t *testing.T) {
	n := []dialect.ColumnDesc{col("n", oidTA, 2)}
	runFoldCases(t, sqlite.Profile{}, sqlite.Frontend{}, slices.Concat(caseVariantCTEHazards(), caseVariantCTENeighbours(), []foldCase{
		{name: "sublink reads the CTE",
			sql:  "WITH c AS (SELECT t.id AS id, t.n AS n FROM ta AS t), d AS (SELECT (SELECT q.n FROM C AS q WHERE q.id = x.id + 99) AS n FROM tb AS x) SELECT d.n FROM d JOIN ta AS z ON 1 = 1",
			cols: n, want: []bool{true}},
		{name: "a CTE wrapping the table of its name",
			sql:  "WITH ta AS (SELECT t.id AS id, t.n AS n FROM TA AS t) SELECT q.n FROM ta AS q",
			cols: n, want: []bool{false}},
		{name: "a visible CTE spelled apart hides the later one",
			sql:  "WITH d AS (WITH C AS (SELECT t.id AS id, t.n AS n FROM tb AS t) SELECT q.n AS n FROM c AS q), c AS (SELECT t.n AS n FROM ta AS t) SELECT z.n FROM d JOIN ta AS z ON 1 = 1",
			cols: n, want: []bool{false}},
		// The fold is ASCII-only: `É` is not the CTE `é`.
		{name: "non-ASCII variants are distinct",
			sql:  "WITH a AS (SELECT q.n AS n FROM É AS q), d AS (SELECT q.n AS n FROM É AS q UNION ALL SELECT 1), é AS (SELECT t.n AS n FROM ta AS t) SELECT z.n FROM a JOIN d ON 1 = 1 JOIN ta AS z ON 1 = 1",
			cols: n, want: []bool{false}},
	}))
}

func TestAnalyze_MySQLCTENameFold(t *testing.T) {
	const (
		wrapsTA = "(SELECT t.id AS id, t.n AS n FROM ta AS t)"
		wrapsTB = "(SELECT t.id AS id, t.n AS n FROM tb AS t)"
		// ta null-extended.
		extendsTA = "(SELECT t.id AS id, t.n AS n FROM tb AS x LEFT JOIN ta AS t ON t.id = x.r)"
	)
	ta, tb := []dialect.ColumnDesc{col("n", oidTA, 2)}, []dialect.ColumnDesc{col("n", oidTB, 2)}
	runMySQLHazardCases(t, slices.Concat(caseVariantCTEHazards(), caseVariantCTENeighbours(), []foldCase{
		// Two CTEs whose names differ only by case are legal under
		// lower_case_table_names=0; the name lists poison takes both.
		{name: "two CTEs: the exact one is poisoned through",
			sql:  "WITH C AS " + wrapsTB + ", c AS " + wrapsTA + ", d AS (SELECT q.n AS n FROM c AS q UNION ALL SELECT x.r FROM tb AS x) SELECT d.n FROM d JOIN ta AS z ON 1 = 1",
			cols: ta, want: []bool{true}},
		{name: "two CTEs: the other one is poisoned through",
			sql:  "WITH C AS " + wrapsTB + ", c AS " + wrapsTA + ", d AS (SELECT q.n AS n FROM c AS q UNION ALL SELECT 1) SELECT d.n FROM d JOIN tb AS z ON 1 = 1",
			cols: tb, want: []bool{true}},
		{name: "two later CTEs",
			sql:  "WITH a AS (SELECT q.n AS n FROM c AS q), C AS " + extendsTA + ", c AS (SELECT 1 AS id, 1 AS n) SELECT a.n FROM a JOIN ta AS z ON 1 = 1",
			cols: ta, want: []bool{true}},
		{name: "two later CTEs, the other order",
			sql:  "WITH a AS (SELECT q.n AS n FROM c AS q), c AS (SELECT 1 AS id, 1 AS n), C AS " + extendsTA + " SELECT a.n FROM a JOIN ta AS z ON 1 = 1",
			cols: ta, want: []bool{true}},
		// Hiding needs the "must" key.
		{name: "a visible case variant does not hide the later CTE",
			sql:  "WITH d AS (WITH C AS " + wrapsTB + " SELECT q.n AS n FROM c AS q), c AS " + extendsTA + " SELECT d.n FROM d JOIN ta AS z ON 1 = 1",
			cols: ta, want: []bool{true}},
		{name: "a visible CTE of the same spelling hides the later one",
			sql:  "WITH d AS (WITH c AS " + wrapsTB + " SELECT q.n AS n FROM c AS q), c AS " + extendsTA + " SELECT z.n FROM d JOIN ta AS z ON 1 = 1",
			cols: ta, want: []bool{false}},
		{name: "a visible CTE of the same spelling hides a later case variant",
			sql:  "WITH d AS (WITH c AS " + wrapsTB + " SELECT q.n AS n FROM c AS q), C AS " + extendsTA + " SELECT z.n FROM d JOIN ta AS z ON 1 = 1",
			cols: ta, want: []bool{false}},
		{name: "a case variant read inside its own body is not a later one",
			cat:  foldCatalog(foldTable("C", oidUpper)),
			sql:  "WITH c AS (SELECT t.n AS n FROM ta AS t JOIN C AS k ON 1 = 1) SELECT q.n FROM c AS q",
			cols: ta, want: []bool{false}},
		{name: "poison behind a CTE reaches both spellings of a table",
			cat:  foldCatalog(foldTable("TA", oidUpper)),
			sql:  "WITH c AS (SELECT t.n AS n FROM TA AS t), d AS (SELECT q.n AS n FROM C AS q UNION ALL SELECT 1) SELECT z.n, w.n AS m FROM d JOIN ta AS z ON 1 = 1 JOIN TA AS w ON 1 = 1",
			cols: []dialect.ColumnDesc{col("n", oidTA, 2), col("m", oidUpper, 2)}, want: []bool{true, true}},
		{name: "server fold, not ASCII",
			sql:  "WITH a AS (SELECT q.n AS n FROM É AS q), é AS " + extendsTA + " SELECT a.n FROM a JOIN ta AS z ON 1 = 1",
			cols: ta, want: []bool{true}},
	}))
}

// On PostgreSQL a quoted variant is another CTE, so nothing is poisoned
// through it.
func TestAnalyze_PostgresCTENamesAreExact(t *testing.T) {
	n := []dialect.ColumnDesc{col("n", oidTA, 2)}
	runFoldCases(t, postgres.Profile{}, postgres.Frontend{}, []foldCase{
		{name: "hazardous body", cat: foldCatalog(foldTable("C", oidUpper)),
			sql:  `WITH c AS (SELECT t.n AS n FROM ta AS t), d AS (SELECT q.n AS n FROM "C" AS q UNION ALL SELECT 1) SELECT z.n FROM d JOIN ta AS z ON true`,
			cols: n, want: []bool{false}},
		{name: "later CTE", cat: foldCatalog(foldTable("C", oidUpper)),
			sql:  `WITH a AS (SELECT q.n AS n FROM "C" AS q), c AS (SELECT t.n AS n FROM ta AS t) SELECT z.n FROM a JOIN ta AS z ON true`,
			cols: n, want: []bool{false}},
		{name: "unquoted variant is the CTE",
			sql:  `WITH c AS (SELECT t.n AS n FROM ta AS t), d AS (SELECT q.n AS n FROM C AS q UNION ALL SELECT NULL) SELECT d.n FROM d JOIN ta AS z ON true`,
			cols: n, want: []bool{true}},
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
