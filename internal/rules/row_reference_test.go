package rules

import (
	"strings"
	"testing"

	"github.com/moznion/go-sqletch/internal/cache"
	"github.com/moznion/go-sqletch/internal/diagnostics"
	"github.com/moznion/go-sqletch/internal/dialect/mysql"
	"github.com/moznion/go-sqletch/internal/dialect/postgres"
	"github.com/moznion/go-sqletch/internal/dialect/sqlite"
)

// rowRefTemplate is a query whose guarded join introduces `o`; the
// projection, the WHERE conjunct and the tail are the test's.
func rowRefTemplate(proj, where, tail string) string {
	return `-- name: Q :many
SELECT u.id` + proj + ` FROM users AS u
@if-present(k)
JOIN orgs AS o ON o.id = u.org_id AND o.id = :k
@endif
WHERE TRUE` + where + `
` + tail + `;
`
}

func scopeViolations(diags []diagnostics.Diagnostic) []diagnostics.Diagnostic {
	var out []diagnostics.Diagnostic
	for _, d := range diags {
		if d.Code == diagnostics.CodeScopeViolation {
			out = append(out, d)
		}
	}
	return out
}

// R3 covers every way a statement can read an optionally joined relation,
// not only its columns: PostgreSQL reads a bare name that is no column as
// the relation's row, and a locking clause names relations. Each of these
// prepares in the maximal rendering and fails in the guard-off shape
// (e2e.TestRowReference_GuardOffShapeFails_Postgres).
func TestCheckResolved_R3_RowReference_Postgres(t *testing.T) {
	cases := []struct {
		name, proj, where, tail string
		ref                     string // the offending text, for the span
	}{
		{name: "row IS NOT NULL", where: " AND o IS NOT NULL", ref: "o IS NOT NULL"},
		{name: "aggregate over the row", proj: ", count(o) AS n", tail: "GROUP BY u.id", ref: "o) AS n"},
		{name: "function over the row", proj: ", to_jsonb(o) AS j", ref: "o) AS j"},
		{name: "function over alias.*", proj: ", row_to_json(o.*) AS j", ref: "o.*) AS j"},
		{name: "column as a function call", where: " AND name(o) = 'x'", ref: "o) = 'x'"},
		{name: "field selection", where: " AND (o).name = 'x'", ref: "o).name"},
		{name: "row expansion", proj: ", (o).*", ref: "o).*"},
		{name: "row comparison", where: " AND o IS DISTINCT FROM NULL", ref: "o IS DISTINCT"},
		{name: "star in a subquery", where: " AND EXISTS (SELECT o.* FROM audits AS a)", ref: "o.* FROM"},
		{name: "locking clause", tail: "FOR UPDATE OF o", ref: "o;"},
		{name: "locking clause list", tail: "FOR SHARE OF u, o", ref: "o;"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			src := rowRefTemplate(c.proj, c.where, c.tail)
			got := scopeViolations(checkResolved(t, src))
			if len(got) != 1 {
				t.Fatalf("want one SQLETCH115, got %+v", got)
			}
			if at := strings.Index(src, c.ref); got[0].Span.Start != at {
				t.Errorf("SQLETCH115 span starts at %d, want the reference at %d", got[0].Span.Start, at)
			}
		})
	}
}

// A reference under the join's own guard is in every shape that has the
// join, and one that the engine reads as something else than the guarded
// relation is no reference to it.
func TestCheckResolved_R3_RowReference_PostgresAccepted(t *testing.T) {
	guarded := func(conjunct string) string {
		return `-- name: Q :many
SELECT u.id FROM users AS u
@if-present(k)
JOIN orgs AS o ON o.id = u.org_id AND o.id = :k
@endif
WHERE TRUE
@if-present(k)
  AND ` + conjunct + `
@endif
;
`
	}
	cases := map[string]string{
		"row under the guard":             guarded("o IS NOT NULL"),
		"function under the guard":        guarded("to_jsonb(o) IS NOT NULL"),
		"alias.* under the guard":         guarded("row_to_json(o.*) IS NOT NULL"),
		"field selection under the guard": guarded("(o).name = 'x'"),
		"row of a skeleton relation":      rowRefTemplate(", to_jsonb(u) AS j", " AND u IS NOT NULL", ""),
		"lock of a skeleton relation":     rowRefTemplate("", "", "FOR UPDATE OF u"),
		// PostgreSQL reads a bare name as a column first: `status` is
		// users.status, whatever the guarded join is called.
		"column named like the guarded alias": `-- name: Q :many
SELECT u.id FROM users AS u
@if-present(k)
JOIN orgs AS status ON status.id = u.org_id AND status.id = :k
@endif
WHERE status IS NOT NULL AND length(status) > 0
;
`,
		// The subquery's own `o` is nearer than the guarded join.
		"star of a nearer relation": rowRefTemplate("", " AND EXISTS (SELECT o.* FROM audits AS o)", ""),
		// A derived table's columns are not in the catalog: `o` may be its
		// column, so not every reading is the guarded join.
		"name a derived table may define": `-- name: Q :many
SELECT u.id FROM users AS u
JOIN (SELECT 1 AS o) AS d ON TRUE
@if-present(k)
JOIN orgs AS o ON o.id = u.org_id AND o.id = :k
@endif
WHERE o IS NOT NULL
;
`,
		// A column alias list can give a column the name.
		"name a column alias list defines": `-- name: Q :many
SELECT u.id FROM users AS u
JOIN audits AS a(o) ON TRUE
@if-present(k)
JOIN orgs AS o ON o.id = u.org_id AND o.id = :k
@endif
WHERE o IS NOT NULL
;
`,
		// GROUP BY and ORDER BY read a bare name as an output column
		// before they read it as a row.
		"output column named like the guarded alias": `-- name: Q :many
SELECT u.status AS o, count(*) AS n FROM users AS u
@if-present(k)
JOIN orgs AS o ON o.id = u.org_id AND o.id = :k
@endif
WHERE TRUE
GROUP BY o
ORDER BY o
;
`,
	}
	for name, src := range cases {
		t.Run(name, func(t *testing.T) {
			if got := scopeViolations(checkResolved(t, src)); len(got) != 0 {
				t.Fatalf("unexpected SQLETCH115: %+v", got)
			}
		})
	}
}

// A top-level `o.*` select item stays R2's (SQLETCH113-class star
// expansion): R3 does not report it a second time.
func TestCheckResolved_R3_TopLevelStarStaysR2(t *testing.T) {
	src := rowRefTemplate(", o.*", "", "")
	diags := checkResolved(t, src)
	if !hasCode(diags, diagnostics.CodeStarExpansion) {
		t.Fatalf("want the R2 star diagnostic, got %+v", diags)
	}
	if got := scopeViolations(diags); len(got) != 0 {
		t.Fatalf("R3 repeats the R2 finding: %+v", got)
	}
}

// The same on MySQL and SQLite, whose facades locate the item themselves.
func TestCheckResolved_R3_TopLevelStarStaysR2_Tier2(t *testing.T) {
	tmpl := func(typ string) string {
		return `-- name: Q :many
-- @param k: ` + typ + `
SELECT u.id, o.* FROM users AS u
@if-present(k)
JOIN orgs AS o ON o.id = u.org_id AND o.id = :k
@endif
WHERE TRUE
;
`
	}
	for name, diags := range map[string][]diagnostics.Diagnostic{
		"mysql":  checkResolvedDialectCat(t, mysql.Profile{}, mysql.Frontend{}, tmpl("bigint"), rowRefCatalog()),
		"sqlite": checkResolvedDialectCat(t, sqlite.Profile{}, sqlite.Frontend{}, tmpl("integer"), rowRefCatalog()),
	} {
		if !hasCode(diags, diagnostics.CodeStarExpansion) {
			t.Errorf("%s: want the R2 star diagnostic, got %+v", name, diags)
		}
		if got := scopeViolations(diags); len(got) != 0 {
			t.Errorf("%s: R3 repeats the R2 finding: %+v", name, got)
		}
	}
}

func rowRefCatalog() *cache.Catalog {
	cat := f3Catalog()
	cat.Tables = append(cat.Tables, cache.Table{Schema: "public", Name: "orgs", Cols: []cache.Column{
		{Name: "id", Att: 1, NotNull: true}, {Name: "name", Att: 2, NotNull: true},
	}})
	cat.Tables[0].Cols = append(cat.Tables[0].Cols, cache.Column{Name: "org_id", Att: 3})
	return cat
}

// MySQL has no row references, but its locking clause names relations
// (the alias when there is one); an unknown name is ER_UNRESOLVED_TABLE_LOCK
// in the guard-off shape.
func TestCheckResolved_R3_LockingClause_MySQL(t *testing.T) {
	tmpl := func(tail string) string {
		return `-- name: Q :many
-- @param k: bigint
SELECT u.id FROM users AS u
@if-present(k)
JOIN orgs AS o ON o.id = u.org_id AND o.id = :k
@endif
WHERE TRUE
` + tail + `;
`
	}
	for _, c := range []struct{ tail, ref string }{
		{"FOR UPDATE OF o", "o;"},
		{"FOR SHARE OF u, o SKIP LOCKED", "o SKIP"},
		{"FOR UPDATE OF O", "O;"}, // table aliases MAY fold (lower_case_table_names)
		{"FOR UPDATE OF `o`", "`o`;"},
	} {
		t.Run(c.tail, func(t *testing.T) {
			src := tmpl(c.tail)
			got := scopeViolations(checkResolvedDialectCat(t, mysql.Profile{}, mysql.Frontend{}, src, rowRefCatalog()))
			if len(got) != 1 {
				t.Fatalf("want one SQLETCH115, got %+v", got)
			}
			if at := strings.Index(src, c.ref); got[0].Span.Start != at {
				t.Errorf("SQLETCH115 span starts at %d, want the name at %d", got[0].Span.Start, at)
			}
		})
	}
	for _, tail := range []string{"FOR UPDATE OF u", "FOR UPDATE", ""} {
		t.Run("accepted "+tail, func(t *testing.T) {
			if got := scopeViolations(checkResolvedDialectCat(t, mysql.Profile{}, mysql.Frontend{}, tmpl(tail), rowRefCatalog())); len(got) != 0 {
				t.Fatalf("unexpected SQLETCH115: %+v", got)
			}
		})
	}
}

// MySQL and SQLite read a bare name only as a column (SQLite also reads a
// double-quoted one as a string): a name that is no column is not R3's.
func TestCheckResolved_R3_NoRowReferenceOutsidePostgres(t *testing.T) {
	mysqlSrc := `-- name: Q :many
-- @param k: bigint
SELECT u.id FROM users AS u
@if-present(k)
JOIN orgs AS o ON o.id = u.org_id AND o.id = :k
@endif
WHERE o IS NOT NULL
;
`
	if got := scopeViolations(checkResolvedDialectCat(t, mysql.Profile{}, mysql.Frontend{}, mysqlSrc, rowRefCatalog())); len(got) != 0 {
		t.Fatalf("MySQL: unexpected SQLETCH115: %+v", got)
	}
	sqliteSrc := strings.Replace(mysqlSrc, "bigint", "integer", 1)
	sqliteSrc = strings.Replace(sqliteSrc, "WHERE o IS", `WHERE "o" IS`, 1)
	if got := scopeViolations(checkResolvedDialectCat(t, sqlite.Profile{}, sqlite.Frontend{}, sqliteSrc, rowRefCatalog())); len(got) != 0 {
		t.Fatalf("SQLite: unexpected SQLETCH115: %+v", got)
	}
}

// The row-reference reading is the PostgreSQL profile's; system column
// names are columns of every table there.
func TestRowReferenceProfile(t *testing.T) {
	p := postgres.Profile{}
	if !p.RowReference("o") {
		t.Error("PostgreSQL reads a bare relation name as its row")
	}
	for _, n := range []string{"ctid", "tableoid", "xmin", "xmax", "cmin", "cmax"} {
		if p.RowReference(n) {
			t.Errorf("%s is a system column, not a row reference", n)
		}
	}
}

// An output alias takes a bare name from the optional join only where the
// engine reads an output column: PostgreSQL does in a GROUP BY, ORDER BY or
// DISTINCT ON item that is the name and nothing else. Everywhere else the name is the
// relation's row, whatever the select list calls its columns
// (e2e.TestOutputAlias_RowReference_Postgres).
func TestCheckResolved_R3_RowReference_OutputAlias_Postgres(t *testing.T) {
	tmpl := func(proj, where, tail string) string {
		return rowRefTemplate(", u.status AS o"+proj, where, tail)
	}
	rejected := []struct {
		name, proj, where, tail string
		ref                     string
	}{
		{name: "WHERE", where: " AND o IS NOT NULL", ref: "o IS NOT NULL"},
		{name: "select list", proj: ", to_jsonb(o) AS j", ref: "o) AS j"},
		{name: "HAVING", tail: "GROUP BY u.id, u.status HAVING count(o) > 0", ref: "o) > 0"},
		{name: "ORDER BY expression", tail: "ORDER BY o IS NULL", ref: "o IS NULL"},
		{name: "ORDER BY cast", tail: "ORDER BY o::text", ref: "o::text"},
		{name: "ORDER BY function", tail: "ORDER BY to_jsonb(o)::text", ref: "o)::text"},
		{name: "GROUP BY expression", tail: "GROUP BY u.id, u.status, o IS NULL", ref: "o IS NULL"},
		{name: "window PARTITION BY", proj: ", count(*) OVER (PARTITION BY o) AS n", ref: "o) AS n"},
		{name: "window ORDER BY", proj: ", count(*) OVER (ORDER BY o) AS n", ref: "o) AS n"},
		// PostgreSQL reads an output column here as well; the facade does
		// not report the position, so the name stays reported.
		{name: "GROUP BY ROLLUP", tail: "GROUP BY u.id, ROLLUP (o)", ref: "o);"},
	}
	for _, c := range rejected {
		t.Run(c.name, func(t *testing.T) {
			src := tmpl(c.proj, c.where, c.tail)
			got := scopeViolations(checkResolved(t, src))
			if len(got) != 1 {
				t.Fatalf("want one SQLETCH115, got %+v", got)
			}
			if at := strings.Index(src, c.ref); got[0].Span.Start != at {
				t.Errorf("SQLETCH115 span starts at %d, want the reference at %d", got[0].Span.Start, at)
			}
		})
	}
	t.Run("DISTINCT ON", func(t *testing.T) {
		src := strings.Replace(tmpl("", "", ""), "SELECT u.id", "SELECT DISTINCT ON (o) u.id", 1)
		if got := scopeViolations(checkResolved(t, src)); len(got) != 0 {
			t.Fatalf("unexpected SQLETCH115: %+v", got)
		}
	})
	for _, tail := range []string{
		"GROUP BY u.id, o",
		"GROUP BY (o), u.id",
		"ORDER BY o",
		"ORDER BY (o)",
		"ORDER BY u.id, o DESC NULLS LAST",
		"GROUP BY u.id, o ORDER BY o",
	} {
		t.Run("accepted "+tail, func(t *testing.T) {
			if got := scopeViolations(checkResolved(t, tmpl("", "", tail))); len(got) != 0 {
				t.Fatalf("unexpected SQLETCH115: %+v", got)
			}
		})
	}
}

// An output alias named like a column of the optional join: every engine
// reads the alias in an ORDER BY item that is the name and nothing else,
// and the column in an ORDER BY expression
// (e2e.TestOutputAlias_OrderByReadings).
func TestCheckResolved_R3_OutputAliasInOrderBy(t *testing.T) {
	tmpl := func(typ, tail string) string {
		src := "-- name: Q :many\n"
		if typ != "" {
			src += "-- @param k: " + typ + "\n"
		}
		return src + `SELECT u.id AS name FROM users AS u
@if-present(k)
JOIN orgs AS o ON o.id = u.org_id AND o.id = :k
@endif
WHERE TRUE
ORDER BY ` + tail + `;
`
	}
	check := map[string]func(t *testing.T, tail string) (string, []diagnostics.Diagnostic){
		"postgres": func(t *testing.T, tail string) (string, []diagnostics.Diagnostic) {
			src := tmpl("", tail)
			return src, checkResolvedDialectCat(t, postgres.Profile{}, postgres.Frontend{}, src, rowRefCatalog())
		},
		"mysql": func(t *testing.T, tail string) (string, []diagnostics.Diagnostic) {
			src := tmpl("bigint", tail)
			return src, checkResolvedDialectCat(t, mysql.Profile{}, mysql.Frontend{}, src, rowRefCatalog())
		},
		"sqlite": func(t *testing.T, tail string) (string, []diagnostics.Diagnostic) {
			src := tmpl("integer", tail)
			return src, checkResolvedDialectCat(t, sqlite.Profile{}, sqlite.Frontend{}, src, rowRefCatalog())
		},
	}
	for _, dialect := range []string{"postgres", "mysql", "sqlite"} {
		accepted := []string{"name", "(name)", "name DESC", "u.id, name"}
		rejected := []string{"name IS NULL", "name = 'x'", "length(name)", "u.id, name = 'x'"}
		switch dialect {
		case "sqlite":
			// SQLite looks through COLLATE when it matches an ORDER BY
			// item with an output column.
			accepted = append(accepted, "name COLLATE nocase", "(name) COLLATE nocase DESC")
			rejected = append(rejected, "(name || '') COLLATE nocase")
		case "postgres":
			rejected = append(rejected, `name COLLATE "C"`)
		}
		for _, tail := range accepted {
			t.Run(dialect+" accepted "+tail, func(t *testing.T) {
				_, diags := check[dialect](t, tail)
				if got := scopeViolations(diags); len(got) != 0 {
					t.Fatalf("unexpected SQLETCH115: %+v", got)
				}
			})
		}
		for _, tail := range rejected {
			t.Run(dialect+" rejected "+tail, func(t *testing.T) {
				src, diags := check[dialect](t, tail)
				got := scopeViolations(diags)
				if len(got) != 1 {
					t.Fatalf("want one SQLETCH115, got %+v", got)
				}
				if at := strings.LastIndex(src, "name"); got[0].Span.Start != at {
					t.Errorf("SQLETCH115 span starts at %d, want the reference at %d", got[0].Span.Start, at)
				}
			})
		}
	}
}

// A relation whose column names the catalog does not give keeps a bare
// name unreported only when it can define the name and is in every shape
// of the reference (e2e.TestRowReference_UnknownColumns_Postgres).
func TestCheckResolved_R3_RowReference_UnknownColumns_Postgres(t *testing.T) {
	tmpl := func(before, after, where string) string {
		return `-- name: Q :many
SELECT u.id FROM users AS u
` + before + `@if-present(k)
JOIN orgs AS o ON o.id = u.org_id AND o.id = :k
@endif
` + after + `WHERE TRUE` + where + `
;
`
	}
	// R1 refuses an optional derived table or function (SQLETCH102), so
	// the optional relation of unknown columns is one with a column list.
	const guardedDerived = `@if-present(j)
JOIN audits AS d(x, y, z) ON d.x = :j
@endif
`
	rejected := []struct{ name, src, ref string }{
		// The relation is absent from some shape of the reference:
		// it cannot be what the name reads there.
		{"guarded relation with a column list", tmpl(guardedDerived, "", " AND o IS NOT NULL"), "o IS NOT NULL"},
		{"guarded relation with a column list after the join", tmpl("", guardedDerived, " AND o IS NOT NULL"), "o IS NOT NULL"},
		// Its select list names every output column, and none is `o`.
		{"derived table listing other names", tmpl("JOIN (SELECT 1 AS x, 2 AS y) AS d ON TRUE\n", "", " AND o IS NOT NULL"), "o IS NOT NULL"},
		{"derived table listing bare columns", tmpl("JOIN (SELECT a.id AS aid, a.kind, (a.user_id) FROM audits AS a) AS d ON TRUE\n", "", " AND o IS NOT NULL"), "o IS NOT NULL"},
		// A table function cannot read its own output in its arguments.
		{"function item holding the reference", tmpl("", "JOIN LATERAL jsonb_each(to_jsonb(o)) AS e ON TRUE\n", ""), "o)) AS e"},
	}
	// The same with an optional CTE reference.
	rejected = append(rejected, struct{ name, src, ref string }{"guarded CTE reference",
		"-- name: Q :many\nWITH c AS (SELECT a.* FROM audits AS a)\n" + strings.TrimPrefix(tmpl(
			"@if-present(j)\nJOIN c ON c.id = :j\n@endif\n", "", " AND o IS NOT NULL"), "-- name: Q :many\n"),
		"o IS NOT NULL"})
	for _, c := range rejected {
		t.Run(c.name, func(t *testing.T) {
			got := scopeViolations(checkResolved(t, c.src))
			if len(got) != 1 {
				t.Fatalf("want one SQLETCH115, got %+v", got)
			}
			if at := strings.Index(c.src, c.ref); got[0].Span.Start != at {
				t.Errorf("SQLETCH115 span starts at %d, want the reference at %d", got[0].Span.Start, at)
			}
		})
	}
	accepted := map[string]string{
		"derived table listing the name":       tmpl("JOIN (SELECT 1 AS x, 2 AS o) AS d ON TRUE\n", "", " AND o IS NOT NULL"),
		"derived table listing it as a column": tmpl("JOIN (SELECT a.kind, a.o FROM audits AS a) AS d ON TRUE\n", "", " AND o IS NOT NULL"),
		"derived table with a star":            tmpl("JOIN (SELECT a.* FROM audits AS a) AS d ON TRUE\n", "", " AND o IS NOT NULL"),
		"derived table with an unnamed item":   tmpl("JOIN (SELECT 1 AS x, lower('x')) AS d ON TRUE\n", "", " AND o IS NOT NULL"),
		"derived table with a column list":     tmpl("JOIN (SELECT 1 AS x) AS d(o) ON TRUE\n", "", " AND o IS NOT NULL"),
		"derived set operation":                tmpl("JOIN (SELECT 1 AS x UNION ALL SELECT 2) AS d ON TRUE\n", "", " AND o IS NOT NULL"),
		"derived VALUES":                       tmpl("JOIN (VALUES (1)) AS d ON TRUE\n", "", " AND o IS NOT NULL"),
		"another function item":                tmpl("JOIN jsonb_each('{}') AS e ON TRUE\n", "", " AND o IS NOT NULL"),
		"function item before the reference's": tmpl("JOIN jsonb_each('{}') AS e ON TRUE\n", "JOIN LATERAL jsonb_each(to_jsonb(o)) AS f ON TRUE\n", ""),
	}
	for name, src := range accepted {
		t.Run("accepted "+name, func(t *testing.T) {
			if got := scopeViolations(checkResolved(t, src)); len(got) != 0 {
				t.Fatalf("unexpected SQLETCH115: %+v", got)
			}
		})
	}
}

// `orgs.*` in a subquery is the subquery's own `orgs`, schema-qualified
// or not. A schema-qualified star does not bind to an alias of that
// spelling: it stays the optional join's.
func TestCheckResolved_R3_SchemaQualifiedStarInSubquery(t *testing.T) {
	tmpl := func(sub string) string {
		return `-- name: Q :many
SELECT u.id FROM users AS u
@if-present(k)
JOIN orgs ON orgs.id = u.org_id AND orgs.id = :k
@endif
WHERE TRUE AND EXISTS (` + sub + `)
;
`
	}
	for _, sub := range []string{
		"SELECT orgs.* FROM orgs",
		"SELECT public.orgs.* FROM orgs",
		"SELECT public.orgs.* FROM public.orgs",
		"SELECT row_to_json(public.orgs.*) FROM orgs",
		"SELECT public.orgs.* FROM orgs UNION ALL SELECT a.* FROM audits AS a",
		"SELECT 1 FROM orgs WHERE EXISTS (SELECT public.orgs.* FROM audits AS orgs)",
		"SELECT public.orgs.* FROM audits AS a JOIN orgs TABLESAMPLE SYSTEM (1) ON TRUE",
	} {
		t.Run("accepted "+sub, func(t *testing.T) {
			if got := scopeViolations(checkResolved(t, tmpl(sub))); len(got) != 0 {
				t.Fatalf("unexpected SQLETCH115: %+v", got)
			}
		})
	}
	for _, sub := range []string{
		"SELECT orgs.* FROM audits AS a",
		"SELECT public.orgs.* FROM audits AS a",
		"SELECT public.orgs.* FROM audits AS orgs",
		// Another place of the subquery reads the table.
		"SELECT public.orgs.* FROM audits AS orgs UNION ALL SELECT * FROM orgs",
		"SELECT public.orgs.* FROM audits AS orgs WHERE EXISTS (SELECT 1 FROM orgs)",
		"SELECT public.orgs.* FROM (SELECT * FROM orgs) AS orgs",
		"SELECT public.orgs.* FROM other.orgs",
		"WITH orgs AS (SELECT 1 AS id) SELECT public.orgs.* FROM orgs",
	} {
		t.Run("rejected "+sub, func(t *testing.T) {
			if got := scopeViolations(checkResolved(t, tmpl(sub))); len(got) != 1 {
				t.Fatalf("want one SQLETCH115, got %+v", got)
			}
		})
	}
}

// An unqualified `orgs` in the subquery is a table of whatever schema the
// search_path finds first. It takes `s.orgs.*` from an optional join of
// `s.orgs` only when it states that schema.
func TestCheckResolved_R3_SchemaQualifiedStarBesideQualifiedJoin(t *testing.T) {
	for _, tt := range []struct {
		join, sub string
		refused   bool
	}{
		{"other.orgs", "SELECT row_to_json(other.orgs.*) FROM orgs", true},
		{"other.orgs", "SELECT row_to_json(other.orgs.*) FROM orgs UNION ALL SELECT NULL", true},
		{"other.orgs", "SELECT other.orgs.* FROM orgs, public.orgs", true},
		{"other.orgs", "SELECT 1 FROM orgs WHERE EXISTS (SELECT other.orgs.* FROM audits AS a)", true},
		{"public.orgs", "SELECT public.orgs.* FROM orgs", true},

		{"other.orgs", "SELECT other.orgs.* FROM other.orgs", false},
		{"other.orgs", "SELECT other.orgs.* FROM orgs, other.orgs", false},
		{"other.orgs", "SELECT 1 FROM other.orgs WHERE EXISTS (SELECT other.orgs.* FROM orgs)", false},
		{"other.orgs", "SELECT public.orgs.* FROM orgs", false},
		{"other.orgs", "SELECT orgs.* FROM orgs", false},
		// The same search_path finds both.
		{"orgs", "SELECT public.orgs.* FROM orgs", false},
		// Such a star reads no relation with an alias.
		{"other.orgs AS orgs", "SELECT other.orgs.* FROM orgs", false},
	} {
		src := "-- name: Q :many\nSELECT u.id FROM users AS u\n@if-present(k)\nJOIN " + tt.join +
			" ON orgs.id = u.org_id AND orgs.id = :k\n@endif\nWHERE TRUE AND EXISTS (" + tt.sub + ")\n;\n"
		if got := scopeViolations(checkResolved(t, src)); (len(got) == 1) != tt.refused || len(got) > 1 {
			t.Errorf("SQLETCH115 = %+v, want refused %v\n%s", got, tt.refused, src)
		}
	}
}
