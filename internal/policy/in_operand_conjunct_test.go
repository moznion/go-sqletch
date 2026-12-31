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

// `@in` is an infix operator: the text before it is its left operand and
// the text after it goes on with the same expression. The clause scan
// used to end the conjunct at every construct, so the policy predicate
// written as that operand, `(o.tenant_id = :tenant_id) @in(:flags)`, read
// as a conjunct of its own: the weaver skipped the query and Enforce
// credited it, while a list holding 0 selects every other tenant's rows.

type inOperandDialect struct {
	name    string
	profile dialect.LexerProfile
	fe      dialect.Frontend
	in      string // the maximal rendering of @in
	ph      string // the first placeholder
}

func inOperandDialects() []inOperandDialect {
	return []inOperandDialect{
		{"postgres", postgres.Profile{}, postgres.Frontend{}, "= ANY($2)", "$1"},
		{"mysql", mysql.Profile{}, mysql.Frontend{}, "IN (?)", "?"},
		{"sqlite", sqlite.Profile{}, sqlite.Frontend{}, "IN (?)", "?"},
	}
}

func scanWith(t *testing.T, p dialect.LexerProfile, src string) *template.QueryTemplate {
	t.Helper()
	f, diags := template.NewScanner(p).ScanFile("t.sql", []byte(src))
	if diagnostics.HasErrors(diags) || len(f.Queries) != 1 {
		t.Fatalf("scan %q: %+v", src, diags)
	}
	return f.Queries[0]
}

func enforceWith(t *testing.T, d inOperandDialect, q *template.QueryTemplate) []diagnostics.Diagnostic {
	t.Helper()
	r, err := ast.Render(d.profile, q, nil)
	if err != nil {
		t.Fatal(err)
	}
	tree, err := d.fe.Parse(r.SQL)
	if err != nil {
		t.Fatalf("parse %q: %v", r.SQL, err)
	}
	return Enforce(d.profile, d.fe, []Policy{tenantPolicy()}, q, tree, r)
}

func TestInOperandConjunct_WovenAndNotCredited(t *testing.T) {
	// <P> is the woven conjunct, <IN> the rendered membership test.
	cases := []struct{ name, where, want string }{
		{
			"whole WHERE",
			"(o.tenant_id = :tenant_id) @in(:flags)",
			"<P> AND (o.tenant_id = <T>) <IN>",
		},
		{
			"last conjunct",
			"o.ok AND (o.tenant_id = :tenant_id) @in(:flags)",
			"<P> AND o.ok AND (o.tenant_id = <T>) <IN>",
		},
		{
			"first conjunct",
			"(o.tenant_id = :tenant_id) @in(:flags) AND o.ok",
			"<P> AND (o.tenant_id = <T>) <IN> AND o.ok",
		},
		{
			"without parentheses",
			"o.ok AND o.tenant_id = :tenant_id @in(:flags)",
			"<P> AND o.ok AND o.tenant_id = <T> <IN>",
		},
		{
			"text after the list",
			"(o.tenant_id = :tenant_id) @in(:flags) IS NOT NULL",
			"<P> AND (o.tenant_id = <T>) <IN> IS NOT NULL",
		},
	}
	for _, d := range inOperandDialects() {
		for _, tc := range cases {
			if d.name == "postgres" && tc.name == "without parentheses" {
				continue // `a = b = ANY(c)` is a syntax error there
			}
			t.Run(d.name+"/"+tc.name, func(t *testing.T) {
				src := "-- name: Q :many\nSELECT o.id FROM orders o WHERE " + tc.where + "\n"
				if diags := enforceWith(t, d, scanWith(t, d.profile, src)); len(diags) != 1 || diags[0].Code != diagnostics.CodePolicyUnscoped {
					t.Errorf("unwoven: want exactly one SQLETCH124, got %+v", diags)
				}
				want := "SELECT o.id FROM orders o WHERE " + strings.NewReplacer(
					"<P>", "(o.tenant_id = "+d.ph+")", "<T>", d.ph, "<IN>", d.in).Replace(tc.want)
				if got := weaveRender(t, d.profile, d.fe, src, tenantPolicy()); got != want {
					t.Errorf("the operand of @in was taken for the policy conjunct:\n got: %s\nwant: %s", got, want)
				}
				res := Weave(d.profile, d.fe, []Policy{tenantPolicy()}, scanWith(t, d.profile, src))
				if diags := enforceWith(t, d, res.Query); len(diags) != 0 {
					t.Errorf("enforcement rejects the woven output: %+v", diags)
				}
			})
		}
	}
}

// A conjunct of its own beside an @in one is still credited and not
// woven a second time.
func TestInOperandConjunct_OwnConjunctStaysCredited(t *testing.T) {
	for _, d := range inOperandDialects() {
		for _, where := range []string{
			"o.tenant_id = :tenant_id AND o.k @in(:flags)",
			"o.k @in(:flags) AND o.tenant_id = :tenant_id",
			"o.k @in(:flags) AND (o.tenant_id = :tenant_id) AND o.v @in(:vs)",
		} {
			src := "-- name: Q :many\nSELECT o.id FROM orders o WHERE " + where + "\n"
			q := scanWith(t, d.profile, src)
			if diags := enforceWith(t, d, q); len(diags) != 0 {
				t.Errorf("%s: %q not credited: %+v", d.name, where, diags)
			}
			plain, err := ast.Render(d.profile, q, nil)
			if err != nil {
				t.Fatal(err)
			}
			if got, want := weaveRender(t, d.profile, d.fe, src, tenantPolicy()), strings.TrimSpace(plain.SQL); got != want {
				t.Errorf("%s: %q woven twice:\n got: %s\nwant: %s", d.name, where, got, want)
			}
		}
	}
}

// Set-operation branches share the WHERE reader.
func TestInOperandConjunct_SetOpBranch(t *testing.T) {
	src := "-- name: Q :many\nSELECT o.id FROM orders o WHERE (o.tenant_id = :tenant_id) @in(:flags)\nUNION ALL\nSELECT i.id FROM order_items i WHERE i.tenant_id = :tenant_id\n"
	want := "SELECT o.id FROM orders o WHERE (o.tenant_id = $1) AND (o.tenant_id = $1) = ANY($2)\nUNION ALL\nSELECT i.id FROM order_items i WHERE i.tenant_id = $1"
	res := weaveOne(t, src, tenantPolicy())
	noDiags(t, res)
	if got := renderSQL(t, res.Query); got != want {
		t.Errorf("the operand of @in was taken for the branch's conjunct:\n got: %s\nwant: %s", got, want)
	}
	if diags := enforceOn(t, scanOne(t, src), tenantPolicy()); len(diags) != 1 || diags[0].Code != diagnostics.CodePolicyUnscoped {
		t.Errorf("unwoven: want exactly one SQLETCH124, got %+v", diags)
	}
}
