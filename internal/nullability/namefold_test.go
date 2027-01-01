package nullability

import (
	"slices"
	"testing"

	"github.com/moznion/go-sqletch/internal/ast"
	"github.com/moznion/go-sqletch/internal/cache"
	"github.com/moznion/go-sqletch/internal/dialect"
	"github.com/moznion/go-sqletch/internal/dialect/mysql"
	"github.com/moznion/go-sqletch/internal/dialect/postgres"
	"github.com/moznion/go-sqletch/internal/dialect/sqlite"
	"github.com/moznion/go-sqletch/internal/template"
)

// Names are compared the way the ENGINE compares them (dialect.IdentFolds):
// a hazard (null extension, view, poison, second instance, ambiguity)
// lands on every relation a name MAY denote, while a non-null verdict
// needs the relation the name MUST denote. The engine side of these
// cases is TestNullabilityNameFold* in internal/e2e.

const (
	oidTA, oidTB, oidUpper, oidView = 10, 20, 30, 40
)

// foldTable has id and n NOT NULL, r nullable.
func foldTable(name string, oid uint32) cache.Table {
	return cache.Table{Name: name, OID: oid, Cols: []cache.Column{
		{Name: "id", Att: 1, NotNull: true},
		{Name: "n", Att: 2, NotNull: true},
		{Name: "r", Att: 3},
	}}
}

func foldCatalog(extra ...cache.Table) *cache.Catalog {
	return &cache.Catalog{Inheritance: cache.InheritanceVersion, Tables: append([]cache.Table{foldTable("ta", oidTA), foldTable("tb", oidTB)}, extra...)}
}

func analyzeFold(t *testing.T, p dialect.LexerProfile, fe dialect.Frontend, c *cache.Catalog, sql string, cols []dialect.ColumnDesc) []bool {
	t.Helper()
	f, diags := template.NewScanner(p).ScanFile("t.sql", []byte("-- name: Q :many\n"+sql+"\n"))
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
	return Analyze(p, tree, rs[0], dialect.Desc{Columns: cols}, c, nil)
}

type foldCase struct {
	name string
	cat  *cache.Catalog
	sql  string
	cols []dialect.ColumnDesc
	want []bool // nullable
}

func runFoldCases(t *testing.T, p dialect.LexerProfile, fe dialect.Frontend, cases []foldCase) {
	t.Helper()
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c := tc.cat
			if c == nil {
				c = foldCatalog()
			}
			assertNullable(t, analyzeFold(t, p, fe, c, tc.sql, tc.cols), tc.want)
			// The verdict must not depend on catalog order: two tables
			// sharing a "may" key are never collapsed into one.
			rev := &cache.Catalog{Inheritance: cache.InheritanceVersion, Tables: slices.Clone(c.Tables)}
			slices.Reverse(rev.Tables)
			assertNullable(t, analyzeFold(t, p, fe, rev, tc.sql, tc.cols), tc.want)
		})
	}
}

// trustedNames is the MySQL profile without the check that the parse tree
// confirms a reported source (named_provenance_test.go).
type trustedNames struct{ mysql.Profile }

func (trustedNames) NamedProvenance() bool { return false }

// runMySQLHazardCases also runs the cases without that check: it rejects
// many of them too, which would hide a hazard that is no longer tracked.
func runMySQLHazardCases(t *testing.T, cases []foldCase) {
	t.Helper()
	runFoldCases(t, mysql.Profile{}, mysql.Frontend{}, cases)
	t.Run("hazards alone", func(t *testing.T) { runFoldCases(t, trustedNames{}, mysql.Frontend{}, cases) })
}

// A CTE whose n is tb.n null-extended.
const extendedBody = "(SELECT y.n AS n FROM ta AS x LEFT JOIN tb AS y ON y.id = x.r)"

// caseVariantHazards hold on every dialect that can treat the variants as
// one name.
func caseVariantHazards() []foldCase {
	view := foldTable("vw", oidView)
	view.IsView = true
	n := []dialect.ColumnDesc{col("n", oidTB, 2)}
	return []foldCase{
		{name: "table on the null side",
			sql:  "SELECT y.n FROM ta AS x LEFT JOIN TA AS y ON y.id = x.r",
			cols: []dialect.ColumnDesc{col("n", oidTA, 2)}, want: []bool{true}},
		{name: "table in a null-extended derived table",
			sql:  "SELECT y.n FROM ta AS x LEFT JOIN (SELECT z.n AS n, z.id AS id FROM TA AS z) AS y ON y.id = x.r",
			cols: []dialect.ColumnDesc{col("n", oidTA, 2)}, want: []bool{true}},
		{name: "CTE",
			sql:  "WITH c AS " + extendedBody + " SELECT q.n FROM C AS q JOIN tb AS z ON 1 = 1",
			cols: n, want: []bool{true}},
		{name: "CTE inside a CTE body",
			sql:  "WITH c AS " + extendedBody + ", d AS (SELECT i.n AS n FROM C AS i) SELECT q.n FROM d AS q JOIN tb AS z ON 1 = 1",
			cols: n, want: []bool{true}},
		{name: "CTE named like a table",
			sql:  "WITH ta AS " + extendedBody + " SELECT q.n FROM TA AS q JOIN tb AS z ON 1 = 1",
			cols: n, want: []bool{true}},
		{name: "view", cat: foldCatalog(view),
			sql:  "SELECT v.n FROM VW AS v JOIN tb AS z ON 1 = 1",
			cols: n, want: []bool{true}},
		{name: "poisoned table",
			sql:  "SELECT z.n FROM tb AS z JOIN (SELECT a.n AS n FROM TB AS a UNION SELECT b.r FROM ta AS b) AS d ON 1 = 1",
			cols: n, want: []bool{true}},
		{name: "second instance defeats IS NOT NULL",
			sql:  "SELECT y.r FROM ta AS x JOIN TA AS y ON 1 = 1 WHERE x.r IS NOT NULL",
			cols: []dialect.ColumnDesc{col("r", oidTA, 3)}, want: []bool{true}},
		{name: "ambiguous bare column",
			sql:  "SELECT x.r FROM ta AS x JOIN TB AS y USING (r) WHERE r IS NOT NULL",
			cols: []dialect.ColumnDesc{col("r", oidTA, 3)}, want: []bool{true}},
	}
}

// mergedBareColumn: USING merges the null-extended tu.R with a column of a
// relation the catalog does not describe, so the bare `r` filters the
// merged value, not tu.R.
func mergedBareColumn() []foldCase {
	tu := foldTable("tu", oidUpper)
	tu.Cols[2].Name = "R"
	r := []dialect.ColumnDesc{col("R", oidUpper, 3)}
	return []foldCase{
		{name: "bare column merged with a derived table", cat: foldCatalog(tu),
			sql:  "SELECT y.R FROM (SELECT x.id AS r FROM ta AS x) AS d LEFT JOIN tu AS y USING (r) WHERE r IS NOT NULL",
			cols: r, want: []bool{true}},
		{name: "bare column merged with a CTE", cat: foldCatalog(tu),
			sql:  "WITH c AS (SELECT x.id AS r FROM ta AS x) SELECT y.R FROM c LEFT JOIN tu AS y USING (r) WHERE r IS NOT NULL",
			cols: r, want: []bool{true}},
		{name: "bare column merged with a case variant of a CTE", cat: foldCatalog(tu),
			sql:  "WITH c AS (SELECT x.id AS r FROM ta AS x) SELECT y.R FROM C LEFT JOIN tu AS y USING (r) WHERE r IS NOT NULL",
			cols: r, want: []bool{true}},
		{name: "bare column merged with a relation unknown to the catalog", cat: foldCatalog(tu),
			sql:  "SELECT y.R FROM zz LEFT JOIN tu AS y USING (r) WHERE r IS NOT NULL",
			cols: r, want: []bool{true}},
		{name: "qualified column beside a derived table", cat: foldCatalog(tu),
			sql:  "SELECT y.R FROM (SELECT x.id AS r FROM ta AS x) AS d LEFT JOIN tu AS y USING (r) WHERE y.r IS NOT NULL",
			cols: r, want: []bool{false}},
	}
}

func TestAnalyze_SQLiteNameFold(t *testing.T) {
	runFoldCases(t, sqlite.Profile{}, sqlite.Frontend{}, slices.Concat(caseVariantHazards(), mergedBareColumn(), []foldCase{
		// SQLite names one relation in every spelling, so grants fold too.
		{name: "table grants",
			sql:  "SELECT x.n FROM TA AS x",
			cols: []dialect.ColumnDesc{col("n", oidTA, 2)}, want: []bool{false}},
		{name: "CTE hides the table",
			sql: "WITH TB AS (SELECT x.n AS n FROM ta AS x) SELECT q.n, q.n AS m FROM tb AS q",
			// tb is never read: a column attributed to it is unaccounted for.
			cols: []dialect.ColumnDesc{col("n", oidTA, 2), col("m", oidTB, 2)}, want: []bool{false, true}},
		{name: "CTE referenced from a derived table",
			sql:  "WITH c AS " + extendedBody + " SELECT q.n FROM (SELECT w.n FROM C AS w) AS q",
			cols: []dialect.ColumnDesc{col("n", oidTB, 2)}, want: []bool{true}},
		{name: "IS NOT NULL",
			sql:  "SELECT x.r FROM ta AS x WHERE X.R IS NOT NULL",
			cols: []dialect.ColumnDesc{col("r", oidTA, 3)}, want: []bool{false}},
		{name: "IS NOT NULL through the table name",
			sql:  "SELECT ta.r FROM ta WHERE TA.R IS NOT NULL",
			cols: []dialect.ColumnDesc{col("r", oidTA, 3)}, want: []bool{false}},
		{name: "bare IS NOT NULL",
			sql:  "SELECT x.r FROM ta AS x WHERE R IS NOT NULL",
			cols: []dialect.ColumnDesc{col("r", oidTA, 3)}, want: []bool{false}},
		{name: "bare column merged with a derived table, table spelled apart",
			sql:  "SELECT y.r FROM (SELECT x.id AS r FROM ta AS x) AS d LEFT JOIN TB AS y USING (r) WHERE r IS NOT NULL",
			cols: []dialect.ColumnDesc{col("r", oidTB, 3)}, want: []bool{true}},
		{name: "bare column merged with a table-valued function",
			cat:  foldCatalog(cache.Table{Name: "tk", OID: oidUpper, Cols: []cache.Column{{Name: "VALUE", Att: 1}}}),
			sql:  "SELECT y.VALUE FROM json_each('[1]') AS j LEFT JOIN tk AS y USING (value) WHERE value IS NOT NULL",
			cols: []dialect.ColumnDesc{col("VALUE", oidUpper, 1)}, want: []bool{true}},
		{name: "strict aggregate",
			sql:  "SELECT max(X.N) AS s FROM TA AS x GROUP BY x.id",
			cols: []dialect.ColumnDesc{{Name: "s"}}, want: []bool{false}},
		// The fold is ASCII-only: `É` is another table.
		{name: "non-ASCII case variants are distinct",
			cat:  &cache.Catalog{Inheritance: cache.InheritanceVersion, Tables: []cache.Table{foldTable("é", oidTA), foldTable("É", oidUpper)}},
			sql:  "SELECT x.n, y.n AS m FROM é AS x LEFT JOIN É AS y ON y.id = x.r",
			cols: []dialect.ColumnDesc{col("n", oidTA, 2), col("m", oidUpper, 2)}, want: []bool{false, true}},
	}))
}

func TestAnalyze_MySQLNameFold(t *testing.T) {
	upper := func(name string) *cache.Catalog { return foldCatalog(foldTable(name, oidUpper)) }
	view := foldTable("vw", oidView)
	view.IsView = true
	upperCol := foldTable("tu", oidUpper)
	upperCol.Cols[2].Name = "R"
	noR := foldTable("tv", oidView)
	noR.Cols = noR.Cols[:2]
	runMySQLHazardCases(t, slices.Concat(caseVariantHazards(), mergedBareColumn(), []foldCase{
		{name: "exact spelling grants",
			sql:  "SELECT x.n FROM ta AS x",
			cols: []dialect.ColumnDesc{col("n", oidTA, 2)}, want: []bool{false}},
		// Whether `TA` is `ta` depends on lower_case_table_names.
		{name: "case variant never grants",
			sql:  "SELECT x.n FROM TA AS x",
			cols: []dialect.ColumnDesc{col("n", oidTA, 2)}, want: []bool{true}},
		{name: "case variant never grants an aggregate",
			sql:  "SELECT sum(x.n) AS s FROM TA AS x GROUP BY x.id",
			cols: []dialect.ColumnDesc{{Name: "s"}}, want: []bool{true}},
		{name: "case variant never grants IS NOT NULL",
			sql:  "SELECT x.r FROM TA AS x WHERE x.r IS NOT NULL",
			cols: []dialect.ColumnDesc{col("r", oidTA, 3)}, want: []bool{true}},
		{name: "both spellings exist", cat: upper("TA"),
			sql:  "SELECT z.n, y.n AS m, w.n AS k FROM tb AS z LEFT JOIN TA AS y ON y.id = z.r JOIN ta AS w ON 1 = 1",
			cols: []dialect.ColumnDesc{col("n", oidTB, 2), col("m", oidUpper, 2), col("k", oidTA, 2)}, want: []bool{false, true, true}},
		{name: "exact one of two spellings grants", cat: upper("TA"),
			sql:  "SELECT x.n, x.n AS m FROM TA AS x",
			cols: []dialect.ColumnDesc{col("n", oidUpper, 2), col("m", oidTA, 2)}, want: []bool{false, true}},
		{name: "CTE hides the table of its spelling",
			sql:  "WITH ta AS (SELECT y.n AS n FROM tb AS y) SELECT q.n, q.n AS m FROM ta AS q",
			cols: []dialect.ColumnDesc{col("n", oidTB, 2), col("m", oidTA, 2)}, want: []bool{false, true}},
		// `C` is a table under lower_case_table_names=0: a CTE `c` must
		// not hide its null extension.
		{name: "CTE never hides a case variant", cat: upper("C"),
			sql:  "WITH a AS (SELECT i.n AS n FROM C AS i), c AS (SELECT 1 AS n) SELECT q.n FROM a JOIN tb AS x ON 1 = 1 LEFT JOIN C AS q ON q.id = x.r",
			cols: []dialect.ColumnDesc{col("n", oidUpper, 2)}, want: []bool{true}},
		{name: "case variant of a CTE never grants its body", cat: upper("C"),
			sql:  "WITH c AS (SELECT t.n AS n FROM tb AS t) SELECT q.n, q.n AS m FROM C AS q",
			cols: []dialect.ColumnDesc{col("n", oidTB, 2), col("m", oidUpper, 2)}, want: []bool{true, true}},
		// Under lower_case_table_names=1 the inner `C` is what `c` names.
		{name: "inner case-variant CTE",
			sql:  "WITH c AS (SELECT t.n AS n FROM tb AS t) SELECT d.n FROM (WITH C AS " + extendedBody + " SELECT q.n FROM c AS q) AS d JOIN tb AS z ON 1 = 1",
			cols: []dialect.ColumnDesc{col("n", oidTB, 2)}, want: []bool{true}},
		// Under lower_case_table_names=0 `c` still names the outer one.
		{name: "outer CTE behind a case variant",
			sql:  "WITH c AS " + extendedBody + " SELECT d.n FROM (WITH C AS (SELECT t.n AS n FROM tb AS t) SELECT q.n FROM c AS q) AS d JOIN tb AS z ON 1 = 1",
			cols: []dialect.ColumnDesc{col("n", oidTB, 2)}, want: []bool{true}},
		{name: "ambiguous case-variant CTE names never grant",
			sql:  "WITH c AS (SELECT t.n AS n FROM tb AS t) SELECT d.n FROM (WITH C AS (SELECT u.n AS n FROM ta AS u) SELECT q.n FROM c AS q) AS d",
			cols: []dialect.ColumnDesc{col("n", oidTB, 2)}, want: []bool{true}},
		{name: "inner CTE of the same spelling replaces the outer",
			sql:  "WITH c AS " + extendedBody + " SELECT d.n FROM (WITH c AS (SELECT t.n AS n FROM tb AS t) SELECT q.n FROM c AS q) AS d",
			cols: []dialect.ColumnDesc{col("n", oidTB, 2)}, want: []bool{false}},
		// A hazard reaches every table and CTE the name may denote, never
		// only the first or only the certain one.
		{name: "poison reaches both spellings", cat: upper("TA"),
			sql:  "SELECT z.n FROM ta AS z JOIN (SELECT a.n AS n FROM ta AS a UNION SELECT b.r FROM tb AS b) AS d ON 1 = 1",
			cols: []dialect.ColumnDesc{col("n", oidTA, 2)}, want: []bool{true}},
		{name: "view beside a table of the other spelling", cat: foldCatalog(view, foldTable("VW", oidUpper)),
			sql:  "SELECT v.n FROM vw AS v JOIN tb AS z ON 1 = 1",
			cols: []dialect.ColumnDesc{col("n", oidTB, 2)}, want: []bool{true}},
		{name: "second instance behind a case variant of a CTE",
			sql:  "WITH c AS (SELECT y.r AS r FROM ta AS y) SELECT q.r FROM C AS q JOIN ta AS x ON 1 = 1 WHERE x.r IS NOT NULL",
			cols: []dialect.ColumnDesc{col("r", oidTA, 3)}, want: []bool{true}},
		{name: "poison behind a case variant of a CTE",
			sql:  "WITH c AS (SELECT y.n AS n FROM ta AS y UNION SELECT b.r FROM tb AS b) SELECT q.n FROM C AS q JOIN ta AS x ON 1 = 1",
			cols: []dialect.ColumnDesc{col("n", oidTA, 2)}, want: []bool{true}},
		// Under lower_case_table_names=1 `C` is the CTE, whose r is merged.
		{name: "bare column merged with a CTE or the table spelled apart",
			cat:  foldCatalog(upperCol, cache.Table{Name: "C", OID: oidView, Cols: []cache.Column{{Name: "id", Att: 1}}}),
			sql:  "WITH c AS (SELECT x.id AS r FROM ta AS x) SELECT y.R FROM C LEFT JOIN tu AS y USING (r) WHERE r IS NOT NULL",
			cols: []dialect.ColumnDesc{col("R", oidUpper, 3)}, want: []bool{true}},
		// Column names fold under every configuration.
		{name: "IS NOT NULL column fold",
			sql:  "SELECT x.r FROM ta AS x WHERE x.R IS NOT NULL",
			cols: []dialect.ColumnDesc{col("r", oidTA, 3)}, want: []bool{false}},
		{name: "ambiguous bare column spelled apart", cat: foldCatalog(upperCol),
			sql:  "SELECT x.r FROM ta AS x RIGHT JOIN tu AS y USING (r) WHERE r IS NOT NULL",
			cols: []dialect.ColumnDesc{col("r", oidTA, 3)}, want: []bool{true}},
		// `TV` may be `tv`, which has no r, or `TV`, which has one: every table
		// the name may denote counts, not only the first.
		{name: "ambiguous bare column in one of two spellings", cat: foldCatalog(noR, foldTable("TV", oidUpper)),
			sql:  "SELECT x.r FROM ta AS x RIGHT JOIN TV AS y USING (r) WHERE r IS NOT NULL",
			cols: []dialect.ColumnDesc{col("r", oidTA, 3)}, want: []bool{true}},
		{name: "case-variant qualifier never grants",
			sql:  "SELECT x.r FROM ta AS x WHERE X.r IS NOT NULL",
			cols: []dialect.ColumnDesc{col("r", oidTA, 3)}, want: []bool{true}},
		{name: "server fold, not ASCII",
			cat:  &cache.Catalog{Inheritance: cache.InheritanceVersion, Tables: []cache.Table{foldTable("é", oidTA)}},
			sql:  "SELECT y.n FROM é AS x LEFT JOIN É AS y ON y.id = x.r",
			cols: []dialect.ColumnDesc{col("n", oidTA, 2)}, want: []bool{true}},
	}))
}

// A qualified name disables narrowing on MySQL and SQLite before any
// lookup, so the schema half of the rule is pinned on the lookup itself.
func TestNameKeys_QualifiedTable(t *testing.T) {
	ta, other := foldTable("ta", oidTA), foldTable("ta", oidUpper)
	ta.Schema, other.Schema = "db", "aux"
	k := newNameKeys(mysql.Profile{}, &cache.Catalog{Inheritance: cache.InheritanceVersion, Tables: []cache.Table{other, ta}})
	for _, tc := range []struct {
		schema  string
		certain bool
	}{{"db", true}, {"DB", false}} {
		certain, may := k.tables(tc.schema, "ta")
		if len(may) != 1 || may[0].OID != oidTA || (certain != nil) != tc.certain {
			t.Errorf("%s.ta: certain %v, may %v", tc.schema, certain, may)
		}
	}
}

// An inner CTE replaces an outer one only when both are one name under
// every configuration. SQLite's frontend refuses a nested WITH, so its
// half is pinned on the environment itself.
func TestNameKeys_CTEReplacement(t *testing.T) {
	for _, tc := range []struct {
		profile dialect.LexerProfile
		visible int
	}{{sqlite.Profile{}, 1}, {mysql.Profile{}, 2}} {
		k, env := newNameKeys(tc.profile, nil), cteEnv{visible: map[string][]*cteBinding{}}
		k.bind(env, &cteBinding{def: dialect.CTEDef{Name: "c"}})
		k.bind(env, &cteBinding{def: dialect.CTEDef{Name: "C"}})
		bs, hidden := k.ctes(env, dialect.RelRef{Table: "c"})
		if len(bs) != tc.visible || !hidden || bs[0].def.Name != "C" {
			t.Errorf("%T: visible %+v, hidden %v", tc.profile, bs, hidden)
		}
	}
}

// PostgreSQL compares the names its facade yields exactly: a quoted
// variant is another relation, CTE or column.
func TestAnalyze_PostgresNamesAreExact(t *testing.T) {
	quotedCol := foldTable("tu", oidUpper)
	quotedCol.Cols[2].Name = "R"
	runFoldCases(t, postgres.Profile{}, postgres.Frontend{}, []foldCase{
		{name: "table", cat: foldCatalog(foldTable("TA", oidUpper)),
			sql:  `SELECT x.n, y.n AS m FROM ta AS x LEFT JOIN "TA" AS y ON y.id = x.r`,
			cols: []dialect.ColumnDesc{col("n", oidTA, 2), col("m", oidUpper, 2)}, want: []bool{false, true}},
		{name: "unquoted table",
			sql:  "SELECT y.n FROM ta AS x LEFT JOIN TA AS y ON y.id = x.r",
			cols: []dialect.ColumnDesc{col("n", oidTA, 2)}, want: []bool{true}},
		{name: "CTE", cat: foldCatalog(foldTable("C", oidUpper)),
			sql:  `WITH c AS ` + extendedBody + ` SELECT q.n, z.n AS m FROM "C" AS q JOIN tb AS z ON 1 = 1`,
			cols: []dialect.ColumnDesc{col("n", oidUpper, 2), col("m", oidTB, 2)}, want: []bool{false, false}},
		{name: "column", cat: foldCatalog(quotedCol),
			sql:  `SELECT x.r, y."R" FROM ta AS x JOIN tu AS y ON 1 = 1 WHERE r IS NOT NULL`,
			cols: []dialect.ColumnDesc{col("r", oidTA, 3), col("R", oidUpper, 3)}, want: []bool{false, true}},
		{name: "same table name in two schemas",
			cat: &cache.Catalog{Inheritance: cache.InheritanceVersion, Tables: []cache.Table{
				{Schema: "aux", Name: "ta", OID: oidUpper, Cols: foldTable("", 0).Cols},
				{Schema: "public", Name: "ta", OID: oidTA, Cols: foldTable("", 0).Cols},
			}},
			sql:  "SELECT x.n, y.n AS m FROM ta AS x LEFT JOIN aux.ta AS y ON y.id = x.r",
			cols: []dialect.ColumnDesc{col("n", oidTA, 2), col("m", oidUpper, 2)}, want: []bool{false, true}},
	})
}
