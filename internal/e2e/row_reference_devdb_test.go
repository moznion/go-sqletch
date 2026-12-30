//go:build devdb

package e2e_test

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/moznion/go-sqletch/internal/ast"
	"github.com/moznion/go-sqletch/internal/cache"
	"github.com/moznion/go-sqletch/internal/diagnostics"
	"github.com/moznion/go-sqletch/internal/dialect"
	"github.com/moznion/go-sqletch/internal/dialect/mysql"
	"github.com/moznion/go-sqletch/internal/dialect/postgres"
	"github.com/moznion/go-sqletch/internal/dialect/sqlite"
	"github.com/moznion/go-sqletch/internal/rules"
	"github.com/moznion/go-sqletch/internal/shape"
	"github.com/moznion/go-sqletch/internal/template"
)

// rowRefShapes prepares every verification rendering and every shape of q
// on the engine. The verification renderings must prepare: that is why
// the oracle cannot see the reference. It returns the errors of the shapes
// that do not prepare, which must be exactly those without the join.
func rowRefShapes(ctx context.Context, t *testing.T, profile dialect.LexerProfile, oracle dialect.Oracle,
	q *template.QueryTemplate, join string) []*dialect.OracleError {

	t.Helper()
	rs, err := ast.Renderings(profile, q)
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range rs {
		if _, err := oracle.Describe(ctx, r.SQL); err != nil {
			t.Fatalf("verification rendering %s fails to prepare: %v\nSQL:\n%s", r.Shape, err, r.SQL)
		}
	}
	keys, truncated := shape.Enumerate(q, 64)
	if truncated {
		t.Fatal("template exceeds the test cap")
	}
	var failed []*dialect.OracleError
	for _, k := range keys {
		r, err := ast.RenderShape(profile, q, k.Guards, k.Selection(), k.OrderSelection(), k.InSelection())
		if err != nil {
			t.Fatalf("shape %s: render: %v", k, err)
		}
		_, err = oracle.Describe(ctx, r.SQL)
		hasJoin := strings.Contains(r.SQL, join)
		switch {
		case err == nil && !hasJoin:
			t.Errorf("shape %s without the join prepares\nSQL:\n%s", k, r.SQL)
		case err != nil && hasJoin:
			t.Errorf("shape %s with the join fails to prepare: %v\nSQL:\n%s", k, err, r.SQL)
		case err != nil:
			var oe *dialect.OracleError
			if !errors.As(err, &oe) {
				t.Fatalf("shape %s: %v", k, err)
			}
			failed = append(failed, oe)
		}
	}
	return failed
}

func rowRefViolations(profile dialect.LexerProfile, fe dialect.Frontend, t *testing.T,
	q *template.QueryTemplate, cat *cache.Catalog) []diagnostics.Diagnostic {

	t.Helper()
	rs, err := ast.Renderings(profile, q)
	if err != nil {
		t.Fatal(err)
	}
	tree, err := fe.Parse(rs[0].SQL)
	if err != nil {
		t.Fatal(err)
	}
	var out []diagnostics.Diagnostic
	for _, d := range rules.CheckResolved(profile, q, rs[0], tree, cat) {
		if d.Code == diagnostics.CodeScopeViolation {
			out = append(out, d)
		}
	}
	return out
}

func pgRowRefTemplate(proj, where, tail string) string {
	return `-- name: Q :many
SELECT u.id` + proj + `
FROM users AS u
@if-present(organization_id)
JOIN organization_users AS ou
  ON ou.user_id = u.id
 AND ou.organization_id = :organization_id
@endif
WHERE TRUE` + where + `
` + tail + `;
`
}

// TestRowReference_GuardOffShapeFails_Postgres is the engine's side of
// R3 for references to a relation that are not column references
// (design 03 §6): each form prepares while the optional join is present
// and fails without it, so the maximal rendering cannot reveal it, and
// R3 reports each as SQLETCH115.
func TestRowReference_GuardOffShapeFails_Postgres(t *testing.T) {
	conn, ctx := acquire(t)
	oracle := postgres.NewOracle(conn)
	cat, err := oracle.Snapshot(ctx)
	if err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		name, proj, where, tail string
	}{
		{name: "row IS NOT NULL", where: " AND ou IS NOT NULL"},
		{name: "aggregate over the row", proj: ", count(ou) AS n", tail: "GROUP BY u.id"},
		{name: "function over the row", proj: ", to_jsonb(ou) AS j"},
		{name: "function over alias.*", proj: ", row_to_json(ou.*) AS j"},
		{name: "column as a function call", where: " AND user_id(ou) > 0"},
		{name: "field selection", where: " AND (ou).user_id > 0"},
		{name: "star in a subquery", where: " AND EXISTS (SELECT ou.* FROM user_notes AS n)"},
		{name: "locking clause", tail: "FOR UPDATE OF ou"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			q := compile(t, pgRowRefTemplate(c.proj, c.where, c.tail))
			failed := rowRefShapes(ctx, t, postgres.Profile{}, oracle, q, "JOIN organization_users")
			if len(failed) == 0 {
				t.Fatal("no shape fails on the engine")
			}
			for _, oe := range failed {
				// undefined_column, undefined_table
				if oe.SQLState != "42703" && oe.SQLState != "42P01" {
					t.Errorf("SQLSTATE = %s (%s), want 42703 or 42P01", oe.SQLState, oe.Msg)
				}
			}
			if got := rowRefViolations(postgres.Profile{}, postgres.Frontend{}, t, q, cat); len(got) != 1 {
				t.Errorf("want one SQLETCH115, got %+v", got)
			}
		})
	}
}

// TestRowReference_EngineReadsColumnFirst_Postgres pins the readings R3
// follows when a bare name is the optional join's alias AND something
// else: PostgreSQL reads a column, and in GROUP BY / ORDER BY an output
// column, before it reads a row. Every shape prepares, so SQLETCH115
// would be a false report.
func TestRowReference_EngineReadsColumnFirst_Postgres(t *testing.T) {
	conn, ctx := acquire(t)
	oracle := postgres.NewOracle(conn)
	cat, err := oracle.Snapshot(ctx)
	if err != nil {
		t.Fatal(err)
	}
	cases := map[string]string{
		// length(row) does not exist: the name is users.status.
		"column of a skeleton relation": `-- name: Q :many
SELECT u.id
FROM users AS u
@if-present(organization_id)
JOIN organization_users AS status
  ON status.user_id = u.id
 AND status.organization_id = :organization_id
@endif
WHERE status IS NOT NULL AND length(status) > 0;
`,
		// Grouping by the row would leave u.status ungrouped (42803).
		"output column in GROUP BY and ORDER BY": `-- name: Q :many
SELECT u.status AS ou, count(*) AS n
FROM users AS u
@if-present(organization_id)
JOIN organization_users AS ou
  ON ou.user_id = u.id
 AND ou.organization_id = :organization_id
@endif
WHERE TRUE
GROUP BY ou
ORDER BY ou;
`,
		// A derived table's column of that name wins over the row.
		"column of a derived table": `-- name: Q :many
SELECT u.id
FROM users AS u
JOIN (SELECT 'x'::text AS ou) AS d ON TRUE
@if-present(organization_id)
JOIN organization_users AS ou
  ON ou.user_id = u.id
 AND ou.organization_id = :organization_id
@endif
WHERE length(ou) > 0;
`,
	}
	for name, src := range cases {
		t.Run(name, func(t *testing.T) {
			q := compile(t, src)
			if failed := rowRefShapes(ctx, t, postgres.Profile{}, oracle, q, ""); len(failed) != 0 {
				t.Fatalf("a shape fails on the engine: %+v", failed)
			}
			if got := rowRefViolations(postgres.Profile{}, postgres.Frontend{}, t, q, cat); len(got) != 0 {
				t.Errorf("unexpected SQLETCH115: %+v", got)
			}
		})
	}
}

// TestRowReference_GuardOffShapeFails_MySQL: the locking clause's table
// list is MySQL's one reference to a relation that is no column
// reference; without the join the server refuses the name
// (ER_UNRESOLVED_TABLE_LOCK, 3568).
func TestRowReference_GuardOffShapeFails_MySQL(t *testing.T) {
	conn, ctx := acquireMySQL(t)
	oracle := mysql.NewOracle(conn)
	cat, err := oracle.Snapshot(ctx)
	if err != nil {
		t.Fatal(err)
	}
	q := compileMySQL(t, `-- name: Q :many
-- @param organization_id: bigint
SELECT u.id
FROM users AS u
@if-present(organization_id)
JOIN organization_users AS ou
  ON ou.user_id = u.id
 AND ou.organization_id = :organization_id
@endif
WHERE TRUE
FOR UPDATE OF ou;
`)
	failed := rowRefShapes(ctx, t, mysql.Profile{}, oracle, q, "JOIN organization_users")
	if len(failed) == 0 {
		t.Fatal("no shape fails on the engine")
	}
	for _, oe := range failed {
		if !strings.Contains(oe.Msg, "3568") && !strings.Contains(oe.Msg, "Unresolved table name") {
			t.Errorf("error = %s %s, want ER_UNRESOLVED_TABLE_LOCK (3568)", oe.SQLState, oe.Msg)
		}
	}
	if got := rowRefViolations(mysql.Profile{}, mysql.Frontend{}, t, q, cat); len(got) != 1 {
		t.Errorf("want one SQLETCH115, got %+v", got)
	}
}

// TestOutputAlias_RowReference_Postgres: the select list names an output
// column like the optional join's alias. PostgreSQL reads that output
// column only in a GROUP BY or ORDER BY item that is the name and nothing
// else; everywhere else the name is the join's row, and the shape without
// the join fails. R3 follows the engine at each position.
func TestOutputAlias_RowReference_Postgres(t *testing.T) {
	conn, ctx := acquire(t)
	oracle := postgres.NewOracle(conn)
	cat, err := oracle.Snapshot(ctx)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := func(proj, where, tail string) string {
		return pgRowRefTemplate(", u.status AS ou"+proj, where, tail)
	}
	row := []struct {
		name, proj, where, tail string
	}{
		{name: "WHERE", where: " AND ou IS NOT NULL"},
		{name: "select list", proj: ", to_jsonb(ou) AS j"},
		{name: "HAVING", tail: "GROUP BY u.id, u.status HAVING count(ou) > 0"},
		{name: "ORDER BY expression", tail: "ORDER BY ou IS NULL"},
		{name: "ORDER BY cast", tail: "ORDER BY ou::text"},
		{name: "GROUP BY expression", tail: "GROUP BY u.id, u.status, ou IS NULL"},
		{name: "window PARTITION BY", proj: ", count(*) OVER (PARTITION BY ou) AS n"},
		{name: "window ORDER BY", proj: ", count(*) OVER (ORDER BY ou) AS n"},
	}
	for _, c := range row {
		t.Run("row in "+c.name, func(t *testing.T) {
			q := compile(t, tmpl(c.proj, c.where, c.tail))
			failed := rowRefShapes(ctx, t, postgres.Profile{}, oracle, q, "JOIN organization_users")
			if len(failed) == 0 {
				t.Fatal("no shape fails on the engine")
			}
			for _, oe := range failed {
				if oe.SQLState != "42703" { // undefined_column
					t.Errorf("SQLSTATE = %s (%s), want 42703", oe.SQLState, oe.Msg)
				}
			}
			if got := rowRefViolations(postgres.Profile{}, postgres.Frontend{}, t, q, cat); len(got) != 1 {
				t.Errorf("want one SQLETCH115, got %+v", got)
			}
		})
	}
	// Accepted: every shape prepares. Grouping or sorting by the row would
	// fail with the join present (u.status ungrouped, 42803; DISTINCT
	// with a sort key that is no output column, 42P10).
	for _, src := range []string{
		tmpl("", "", "GROUP BY u.id, ou"),
		tmpl("", "", "GROUP BY (ou), u.id"),
		tmpl("", "", "GROUP BY u.id, ou ORDER BY ou"),
		strings.Replace(tmpl("", "", "ORDER BY ou"), "SELECT u.id", "SELECT DISTINCT u.id", 1),
		strings.Replace(tmpl("", "", "ORDER BY (ou)"), "SELECT u.id", "SELECT DISTINCT u.id", 1),
		strings.Replace(tmpl("", "", "ORDER BY u.id, ou DESC NULLS LAST"), "SELECT u.id", "SELECT DISTINCT u.id", 1),
	} {
		t.Run("output column in "+src[strings.Index(src, "WHERE TRUE")+11:], func(t *testing.T) {
			q := compile(t, src)
			if failed := rowRefShapes(ctx, t, postgres.Profile{}, oracle, q, ""); len(failed) != 0 {
				t.Fatalf("a shape fails on the engine: %+v", failed)
			}
			if got := rowRefViolations(postgres.Profile{}, postgres.Frontend{}, t, q, cat); len(got) != 0 {
				t.Errorf("unexpected SQLETCH115: %+v", got)
			}
		})
	}
	// PostgreSQL reads an output column in these positions too, so every
	// shape prepares; the facade does not report them, and R3 refuses
	// what it cannot place.
	for name, src := range map[string]string{
		"GROUP BY ROLLUP": tmpl("", "", "GROUP BY u.id, ROLLUP (ou)"),
		"DISTINCT ON":     strings.Replace(tmpl("", "", ""), "SELECT u.id", "SELECT DISTINCT ON (ou) u.id", 1),
	} {
		t.Run("refused though an output column in "+name, func(t *testing.T) {
			q := compile(t, src)
			if failed := rowRefShapes(ctx, t, postgres.Profile{}, oracle, q, ""); len(failed) != 0 {
				t.Fatalf("a shape fails on the engine: %+v", failed)
			}
			if got := rowRefViolations(postgres.Profile{}, postgres.Frontend{}, t, q, cat); len(got) != 1 {
				t.Errorf("want one SQLETCH115, got %+v", got)
			}
		})
	}
}

// outputAliasOrderByCase is one engine of TestOutputAlias_OrderByReadings.
type outputAliasOrderByCase struct {
	profile dialect.LexerProfile
	fe      dialect.Frontend
	oracle  dialect.Oracle
	cat     *cache.Catalog
	compile func(*testing.T, string) *template.QueryTemplate
	param   string // the -- @param line, "" where the engine types parameters
}

// TestOutputAlias_OrderByReadings: an output alias named like a column of
// the optional join. On every engine an ORDER BY item that is the name
// and nothing else reads the alias, and a name inside an ORDER BY
// expression reads the column. The engine shows which: user_id is a column
// of both FROM items, so the column reading is ambiguous and fails.
func TestOutputAlias_OrderByReadings(t *testing.T) {
	engines := map[string]func(*testing.T) (outputAliasOrderByCase, context.Context){
		"postgres": func(t *testing.T) (outputAliasOrderByCase, context.Context) {
			conn, ctx := acquire(t)
			return outputAliasOrderByCase{profile: postgres.Profile{}, fe: postgres.Frontend{},
				oracle: postgres.NewOracle(conn), compile: compile}, ctx
		},
		"mysql": func(t *testing.T) (outputAliasOrderByCase, context.Context) {
			conn, ctx := acquireMySQL(t)
			return outputAliasOrderByCase{profile: mysql.Profile{}, fe: mysql.Frontend{},
				oracle: mysql.NewOracle(conn), compile: compileMySQL,
				param: "-- @param organization_id: bigint\n"}, ctx
		},
		"sqlite": func(t *testing.T) (outputAliasOrderByCase, context.Context) {
			conn, ctx := acquireSQLite(t)
			return outputAliasOrderByCase{profile: sqlite.Profile{}, fe: sqlite.Frontend{},
				oracle: sqlite.NewOracle(conn), compile: compileSQLite,
				param: "-- @param organization_id: integer\n"}, ctx
		},
	}
	for name, open := range engines {
		t.Run(name, func(t *testing.T) {
			c, ctx := open(t)
			cat, err := c.oracle.Snapshot(ctx)
			if err != nil {
				t.Fatal(err)
			}
			c.cat = cat

			// Which reading the engine takes.
			const ambiguous = "SELECT n.id AS user_id FROM user_notes AS n " +
				"JOIN organization_users AS ou ON ou.user_id = n.user_id ORDER BY "
			for _, item := range []string{"user_id", "(user_id)", "user_id DESC", "n.id, user_id"} {
				if _, err := c.oracle.Describe(ctx, ambiguous+item); err != nil {
					t.Errorf("ORDER BY %s does not read the output alias: %v", item, err)
				}
			}
			for _, item := range []string{"user_id IS NULL", "user_id = 1", "abs(user_id)", "n.id, user_id = 1"} {
				if _, err := c.oracle.Describe(ctx, ambiguous+item); err == nil {
					t.Errorf("ORDER BY %s prepares: the name is not read as a column first", item)
				}
			}

			// What R3 makes of it: organization_id is a column of the
			// optional join only.
			tmpl := func(item string) string {
				return "-- name: Q :many\n" + c.param + `SELECT u.id AS organization_id
FROM users AS u
@if-present(organization_id)
JOIN organization_users AS ou
  ON ou.user_id = u.id
 AND ou.organization_id = :organization_id
@endif
WHERE TRUE
ORDER BY ` + item + `;
`
			}
			for _, item := range []string{"organization_id", "(organization_id)", "organization_id DESC", "u.id, organization_id"} {
				q := c.compile(t, tmpl(item))
				if failed := rowRefShapes(ctx, t, c.profile, c.oracle, q, ""); len(failed) != 0 {
					t.Errorf("ORDER BY %s: a shape fails on the engine: %+v", item, failed)
				}
				if got := rowRefViolations(c.profile, c.fe, t, q, c.cat); len(got) != 0 {
					t.Errorf("ORDER BY %s: unexpected SQLETCH115: %+v", item, got)
				}
			}
			for _, item := range []string{"organization_id IS NULL", "organization_id = 1", "abs(organization_id)", "u.id, organization_id = 1"} {
				q := c.compile(t, tmpl(item))
				if got := rowRefViolations(c.profile, c.fe, t, q, c.cat); len(got) != 1 {
					t.Errorf("ORDER BY %s: want one SQLETCH115, got %+v", item, got)
				}
			}
		})
	}
}
