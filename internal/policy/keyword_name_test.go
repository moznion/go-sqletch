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

// A reserved clause word that is part of a name ends no clause: MySQL's
// user variables (`@limit`), a qualifier before its dot (`group.k`), and
// the GROUP of PostgreSQL's WITHIN GROUP. Each used to end the scan, so
// a depth-0 OR behind it was not seen: the conjunct was woven without
// the wrap, or a hand-written one credited, and the OR's other operand
// returned every tenant's rows.
func TestKeywordInName_DoesNotEndTheClause(t *testing.T) {
	my, myFE := mysql.Profile{}, mysql.Frontend{}
	pg, pgFE := postgres.Profile{}, postgres.Frontend{}
	cases := []struct {
		name      string
		profile   dialect.LexerProfile
		fe        dialect.Frontend
		sql, want string
	}{
		{
			"variable in WHERE", my, myFE,
			"SELECT o.id FROM orders o WHERE o.v = @limit OR o.w = 0",
			"SELECT o.id FROM orders o WHERE (o.tenant_id = ?) AND (o.v = @limit OR o.w = 0)",
		},
		{
			"variable in WHERE, clause follows", my, myFE,
			"SELECT o.id FROM orders o WHERE o.v < @a.order OR o.w = 0 LIMIT 5",
			"SELECT o.id FROM orders o WHERE (o.tenant_id = ?) AND (o.v < @a.order OR o.w = 0) LIMIT 5",
		},
		{
			"system variable in WHERE", my, myFE,
			"SELECT o.id FROM orders o WHERE o.v = @@session.group OR o.w = 0",
			"SELECT o.id FROM orders o WHERE (o.tenant_id = ?) AND (o.v = @@session.group OR o.w = 0)",
		},
		{
			"variable beside a hand-written conjunct", my, myFE,
			"SELECT o.id FROM orders o WHERE o.tenant_id = :tenant_id AND o.v = @limit OR o.w = 0",
			"SELECT o.id FROM orders o WHERE (o.tenant_id = ?) AND (o.tenant_id = ? AND o.v = @limit OR o.w = 0)",
		},
		{
			"qualifier in WHERE", my, myFE,
			"SELECT o.id FROM orders o JOIN acc `group` ON group.id = o.acc_id WHERE group.k = 1 OR o.w = 0",
			"SELECT o.id FROM orders o JOIN acc `group` ON group.id = o.acc_id WHERE (o.tenant_id = ?) AND (group.k = 1 OR o.w = 0)",
		},
		{
			"variable in ON", my, myFE,
			"SELECT o.id FROM acc a LEFT JOIN orders o ON o.v = @limit OR o.w = 0",
			"SELECT o.id FROM acc a LEFT JOIN orders o ON (o.v = @limit OR o.w = 0) AND (o.tenant_id = ?)",
		},
		{
			"qualifier in ON", my, myFE,
			"SELECT o.id FROM acc `group` LEFT JOIN orders o ON group.id = o.acc_id OR o.w = 0",
			"SELECT o.id FROM acc `group` LEFT JOIN orders o ON (group.id = o.acc_id OR o.w = 0) AND (o.tenant_id = ?)",
		},
		{
			"column with a leading digit in WHERE", my, myFE,
			"SELECT o.id FROM orders o WHERE o.1limit = 1 OR o.w = 0",
			"SELECT o.id FROM orders o WHERE (o.tenant_id = ?) AND (o.1limit = 1 OR o.w = 0)",
		},
		{
			"CASE … END spelled by columns with a leading digit", my, myFE,
			"SELECT o.id FROM orders o WHERE o.1case = 1 OR o.1end = 1",
			"SELECT o.id FROM orders o WHERE (o.tenant_id = ?) AND (o.1case = 1 OR o.1end = 1)",
		},
		{
			"column with a leading digit after a reserved qualifier", my, myFE,
			"SELECT o.id FROM orders o JOIN acc `group` ON group.1id = o.acc_id WHERE group.1 = 1 OR o.w = 0",
			"SELECT o.id FROM orders o JOIN acc `group` ON group.1id = o.acc_id WHERE (o.tenant_id = ?) AND (group.1 = 1 OR o.w = 0)",
		},
		{
			"column with a leading digit compared with a variable named like a construct", my, myFE,
			"SELECT o.id FROM orders o JOIN acc `group` ON group.1id = o.acc_id WHERE group.1col = @end_date OR o.w = 0",
			"SELECT o.id FROM orders o JOIN acc `group` ON group.1id = o.acc_id WHERE (o.tenant_id = ?) AND (group.1col = @end_date OR o.w = 0)",
		},
		{
			"column with a leading digit in ON", my, myFE,
			"SELECT o.id FROM acc a LEFT JOIN orders o ON o.acc_id = a.1where OR o.w = 0",
			"SELECT o.id FROM acc a LEFT JOIN orders o ON (o.acc_id = a.1where OR o.w = 0) AND (o.tenant_id = ?)",
		},
		{
			"qualified table with a leading digit beside the policy's table", my, myFE,
			"SELECT o.id FROM acc LEFT JOIN orders o ON 1, db.1abc",
			"SELECT o.id FROM acc LEFT JOIN orders o ON 1 AND (o.tenant_id = ?), db.1abc",
		},
		{
			"WITHIN GROUP in a sublink's WHERE", pg, pgFE,
			"SELECT count(*) FROM acc a HAVING EXISTS (SELECT 1 FROM orders o WHERE o.tenant_id = :tenant_id AND o.v > percentile_cont(0.5) WITHIN GROUP (ORDER BY a.id) OR o.w = 0)",
			"SELECT count(*) FROM acc a HAVING EXISTS (SELECT 1 FROM orders o WHERE (o.tenant_id = $1) AND (o.tenant_id = $1 AND o.v > percentile_cont(0.5) WITHIN GROUP (ORDER BY a.id) OR o.w = 0))",
		},
		{
			"WITHIN GROUP in ON", pg, pgFE,
			"SELECT count(*) FROM acc a HAVING EXISTS (SELECT 1 FROM acc b LEFT JOIN orders o ON o.v > percentile_cont(0.5) WITHIN GROUP (ORDER BY a.id) OR o.w = 0)",
			"SELECT count(*) FROM acc a HAVING EXISTS (SELECT 1 FROM acc b LEFT JOIN orders o ON (o.v > percentile_cont(0.5) WITHIN GROUP (ORDER BY a.id) OR o.w = 0) AND (o.tenant_id = $1))",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			src := "-- name: Q :many\n" + tc.sql + "\n"
			f, diags := template.NewScanner(tc.profile).ScanFile("t.sql", []byte(src))
			if diagnostics.HasErrors(diags) || len(f.Queries) != 1 {
				t.Fatalf("scan: %+v", diags)
			}
			enforce := func(q *template.QueryTemplate) []diagnostics.Diagnostic {
				t.Helper()
				r, err := ast.Render(tc.profile, q, nil)
				if err != nil {
					t.Fatal(err)
				}
				tree, err := tc.fe.Parse(r.SQL)
				if err != nil {
					t.Fatalf("parse %q: %v", r.SQL, err)
				}
				return Enforce(tc.profile, tc.fe, []Policy{tenantPolicy()}, q, tree, r)
			}
			if ds := enforce(f.Queries[0]); len(ds) != 1 || ds[0].Code != diagnostics.CodePolicyUnscoped {
				t.Errorf("unwoven: want exactly one SQLETCH124, got %+v", ds)
			}
			if got := weaveRender(t, tc.profile, tc.fe, src, tenantPolicy()); got != tc.want {
				t.Errorf("woven\n got: %s\nwant: %s", got, tc.want)
			}
			res := Weave(tc.profile, tc.fe, []Policy{tenantPolicy()}, f.Queries[0])
			if ds := enforce(res.Query); len(ds) != 0 {
				t.Errorf("enforcement rejects the woven output: %+v", ds)
			}
		})
	}
}

// The words still end the clause where they are keywords.
func TestKeywordInName_RealClausesStillEnd(t *testing.T) {
	cases := []struct {
		name    string
		profile dialect.LexerProfile
		where   string // up to the ¦, where the clause must end
		segs    int
		or      bool
	}{
		{"number after OR", postgres.Profile{}, "o.v = 1 OR.5 < o.w¦", 2, true},
		{"number after OR", sqlite.Profile{}, "o.v = 1 OR.5 < o.w¦", 2, true},
		{"column named within before GROUP BY", postgres.Profile{}, "o.v = within¦ GROUP BY o.id, a OR b", 1, false},
		{"column named within behind AT TIME ZONE", postgres.Profile{}, "o.v OR o.ts < now() AT TIME ZONE within¦ GROUP BY o.id", 2, true},
		{"the same with a comment", postgres.Profile{}, "o.v OR o.ts < now() AT TIME ZONE within¦ GROUP /* ( */ BY o.id", 2, true},
		{"bare @ before LIMIT", mysql.Profile{}, "o.v = @¦ LIMIT 5", 1, false},
		{"variable before LIMIT", mysql.Profile{}, "o.v = @x¦ LIMIT 5", 1, false},
		{"variable before OFFSET", mysql.Profile{}, "o.v = @x¦ OFFSET 5", 1, false},
	}
	for _, tc := range cases {
		clause, tail, _ := strings.Cut("SELECT o.id FROM orders o WHERE "+tc.where, "¦")
		text := clause + tail
		q := &template.QueryTemplate{Items: []template.Item{&template.Skeleton{Text: text, Span: diagnostics.Span{End: len(text)}}}}
		cs := whereClause(tc.profile, q)
		if !cs.lexOK || len(cs.segs) != tc.segs || cs.hasOR != tc.or || cs.end != len(clause) {
			t.Errorf("%s: %q: lexOK=%v segments=%v or=%v end=%d, want %d segments, or=%v, end=%d",
				tc.name, tc.where, cs.lexOK, cs.segs, cs.hasOR, cs.end, tc.segs, tc.or, len(clause))
		}
	}
}

// The set-operation scan splits operands by the same rule: a qualifier
// named like a set operator is no operator.
func TestKeywordInName_SetOpScan(t *testing.T) {
	text := "SELECT o.id FROM orders o JOIN acc `union` ON union.id = o.acc_id WHERE union.k = @except OR o.w = 0 UNION SELECT 1"
	q := &template.QueryTemplate{Items: []template.Item{&template.Skeleton{Text: text, Span: diagnostics.Span{End: len(text)}}}}
	elems, ok := setOpElems(mysql.Profile{}, q)
	if !ok {
		t.Fatal("the statement does not lex")
	}
	var ops []int
	for _, e := range elems {
		if e.tok.Kind == dialect.KindIdent && !e.dotted && setOpKeywords[e.up] {
			ops = append(ops, e.abs)
		}
	}
	if want := strings.LastIndex(text, "UNION"); len(ops) != 1 || ops[0] != want {
		t.Errorf("set operators at %v, want only %d", ops, want)
	}
}
