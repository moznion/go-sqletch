package policy

import (
	"slices"
	"strings"
	"testing"

	"github.com/moznion/go-sqletch/internal/diagnostics"
	"github.com/moznion/go-sqletch/internal/dialect"
	"github.com/moznion/go-sqletch/internal/template"
)

const (
	omissibleGroup = "@choose(m) @case(a) GROUP BY o.k @default @end"
	omissibleOrder = "@choose(m) @case(a) ORDER BY o.k @default @end"
	omissibleSort  = "@order-by(s) @key(a) o.k @end"
	omissibleSortD = "@order-by(s) @key(a) o.k @default @end"
)

// scanSortTail scans a query whose clause construct may be followed by
// text that starts no clause. The template scanner refuses it
// (SQLETCH008); the readers of this package do not rely on that.
func scanSortTail(t *testing.T, profile dialect.LexerProfile, src string) *template.QueryTemplate {
	t.Helper()
	f, diags := template.NewScanner(profile).ScanFile("t.sql", []byte(src))
	for _, d := range diags {
		if d.Code != diagnostics.CodeConjunctNeedsAnd {
			t.Fatalf("scan %q: %+v", src, diags)
		}
	}
	return f.Queries[0]
}

// A clause construct that can emit nothing ended the WHERE scan, so text
// behind it was not seen: `OR TRUE` is part of the sort key in one shape
// and of the WHERE in the other, where it returned every tenant's rows.
// PostgreSQL's R1 check refuses the ORDER BY forms; TiDB and rqlite
// report the start of the leftmost operand and do not.
func TestOmissibleClause_TextBehindItIsRefused(t *testing.T) {
	for _, d := range inOperandDialects() {
		for _, c := range []string{omissibleGroup, omissibleOrder, omissibleSort, omissibleSortD, omissibleGroup + " " + omissibleSort} {
			for _, where := range []string{
				"o.paid " + c + " OR TRUE",
				"o.tenant_id = :tenant_id " + c + " IS NOT TRUE",
				"o.tenant_id = :tenant_id " + c + " /* x */ OR (TRUE)",
				"o.tenant_id = :tenant_id " + c + " + 1",
				"o.tenant_id = :tenant_id " + c + " AND o.b OR TRUE",
			} {
				src := "-- name: Q :many\nSELECT o.k FROM orders o WHERE " + where + "\n"
				res := Weave(d.profile, d.fe, []Policy{tenantPolicy()}, scanSortTail(t, d.profile, src))
				if len(res.Diags) != 1 || res.Diags[0].Code != diagnostics.CodePolicyUnweavable ||
					!strings.Contains(res.Diags[0].Message, "can emit nothing") {
					t.Errorf("%s: %q: want SQLETCH125 about the construct, got %+v", d.name, where, res.Diags)
				}
				if ds := enforceWith(t, d, scanSortTail(t, d.profile, src)); len(ds) != 1 || ds[0].Code != diagnostics.CodePolicyUnscoped {
					t.Errorf("%s: %q: want exactly one SQLETCH124, got %+v", d.name, where, ds)
				}
			}
		}
	}
}

// Without a WHERE the woven one goes in front of the construct, and the
// text behind it joins that.
func TestOmissibleClause_NoWhereOfItsOwn(t *testing.T) {
	for _, d := range inOperandDialects() {
		for _, c := range []string{omissibleGroup, omissibleOrder, omissibleSort} {
			froms := []string{"SELECT o.k FROM orders o JOIN acc a ON a.id = o.acc_id "}
			if d.name != "mysql" {
				froms = append(froms, "SELECT 1 UNION "+froms[0])
			}
			for _, from := range froms {
				src := "-- name: Q :many\n" + from + c + " OR TRUE\n"
				res := Weave(d.profile, d.fe, []Policy{tenantPolicy()}, scanSortTail(t, d.profile, src))
				if len(res.Diags) != 1 || res.Diags[0].Code != diagnostics.CodePolicyUnweavable ||
					!strings.Contains(res.Diags[0].Message, "can emit nothing") {
					t.Errorf("%s: %q: want SQLETCH125 about the construct, got %+v", d.name, src, res.Diags)
				}
				src = "-- name: Q :many\n" + from + c + "\n"
				ok := Weave(d.profile, d.fe, []Policy{tenantPolicy()}, scanSortTail(t, d.profile, src))
				if len(ok.Diags) != 0 {
					t.Errorf("%s: %q: %+v", d.name, src, ok.Diags)
				}
				if ds := enforceWith(t, d, ok.Query); len(ds) != 0 {
					t.Errorf("%s: %q: enforcement rejects the woven output: %+v", d.name, src, ds)
				}
			}
		}
	}
}

// A conjunct-slot construct there ends no clause either. The template
// scanner refuses this one today; the reader does not rely on it.
func TestOmissibleClause_ConjunctConstructBehindIt(t *testing.T) {
	q := *scanOne(t, "-- name: Q :many\nSELECT o.k FROM orders o WHERE o.tenant_id = :tenant_id "+omissibleGroup+"\n")
	q.Items = append(slices.Clone(q.Items), &template.InExpr{Param: "ks"})
	cs := whereClause(inOperandDialects()[0].profile, &q)
	if cs.lexOK || cs.unreadable == "" {
		t.Errorf("an @in behind the construct was taken for the end of the clause: %+v", cs)
	}
}

// What can follow a WHERE stays legal, and so does any text behind a
// construct that always emits its clause.
func TestOmissibleClause_LegalTails(t *testing.T) {
	always := "@choose(m) @case(a) GROUP BY o.k @default GROUP BY o.v @end"
	for _, d := range inOperandDialects() {
		tails := []string{
			omissibleGroup, omissibleOrder, omissibleSort, omissibleSortD,
			omissibleSort + " LIMIT 5", omissibleGroup + " HAVING count(*) > 0",
			omissibleGroup + " ORDER BY o.k", omissibleGroup + " " + omissibleSort + " LIMIT 5",
			omissibleGroup + " -- x\n LIMIT 5",
			always + " , o.b", always + " HAVING o.k > 0 OR TRUE", omissibleSort + ";",
		}
		if d.name == "mysql" {
			tails = append(tails, omissibleSort+" FOR UPDATE", omissibleSort+" LOCK IN SHARE MODE")
		}
		if d.name != "mysql" {
			tails = append(tails, omissibleGroup+" UNION SELECT 1")
		}
		for _, tail := range tails {
			src := "-- name: Q :many\nSELECT o.k FROM orders o WHERE o.a OR o.b " + tail + "\n"
			got := weaveRender(t, d.profile, d.fe, src, tenantPolicy())
			if want := "SELECT o.k FROM orders o WHERE (o.tenant_id = " + d.ph + ") AND (o.a OR o.b)"; !strings.HasPrefix(got, want) {
				t.Errorf("%s: %q:\n got: %s\nwant: %s…", d.name, tail, got, want)
			}
			res := Weave(d.profile, d.fe, []Policy{tenantPolicy()}, scanWith(t, d.profile, src))
			if ds := enforceWith(t, d, res.Query); len(ds) != 0 {
				t.Errorf("%s: %q: enforcement rejects the woven output: %+v", d.name, tail, ds)
			}
		}
	}
}

// Behind a GROUP BY or HAVING of the statement the text joins that
// clause, which comes after the woven WHERE.
func TestOmissibleClause_BehindALaterClause(t *testing.T) {
	for _, d := range inOperandDialects() {
		for _, tail := range []string{
			"GROUP BY o.k " + omissibleOrder + " , o.b",
			"GROUP BY o.k HAVING o.k > 0 " + omissibleOrder + " OR TRUE",
		} {
			for _, from := range []string{"SELECT o.k FROM orders o ", "SELECT o.k FROM orders o WHERE o.a OR o.b "} {
				src := "-- name: Q :many\n" + from + tail + "\n"
				res := Weave(d.profile, d.fe, []Policy{tenantPolicy()}, scanSortTail(t, d.profile, src))
				if len(res.Diags) != 0 {
					t.Errorf("%s: %q: %+v", d.name, src, res.Diags)
					continue
				}
				if ds := enforceWith(t, d, res.Query); len(ds) != 0 {
					t.Errorf("%s: %q: enforcement rejects the woven output: %+v", d.name, src, ds)
				}
			}
		}
	}
}

// Behind a construct that always emits GROUP BY the text is more of the
// list, never a WHERE: a conjunct written there is not credited.
func TestOmissibleClause_ListTextIsNoWhere(t *testing.T) {
	for _, d := range inOperandDialects() {
		src := "-- name: Q :many\nSELECT o.k FROM orders o @choose(m) @case(a) GROUP BY o.k @default GROUP BY o.v @end , o.a AND o.tenant_id = :tenant_id AND o.b\n"
		if ds := enforceWith(t, d, scanWith(t, d.profile, src)); len(ds) != 1 || ds[0].Code != diagnostics.CodePolicyUnscoped {
			t.Errorf("%s: want exactly one SQLETCH124, got %+v", d.name, ds)
		}
		want := "SELECT o.k FROM orders o WHERE (o.tenant_id = " + d.ph + ")"
		if got := weaveRender(t, d.profile, d.fe, src, tenantPolicy()); !strings.HasPrefix(got, want) {
			t.Errorf("%s:\n got: %s\nwant: %s…", d.name, got, want)
		}
	}
}
