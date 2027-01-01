package policy

import (
	"testing"

	"github.com/moznion/go-sqletch/internal/diagnostics"
	"github.com/moznion/go-sqletch/internal/dialect"
)

// The placeholder is substituted in code and quoted names, never in a
// literal or comment.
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
		{pg, "a = 1 -- {}", "a = 1 -- o", false},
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
