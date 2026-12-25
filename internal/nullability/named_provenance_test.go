package nullability

import (
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/moznion/go-sqletch/internal/ast"
	"github.com/moznion/go-sqletch/internal/cache"
	"github.com/moznion/go-sqletch/internal/dialect"
	"github.com/moznion/go-sqletch/internal/dialect/mysql"
	"github.com/moznion/go-sqletch/internal/dialect/postgres"
	"github.com/moznion/go-sqletch/internal/dialect/sqlite"
)

const oidTC, oidTK = 50, 60

// MySQL reports a column read through a derived table or CTE by names: the
// output name, and a table that can be the name of a CTE or an alias. The
// described columns below are what MySQL 8.4 reports for each query; the
// server side is TestMySQLNullabilitySoundnessAdversarial in internal/e2e.

func TestAnalyze_MySQLRenamedOutputNeverNarrows(t *testing.T) {
	ta, tb := []dialect.ColumnDesc{col("n", oidTA, 2)}, []dialect.ColumnDesc{col("n", oidTB, 2)}
	null := []bool{true}
	runFoldCases(t, mysql.Profile{}, mysql.Frontend{}, []foldCase{
		{name: "renamed in a derived table", cols: ta, want: null,
			sql: "SELECT d.n FROM (SELECT DISTINCT x.r AS n FROM ta AS x) AS d"},
		{name: "read by a bare name", cols: ta, want: null,
			sql: "SELECT n FROM (SELECT DISTINCT x.r AS n FROM ta AS x) AS d"},
		{name: "read by a bare name that a clean derived table also has", cols: ta, want: null,
			sql: "SELECT n FROM (SELECT DISTINCT x.r AS n FROM ta AS x) AS d LEFT JOIN (SELECT DISTINCT y.n FROM ta AS y) AS e USING (n)"},
		{name: "read in parentheses", cols: ta, want: null,
			sql: "SELECT (d.n) FROM (SELECT DISTINCT x.r AS n FROM ta AS x) AS d"},
		{name: "read through a unary plus", cols: ta, want: null,
			sql: "SELECT +d.n FROM (SELECT DISTINCT x.r AS n FROM ta AS x) AS d"},
		{name: "renamed from a bare name", cols: ta, want: null,
			sql: "SELECT d.n FROM (SELECT DISTINCT r AS n FROM ta) AS d"},
		{name: "renamed from an expression", cols: ta, want: null,
			sql: "SELECT d.n FROM (SELECT DISTINCT (SELECT x.r) AS n FROM ta AS x) AS d"},
		{name: "renamed two levels down", cols: ta, want: null,
			sql: "SELECT d.n FROM (SELECT DISTINCT e.n FROM (SELECT DISTINCT x.r AS n FROM ta AS x) AS e) AS d"},
		{name: "renamed twice", cols: ta, want: null,
			sql: "SELECT d.n FROM (SELECT DISTINCT e.id AS n FROM (SELECT DISTINCT x.r AS id FROM ta AS x) AS e) AS d"},
		{name: "renamed in a CTE", cols: ta, want: null,
			sql: "WITH d AS (SELECT DISTINCT x.r AS n FROM ta AS x) SELECT d.n FROM d"},
		{name: "CTE column list", cols: ta, want: null,
			sql: "WITH d(n) AS (SELECT DISTINCT x.r FROM ta AS x) SELECT d.n FROM d"},
		{name: "CTE column list over a star", cols: ta, want: null,
			sql: "WITH d(id, r, n) AS (SELECT DISTINCT * FROM ta AS x) SELECT d.n FROM d"},
		// The merged n comes first: the server's columns are n, k, id, r.
		{name: "CTE column list over a star that reorders", cols: ta, want: null,
			sql: "WITH d(a, n, c, e) AS (SELECT DISTINCT * FROM (SELECT DISTINCT x.r AS k, x.n FROM ta AS x) AS q JOIN ta AS y USING (n)) SELECT d.n FROM d"},
		{name: "LATERAL column list", cols: ta, want: null,
			sql: "SELECT l.n FROM tb AS y JOIN LATERAL (SELECT DISTINCT x.r FROM ta AS x) AS l(n) ON 1 = 1"},
		{name: "outer column of a LATERAL", cols: ta, want: null,
			sql: "SELECT l.n FROM ta AS y JOIN LATERAL (SELECT DISTINCT y.r AS n FROM tb AS x) AS l ON 1 = 1"},
		{name: "star at the statement", cols: ta, want: null,
			sql: "SELECT * FROM (SELECT DISTINCT x.r AS n FROM ta AS x) AS d"},
		{name: "star in the body", cols: ta, want: null,
			sql: "SELECT d.n FROM (SELECT DISTINCT * FROM (SELECT DISTINCT x.r AS n FROM ta AS x) AS e) AS d"},
		{name: "table part is a CTE's name", cols: tb, want: null,
			sql: "WITH tb AS (SELECT DISTINCT x.id, NULLIF(1, 1) AS n FROM tb AS x), d AS (SELECT DISTINCT tb.n FROM tb) SELECT d.n FROM d"},
		{name: "table part is a derived table's alias", cols: tb, want: null,
			sql: "SELECT q.n FROM (SELECT tb.n FROM (SELECT DISTINCT x.id, NULLIF(1, 1) AS n FROM ta AS x) AS tb) AS q JOIN tb AS z ON 1 = 1"},
		{name: "table part is a table's alias", cols: tb, want: null,
			sql: "SELECT d.n FROM (SELECT tb.r AS n FROM ta AS tb) AS d JOIN tb AS z ON 1 = 1"},
		{name: "table part is the name of a CTE with a set operation", cols: tb, want: null,
			sql: "WITH d AS (WITH tb AS (SELECT x.n FROM ta AS x UNION ALL SELECT y.r FROM ta AS y) SELECT DISTINCT tb.n FROM tb) SELECT d.n FROM d JOIN tb AS z ON 1 = 1"},
		{name: "CTE that only may be the one read", cols: ta, want: null, cat: foldCatalog(foldTable("C", oidUpper)),
			sql: "WITH c AS (SELECT DISTINCT x.n FROM ta AS x), d AS (SELECT DISTINCT q.n FROM C AS q) SELECT d.n FROM d JOIN ta AS z ON 1 = 1"},
		// Under lower_case_table_names=0 `c` is the outer CTE.
		{name: "one of two CTEs spelled apart", cols: ta, want: null,
			sql: "WITH c AS (SELECT DISTINCT x.r AS n FROM ta AS x), d AS (WITH C AS (SELECT DISTINCT x.n FROM ta AS x) SELECT DISTINCT q.n FROM c AS q) SELECT d.n FROM d JOIN ta AS z ON 1 = 1"},
		{name: "one of two aliases spelled apart", cols: ta, want: null,
			sql: "SELECT d.n FROM (SELECT DISTINCT x.r AS n FROM ta AS x) AS d JOIN ta AS D ON 1 = 1"},
		{name: "table that may be one of two", cols: ta, want: null, cat: foldCatalog(foldTable("TA", oidUpper)),
			sql: "SELECT d.n FROM (SELECT DISTINCT x.n FROM Ta AS x) AS d JOIN ta AS z ON 1 = 1"},
		{name: "case-variant qualifier in the body", cols: ta, want: null,
			sql: "SELECT l.n FROM ta AS X JOIN LATERAL (SELECT DISTINCT X.n FROM ta AS x) AS l ON 1 = 1"},
		{name: "case-variant qualifier at the statement", cols: ta, want: null,
			sql: "SELECT D.n FROM (SELECT DISTINCT x.r AS n FROM ta AS x) AS d"},
	})
}

func TestAnalyze_MySQLPassedThroughOutputNarrows(t *testing.T) {
	ta := []dialect.ColumnDesc{col("n", oidTA, 2)}
	keeps := []bool{false}
	const all = "id, n, r"
	tk := cache.Table{Name: "tk", OID: oidTK, Cols: []cache.Column{{Name: "id", Att: 1, NotNull: true}, {Name: "k", Att: 2, NotNull: true}}}
	star := func(oid uint32) []dialect.ColumnDesc {
		return []dialect.ColumnDesc{col("id", oid, 1), col("n", oid, 2), col("r", oid, 3)}
	}
	runFoldCases(t, mysql.Profile{}, mysql.Frontend{}, []foldCase{
		{name: "derived table", cols: ta, want: keeps,
			sql: "SELECT d.n FROM (SELECT DISTINCT x.n FROM ta AS x) AS d"},
		{name: "read by a bare name", cols: ta, want: keeps,
			sql: "SELECT n FROM (SELECT DISTINCT n FROM ta) AS d"},
		{name: "renamed at the statement", cols: []dialect.ColumnDesc{col("m", oidTA, 2)}, want: keeps,
			sql: "SELECT (d.n) AS m FROM (SELECT DISTINCT x.n FROM ta AS x) AS d"},
		{name: "in another case", cols: ta, want: keeps,
			sql: "SELECT d.N AS n FROM (SELECT DISTINCT x.N AS n FROM ta AS x) AS d"},
		// Under lower_case_table_names=1.
		{name: "case-variant qualifier at the statement", cols: ta, want: keeps,
			sql: "SELECT D.n FROM (SELECT DISTINCT x.n FROM ta AS x) AS d"},
		{name: "case-variant table with one candidate", cols: ta, want: keeps,
			sql: "SELECT d.n FROM (SELECT DISTINCT x.n FROM TA AS x) AS d JOIN ta AS z ON 1 = 1"},
		{name: "beside a renamed column", want: []bool{false, true},
			cols: []dialect.ColumnDesc{col("n", oidTA, 2), col("id", oidTA, 1)},
			sql:  "SELECT d.n, d.id FROM (SELECT DISTINCT x.n, x.r AS id FROM ta AS x) AS d"},
		{name: "beside an expression", cols: ta, want: keeps,
			sql: "SELECT d.n FROM (SELECT x.n, count(*) AS c FROM ta AS x GROUP BY x.n) AS d"},
		{name: "renamed and renamed back", cols: ta, want: keeps,
			sql: "SELECT d.n FROM (SELECT DISTINCT e.m AS n FROM (SELECT DISTINCT x.n AS m FROM ta AS x) AS e) AS d"},
		{name: "chained CTEs", cols: ta, want: keeps,
			sql: "WITH a AS (SELECT DISTINCT x.n FROM ta AS x), b AS (SELECT DISTINCT a.n FROM a) SELECT b.n FROM b JOIN b AS c ON 1 = 1"},
		{name: "CTE column list", cols: ta, want: keeps,
			sql: "WITH d(k, n) AS (SELECT DISTINCT x.id, x.n FROM ta AS x) SELECT d.n FROM d"},
		{name: "CTE column list over a star", cols: ta, want: keeps,
			sql: "WITH d(k, n, m) AS (SELECT DISTINCT * FROM ta) SELECT d.n FROM d"},
		{name: "LATERAL column list", cols: ta, want: keeps,
			sql: "SELECT l.n FROM tb AS y JOIN LATERAL (SELECT DISTINCT x.n FROM ta AS x) AS l(n) ON 1 = 1"},
		{name: "column merged in the body", cols: ta, want: keeps,
			sql: "SELECT d.n FROM (SELECT DISTINCT n FROM ta LEFT JOIN tb USING (n)) AS d"},
		{name: "column merged with one of a derived table", cols: ta, want: keeps,
			sql: "SELECT d.n FROM (SELECT DISTINCT n FROM ta LEFT JOIN (SELECT 1 AS n) AS e USING (n)) AS d"},
		{name: "CTE wrapping the table of its name", cols: ta, want: keeps,
			sql: "WITH ta AS (SELECT DISTINCT x.n FROM ta AS x) SELECT ta.n FROM ta"},
		{name: "table beside a renaming body over it", cols: ta, want: keeps,
			sql: "SELECT z.n FROM ta AS z JOIN (SELECT x.r AS n, count(*) AS c FROM ta AS x GROUP BY x.r) AS d ON d.n = z.id"},
		{name: "table read by a bare name beside a renaming body", cols: []dialect.ColumnDesc{col("id", oidTA, 1)}, want: keeps,
			sql: "SELECT id FROM ta AS z JOIN (SELECT DISTINCT x.r AS n FROM ta AS x) AS d ON d.n = z.id"},
		{name: "bare name merged with a derived table's", cols: []dialect.ColumnDesc{col("id", oidTB, 1)}, want: keeps,
			sql: "SELECT id FROM tb AS z JOIN (SELECT DISTINCT x.id FROM ta AS x) AS d USING (id)"},
		{name: "bare name merged from two derived tables", cols: []dialect.ColumnDesc{col("id", oidTB, 1)}, want: keeps,
			sql: "SELECT id FROM (SELECT DISTINCT y.id FROM tb AS y) AS z JOIN (SELECT DISTINCT x.id FROM ta AS x) AS d USING (id)"},
		{name: "stars", want: []bool{false, false, true, true, false},
			cols: append(star(oidTA), col("n", oidTA, 2), col("id", oidTA, 1)),
			sql:  "SELECT * FROM ta AS z JOIN (SELECT DISTINCT x.r AS n, x.id FROM ta AS x) AS d ON 1 = 1"},
		{name: "star of one relation and an item", want: []bool{false, false, true, true, false},
			cols: append(star(oidTA), col("k", oidTA, 2), col("n", oidTB, 2)),
			sql:  "SELECT e.*, d.n AS k, y.n FROM (SELECT DISTINCT * FROM ta) AS e JOIN (SELECT DISTINCT x.r AS n FROM ta AS x) AS d ON 1 = 1 JOIN tb AS y ON 1 = 1"},
		{name: "star over two bodies sharing names", want: []bool{false, false, true, false, false, true},
			cols: append(star(oidTA), star(oidTB)...),
			sql:  "SELECT * FROM (SELECT DISTINCT " + all + " FROM ta) AS d JOIN (SELECT DISTINCT " + all + " FROM tb) AS e ON 1 = 1"},
		{name: "stars over bodies sharing names and one with a set operation", want: []bool{false, false, true, false, false, true, true},
			cat:  foldCatalog(foldTable("tc", oidTC)),
			cols: append(append(star(oidTA), star(oidTB)...), dialect.ColumnDesc{Name: "v"}),
			sql:  "SELECT * FROM (SELECT DISTINCT " + all + " FROM ta) AS d JOIN (SELECT DISTINCT " + all + " FROM tb) AS e ON 1 = 1 JOIN (SELECT x.n AS v FROM tc AS x UNION ALL SELECT x.r FROM tc AS x) AS u ON 1 = 1"},
		{name: "stars over bodies sharing names and unnamed expressions", want: []bool{false, true, true, false},
			cols: []dialect.ColumnDesc{col("n", oidTA, 2), {Name: "1 + 1"}, {Name: "2 + 2"}, col("n", oidTB, 2)},
			sql:  "SELECT * FROM (SELECT DISTINCT n, 1 + 1, 2 + 2 FROM ta) AS d JOIN (SELECT DISTINCT n FROM tb) AS e ON 1 = 1"},
		{name: "star beside a set operation", want: []bool{false, false, true, true},
			cols: append(star(oidTB), dialect.ColumnDesc{Name: "v"}),
			sql:  "SELECT * FROM tb AS z JOIN (SELECT x.n AS v FROM ta AS x UNION ALL SELECT x.r FROM ta AS x) AS d ON 1 = 1"},
		// A merged column makes the star's columns fewer than the relations'.
		{name: "star with a merged column", want: []bool{true, false, true, false},
			cols: append(star(oidTC), col("k", oidTK, 2)), cat: foldCatalog(foldTable("tc", oidTC), tk),
			sql: "SELECT * FROM tc AS z JOIN (SELECT DISTINCT x.id, x.k FROM tk AS x) AS d USING (id)"},
		{name: "star with a merged column of two tables", want: []bool{false, false, true, false, true, true},
			cols: append(star(oidTA), col("n", oidTB, 2), col("r", oidTB, 3), dialect.ColumnDesc{Name: "one"}),
			sql:  "SELECT * FROM ta AS z JOIN tb AS y USING (id) JOIN (SELECT DISTINCT 1 AS one) AS d ON 1 = 1"},
		// The merged n comes first, k second.
		{name: "star over a body whose star reorders", want: []bool{false, true, false, true},
			cols: append([]dialect.ColumnDesc{col("n", oidTA, 2), {Name: "k"}}, col("id", oidTA, 1), col("r", oidTA, 3)),
			sql:  "SELECT * FROM (SELECT DISTINCT * FROM (SELECT DISTINCT x.r AS k, x.n FROM ta AS x) AS q JOIN ta AS y USING (n)) AS d"},
		{name: "star over a star over a body whose star reorders", want: []bool{false, true, false, true},
			cols: append([]dialect.ColumnDesc{col("n", oidTA, 2), {Name: "k"}}, col("id", oidTA, 1), col("r", oidTA, 3)),
			sql:  "SELECT * FROM (SELECT DISTINCT * FROM (SELECT DISTINCT * FROM (SELECT DISTINCT x.r AS k, x.n FROM ta AS x) AS q JOIN ta AS y USING (n)) AS p) AS d"},
		{name: "expression read from no derived table", cols: ta, want: keeps,
			sql: "WITH unused AS (SELECT 1 AS one) SELECT +x.n FROM ta AS x"},
	})
}

// The stars whose columns cannot be counted.
func TestAnalyze_MySQLStarFallsBackToNames(t *testing.T) {
	runFoldCases(t, mysql.Profile{}, mysql.Frontend{}, []foldCase{
		{name: "one name, one clean and one renamed source", want: []bool{true, true, true},
			cols: []dialect.ColumnDesc{col("id", oidTB, 1), col("n", oidTB, 2), col("n", oidTA, 2)},
			sql:  "SELECT * FROM (SELECT DISTINCT y.id, y.n FROM tb AS y) AS e JOIN (SELECT DISTINCT x.id, x.r AS n FROM ta AS x) AS d USING (id)"},
		{name: "relation with unknown columns", want: []bool{true, true},
			cols: []dialect.ColumnDesc{{Name: "one"}, col("n", oidTA, 2)},
			sql:  "SELECT * FROM (SELECT * FROM missing) AS e JOIN (SELECT DISTINCT x.n FROM ta AS x) AS d ON 1 = 1"},
		{name: "items beside a star over a merged column", want: []bool{false, true, false, true},
			cols: []dialect.ColumnDesc{col("n", oidTA, 2), {Name: "k"}, col("v", oidTA, 2), col("w", oidTA, 2)},
			sql: "SELECT q.*, e.n AS v, d.n AS w FROM (SELECT DISTINCT * FROM (SELECT DISTINCT x.r AS k, x.n FROM ta AS x) AS p JOIN (SELECT DISTINCT n FROM ta) AS s USING (n)) AS q " +
				"JOIN (SELECT DISTINCT n FROM ta) AS e ON 1 = 1 JOIN (SELECT DISTINCT x.r AS n FROM ta AS x) AS d ON 1 = 1"},
		// VALUES names its columns itself (column_0).
		{name: "VALUES", want: []bool{true, true},
			cols: []dialect.ColumnDesc{{Name: "column_0"}, col("n", oidTA, 2)},
			sql:  "SELECT * FROM (VALUES ROW(1)) AS v JOIN (SELECT DISTINCT x.n FROM ta AS x) AS d ON 1 = 1"},
		{name: "no item has the name", want: []bool{true, false},
			cols: []dialect.ColumnDesc{col("other", oidTA, 2), col("n", oidTA, 2)},
			sql:  "SELECT d.*, 1 AS one FROM (SELECT DISTINCT x.n, x.id, x.r FROM ta AS x) AS d"},
		{name: "column of a body with a merged column", want: []bool{true, false},
			cols: []dialect.ColumnDesc{col("n", oidTA, 2), col("id", oidTA, 1)},
			sql:  "SELECT d.* FROM (SELECT DISTINCT * FROM (SELECT DISTINCT x.r AS n FROM ta AS x) AS e JOIN (SELECT DISTINCT y.id, y.n FROM ta AS y) AS f USING (n)) AS d"},
	})
}

// Names that a star's expansion lists may not exist (MySQL's INVISIBLE
// columns), and a guarded join is absent in some shapes: neither vouches for
// a merged name.
func TestAnalyze_MySQLMergedNameNeedsACertainSource(t *testing.T) {
	const renames = "(SELECT DISTINCT x.r AS n FROM ta AS x) AS d"
	n := []dialect.ColumnDesc{col("n", oidTA, 2)}
	runFoldCases(t, mysql.Profile{}, mysql.Frontend{}, []foldCase{
		{name: "star in a derived table, at the statement", cols: n, want: []bool{true},
			sql: "SELECT n FROM " + renames + " JOIN (SELECT * FROM ta) AS e ON d.n = e.id"},
		{name: "star in a derived table, in a body", cols: n, want: []bool{true},
			sql: "SELECT q.n FROM (SELECT DISTINCT n FROM (SELECT * FROM ta) AS e JOIN " + renames + " ON d.n = e.id) AS q"},
		{name: "star over both", cols: n, want: []bool{true},
			sql: "SELECT q.n FROM (SELECT DISTINCT * FROM ta AS e JOIN " + renames + " ON d.n = e.id) AS q"},
		{name: "star over two sources that agree", cols: n, want: []bool{false},
			sql: "SELECT q.n FROM (SELECT DISTINCT * FROM ta AS e JOIN ta AS d USING (id, n, r)) AS q"},
		{name: "guarded table", cols: n, want: []bool{true},
			sql: "SELECT n FROM " + renames + "\n@if-present(p)\nJOIN ta AS g USING (n)\n@endif"},
		{name: "guarded derived table", cols: n, want: []bool{true},
			sql: "SELECT n FROM " + renames + "\n@if-present(p)\nJOIN (SELECT DISTINCT y.n FROM ta AS y) AS g USING (n)\n@endif"},
		{name: "unguarded table beside a guarded join", cols: n, want: []bool{false},
			sql: "SELECT n FROM " + renames + " JOIN ta AS e USING (n)\n@if-present(p)\nJOIN tb AS g ON g.id = e.id\n@endif"},
	})
}

// A CTE body that a nested WITH redefines (TestAnalyze_CTEBodyReboundAtReference)
// has other column names than where it is defined: k exposes m here, and
// MySQL reports the alias tm as its table.
func TestAnalyze_MySQLReboundBodyHasUnknownNames(t *testing.T) {
	tm := cache.Table{Name: "tm", OID: oidTC, Cols: []cache.Column{{Name: "id", Att: 1, NotNull: true}, {Name: "m", Att: 2, NotNull: true}}}
	runFoldCases(t, mysql.Profile{}, mysql.Frontend{}, []foldCase{{
		name: "star", cat: foldCatalog(tm),
		sql: "WITH k AS (SELECT * FROM tb), d AS (WITH tb AS (SELECT tm.id, tm.r AS m FROM ta AS tm) SELECT * FROM k) " +
			"SELECT * FROM d JOIN (SELECT DISTINCT x.id, x.m FROM tm AS x) AS e USING (id)",
		cols: []dialect.ColumnDesc{col("id", oidTC, 1), col("m", oidTC, 2), col("m", oidTC, 2)}, want: []bool{true, true, true}}})
}

// The engines that report the source itself are not second-guessed.
func TestAnalyze_RenamedOutputElsewhereNarrows(t *testing.T) {
	cases := []foldCase{{name: "renamed", cols: []dialect.ColumnDesc{col("m", oidTA, 2)}, want: []bool{false},
		sql: "SELECT d.m FROM (SELECT DISTINCT x.n AS m FROM ta AS x) AS d"}}
	runFoldCases(t, postgres.Profile{}, postgres.Frontend{}, cases)
	runFoldCases(t, sqlite.Profile{}, sqlite.Frontend{}, cases)
}

func TestAnalyzeVerdicts_MySQLNamedProvenanceReason(t *testing.T) {
	sql := "SELECT d.n, d.r FROM (SELECT DISTINCT x.r AS n, x.id AS r FROM ta AS x) AS d"
	tree, err := mysql.Frontend{}.Parse(sql)
	if err != nil {
		t.Fatal(err)
	}
	desc := dialect.Desc{Columns: []dialect.ColumnDesc{col("n", oidTA, 2), col("r", oidTA, 3)}}
	v := AnalyzeVerdicts(mysql.Profile{}, tree, ast.Rendering{SQL: sql}, desc, foldCatalog(), nil)
	for i, want := range []string{
		"ta.n is only the name MySQL reports",
		"ta.r is nullable in the catalog", // the reported column already decides
	} {
		if !v[i].Nullable || !strings.Contains(v[i].Reason, want) {
			t.Errorf("verdict %d = %+v, want the reason %q", i, v[i], want)
		}
	}
	for i, got := range Analyze(mysql.Profile{}, tree, ast.Rendering{SQL: sql}, desc, nil, nil) {
		if !got {
			t.Errorf("column %d is non-null without a catalog", i)
		}
	}
}

// Every level reads the previous one twice, so following each reference
// anew, or collecting each source twice, doubles the work per level.
func TestAnalyze_MySQLChainedNamesTerminateQuickly(t *testing.T) {
	const levels = 40
	defs := []string{"c0 AS (SELECT DISTINCT x.n FROM ta AS x)"}
	for i := 1; i <= levels; i++ {
		defs = append(defs, fmt.Sprintf("c%d AS (SELECT DISTINCT n FROM c%d AS a JOIN c%d AS b USING (n))", i, i-1, i-1))
	}
	sql := fmt.Sprintf("WITH %s SELECT d.n FROM c%d AS d", strings.Join(defs, ", "), levels)
	done := make(chan []bool, 1)
	go func() {
		done <- analyzeFold(t, mysql.Profile{}, mysql.Frontend{}, foldCatalog(), sql, []dialect.ColumnDesc{col("n", oidTA, 2)})
	}()
	select {
	case got := <-done:
		if !slices.Equal(got, []bool{false}) {
			t.Errorf("nullable = %v, want the column non-null", got)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Analyze did not terminate")
	}
}
