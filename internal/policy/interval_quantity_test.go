package policy

import (
	"strings"
	"testing"

	"github.com/moznion/go-sqletch/internal/ast"
	"github.com/moznion/go-sqletch/internal/diagnostics"
	"github.com/moznion/go-sqletch/internal/dialect"
	"github.com/moznion/go-sqletch/internal/dialect/mysql"
	"github.com/moznion/go-sqletch/internal/dialect/postgres"
	"github.com/moznion/go-sqletch/internal/dialect/sqlite"
	"github.com/moznion/go-sqletch/internal/template"
)

func scanMySQL(t *testing.T, sql string) *template.QueryTemplate {
	t.Helper()
	f, diags := template.NewScanner(mysql.Profile{}).ScanFile("t.sql", []byte("-- name: Q :many\n"+sql+"\n"))
	if diagnostics.HasErrors(diags) || len(f.Queries) != 1 {
		t.Fatalf("scan %q: %+v", sql, diags)
	}
	return f.Queries[0]
}

func enforceMySQL(t *testing.T, q *template.QueryTemplate) []diagnostics.Diagnostic {
	t.Helper()
	r, err := ast.Render(mysql.Profile{}, q, nil)
	if err != nil {
		t.Fatal(err)
	}
	tree, err := mysql.Frontend{}.Parse(r.SQL)
	if err != nil {
		t.Fatalf("parse %q: %v", r.SQL, err)
	}
	return Enforce(mysql.Profile{}, mysql.Frontend{}, []Policy{tenantPolicy()}, q, tree, r)
}

// checkMySQLWrapped requires that Enforce credits nothing in sql as
// written and that it is woven to want, which Enforce accepts.
func checkMySQLWrapped(t *testing.T, sql, want string) {
	t.Helper()
	q := scanMySQL(t, sql)
	if ds := enforceMySQL(t, q); len(ds) != 1 || ds[0].Code != diagnostics.CodePolicyUnscoped {
		t.Errorf("%s: unwoven: want exactly one SQLETCH124, got %+v", sql, ds)
	}
	if got := weaveRender(t, mysql.Profile{}, mysql.Frontend{}, "-- name: Q :many\n"+sql+"\n", tenantPolicy()); got != want {
		t.Errorf("woven\n got: %s\nwant: %s", got, want)
	}
	if ds := enforceMySQL(t, Weave(mysql.Profile{}, mysql.Frontend{}, []Policy{tenantPolicy()}, q).Query); len(ds) != 0 {
		t.Errorf("%s: enforcement rejects the woven output: %+v", sql, ds)
	}
}

// checkMySQLCredited requires that the conjunct written in sql counts:
// Enforce accepts the query and Weave leaves it as it is.
func checkMySQLCredited(t *testing.T, sql string) {
	t.Helper()
	if ds := enforceMySQL(t, scanMySQL(t, sql)); len(ds) != 0 {
		t.Errorf("%s: not credited: %+v", sql, ds)
	}
	want := strings.ReplaceAll(sql, ":tenant_id", "?")
	if got := weaveRender(t, mysql.Profile{}, mysql.Frontend{}, "-- name: Q :many\n"+sql+"\n", tenantPolicy()); got != want {
		t.Errorf("woven although scoped\n got: %s\nwant: %s", got, want)
	}
}

// MySQL takes a whole expression between INTERVAL and its unit, so both
// ANDs of `t < n - INTERVAL 1 AND o.tenant_id = :tenant_id AND 1 DAY`
// belong to the quantity. The readers used to split there and credit the
// tenant comparison, which scopes nothing: every tenant's rows came back.
func TestIntervalQuantity_IsNotCredited(t *testing.T) {
	const p = "(o.tenant_id = ?)"
	for _, expr := range []string{
		"o.t < NOW() - INTERVAL 1 AND o.tenant_id = :tenant_id AND 1 DAY",
		"o.t < NOW() - interval 1 and o.tenant_id = :tenant_id and 1 day",
		"o.t < NOW() - INTERVAL 1 AND o.tenant_id = :tenant_id AND 1 DAY_HOUR",
		"o.t < NOW() - INTERVAL 1 AND o.tenant_id = :tenant_id AND 1 SQL_TSI_DAY",
		"o.t < NOW() - INTERVAL 1 BETWEEN 0 AND o.tenant_id = :tenant_id AND 1 DAY",
		// The first AND is the quantity's, so the second is BETWEEN's own.
		"o.t BETWEEN o.u - INTERVAL 1 AND 1 DAY AND o.tenant_id = :tenant_id",
		// An interval inside the quantity closes before the outer one.
		"o.t < NOW() - INTERVAL o.u < NOW() - INTERVAL 1 DAY AND o.tenant_id = :tenant_id AND 1 DAY",
		// A column spelled like an operator hides no unit.
		"o.t < NOW() - INTERVAL 1 AND o.tenant_id = :tenant_id AND any DAY",
		// A column named like a unit closes nothing.
		"o.t < NOW() - INTERVAL day AND o.tenant_id = :tenant_id AND 1 DAY",
	} {
		for _, tc := range []struct{ src, want string }{
			{"SELECT o.id FROM orders o WHERE " + expr, "SELECT o.id FROM orders o WHERE " + p + " AND (<E>)"},
			{"SELECT o.id FROM acc a LEFT JOIN orders o ON " + expr, "SELECT o.id FROM acc a LEFT JOIN orders o ON (<E>) AND " + p},
			{"DELETE FROM orders o WHERE " + expr, "DELETE FROM orders o WHERE " + p + " AND (<E>)"},
		} {
			checkMySQLWrapped(t, tc.src, strings.Replace(tc.want, "<E>", strings.ReplaceAll(expr, ":tenant_id", "?"), 1))
		}
	}
}

// A conjunct beside a complete interval stays credited.
func TestIntervalQuantity_ClosedIntervalKeepsTheCredit(t *testing.T) {
	for _, expr := range []string{
		"o.t < NOW() - INTERVAL 1 DAY AND o.tenant_id = :tenant_id",
		"o.t < NOW() - INTERVAL (1 + o.k) HOUR AND o.tenant_id = :tenant_id",
		"o.t < NOW() - INTERVAL day DAY AND o.tenant_id = :tenant_id",
		"o.t < NOW() - INTERVAL o.day DAY AND o.tenant_id = :tenant_id",
		"o.t < NOW() - INTERVAL -1 DAY AND o.tenant_id = :tenant_id",
		"o.t < NOW() - INTERVAL CASE WHEN o.a AND o.b THEN 1 ELSE 2 END DAY AND o.tenant_id = :tenant_id",
		"o.t < NOW() + INTERVAL 1 DAY - INTERVAL 2 MONTH AND o.tenant_id = :tenant_id",
		"o.tenant_id = :tenant_id AND o.t < NOW() - INTERVAL 1 YEAR_MONTH AND o.b",
	} {
		for _, from := range []string{"SELECT o.id FROM orders o WHERE ", "SELECT o.id FROM acc a LEFT JOIN orders o ON "} {
			checkMySQLCredited(t, from+expr)
		}
	}
	// PostgreSQL takes only a string constant, so nothing is open there.
	pg := "-- name: Q :many\nSELECT o.id FROM orders o WHERE o.t < now() - interval '1 day' AND o.tenant_id = :tenant_id\n"
	if ds := enforceOn(t, scanOne(t, pg), tenantPolicy()); len(ds) != 0 {
		t.Errorf("PostgreSQL: not credited: %+v", ds)
	}
}

// A name that is read as an INTERVAL or BETWEEN without its end stays
// open. The conjunct is woven behind an ON, so the ON is wrapped: without
// the parentheses the conjunct would read as a part of the open form and
// Enforce would refuse the query.
func TestIntervalQuantity_OpenEndOfAnOnIsWrapped(t *testing.T) {
	const from = "SELECT o.id FROM acc a LEFT JOIN orders o ON "
	for _, tail := range []string{"", " WHERE a.id > 0", " LEFT JOIN acc b ON b.id = a.id"} {
		checkMySQLWrapped(t, from+"o.k = INTERVAL(0, 1)"+tail, from+"(o.k = INTERVAL(0, 1)) AND (o.tenant_id = ?)"+tail)

		if strings.Contains(tail, "JOIN") {
			continue // a last column spelled like an operator hides the join: refused
		}
		src := "-- name: Q :many\n" + from + "o.k = between" + tail + "\n"
		res := weaveOne(t, src, tenantPolicy())
		noDiags(t, res)
		if got, want := renderSQL(t, res.Query), from+"(o.k = between) AND (o.tenant_id = $1)"+tail; got != want {
			t.Errorf("woven\n got: %s\nwant: %s", got, want)
		}
		if ds := enforceOn(t, res.Query, tenantPolicy()); len(ds) != 0 {
			t.Errorf("enforcement rejects the woven output: %+v", ds)
		}
	}
}

func TestIntervalQuantity_DialectsWithOne(t *testing.T) {
	for _, tc := range []struct {
		p    dialect.LexerProfile
		want bool
	}{{mysql.Profile{}, true}, {postgres.Profile{}, false}, {sqlite.Profile{}, false}} {
		if _, got := tc.p.(dialect.IntervalQuantity); got != tc.want {
			t.Errorf("%T: IntervalQuantity = %v, want %v", tc.p, got, tc.want)
		}
	}
}
