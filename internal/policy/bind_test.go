package policy

import (
	"testing"

	"github.com/moznion/go-sqletch/internal/diagnostics"
	"github.com/moznion/go-sqletch/internal/dialect"
)

// The placeholder is substituted everywhere but in a string literal.
func TestPolicyBind(t *testing.T) {
	pg, my, lite := pgKit.profile, mysqlKit.profile, sqliteKit.profile
	for _, tc := range []struct {
		profile  dialect.LexerProfile
		in, want string
		found    bool
	}{
		{pg, "{}.a = {}.b", "o.a = o.b", true},
		{pg, "{} .a = 1", "o .a = 1", true},
		{pg, `"{}".a = 1`, `"o".a = 1`, true},
		{pg, "{}.a <> '{}'", "o.a <> '{}'", true},
		{pg, "{}.a <> E'\\'{}' AND {}.b <> $x${}$x$", "o.a <> E'\\'{}' AND o.b <> $x${}$x$", true},
		{pg, "{}.a = 1 /* {} */ AND {}.b -- {}", "o.a = 1 /* o */ AND o.b -- o", true},
		{pg, "a = 1 -- {}", "a = 1 -- o", true},
		{pg, "a <> '{}'", "a <> '{}'", false},
		{pg, "a = 1", "a = 1", false},
		{my, "{}.a <> \"{}\" AND `{}`.b", "o.a <> \"{}\" AND `o`.b", true},
		{lite, `{}.a <> '{}' AND "{}".b AND [{}].c`, `o.a <> '{}' AND "o".b AND [o].c`, true},
	} {
		p := Policy{Predicate: tc.in}
		if got, found := p.bind(tc.profile, "o"); got != tc.want || found != tc.found {
			t.Errorf("bind(%q) = %q, %v; want %q, %v", tc.in, got, found, tc.want, tc.found)
		}
	}
}

// A predicate whose only {} is text has no relation to bind, so a nested
// read is refused like for any other such predicate (§14.1).
func TestWeave_PlaceholderOnlyInLiteral(t *testing.T) {
	p := Policy{Name: "p", Tables: []string{"orders"}, Predicate: "tags <> '{}'"}
	res := weaveOne(t, "-- name: Q :many\nSELECT o.id FROM orders AS o\n", p)
	noDiags(t, res)
	if got, want := renderSQL(t, res.Query), "SELECT o.id FROM orders AS o WHERE (tags <> '{}')"; got != want {
		t.Errorf("got %s, want %s", got, want)
	}
	src := "-- name: Q :many\nSELECT x.id FROM (SELECT o.id FROM orders AS o) AS x\n"
	if res := weaveOne(t, src, p); len(res.Diags) != 1 || res.Diags[0].Code != diagnostics.CodePolicyUnweavable {
		t.Errorf("nested read: %+v, want one SQLETCH125", res.Diags)
	}
	if diags := enforceOn(t, scanOne(t, src), p); len(diags) != 1 || diags[0].Code != diagnostics.CodePolicyUnscoped {
		t.Errorf("nested read: %+v, want one SQLETCH124", diags)
	}
}

// A `{}` in a comment counts as a reference: the conjunct goes to the ON
// clause of the join that null-extends the table. In the WHERE clause it
// would drop the rows without a match.
func TestWeave_PlaceholderInCommentKeepsOuterJoin(t *testing.T) {
	for _, tc := range []struct{ pred, want string }{
		{"tenant_id = 1 /* {} */", "SELECT a.id FROM accounts AS a LEFT JOIN orders AS o ON o.aid = a.id AND (tenant_id = 1 /* o */)"},
		// The documented place of a predicate without a placeholder (§D2).
		{"tenant_id = 1", "SELECT a.id FROM accounts AS a LEFT JOIN orders AS o ON o.aid = a.id WHERE (tenant_id = 1)"},
	} {
		p := Policy{Name: "p", Tables: []string{"orders"}, Predicate: tc.pred}
		res := weaveOne(t, "-- name: Q :many\nSELECT a.id FROM accounts AS a LEFT JOIN orders AS o ON o.aid = a.id\n", p)
		noDiags(t, res)
		if got := renderSQL(t, res.Query); got != tc.want {
			t.Errorf("%s:\n got %s\nwant %s", tc.pred, got, tc.want)
		}
		if diags := enforceOn(t, res.Query, p); len(diags) != 0 {
			t.Errorf("%s: enforce: %+v", tc.pred, diags)
		}
	}
}
