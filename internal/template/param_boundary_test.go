package template

import (
	"slices"
	"strings"
	"testing"

	"github.com/moznion/go-sqletch/internal/diagnostics"
	"github.com/moznion/go-sqletch/internal/dialect"
	"github.com/moznion/go-sqletch/internal/dialect/mysql"
	"github.com/moznion/go-sqletch/internal/dialect/postgres"
	"github.com/moznion/go-sqletch/internal/dialect/sqlite"
)

// PostgreSQL's placeholder starts with `$`, which continues a name and
// opens a dollar quote: `:a` directly behind a name or a `$` would be
// read as part of another token, so the text behind it would be other
// SQL than sqletch checked.
func TestScan_ParamJoiningTheTokenBeforeIsRefused_Postgres(t *testing.T) {
	for name, src := range map[string]string{
		"dollar quote": "SELECT o.id FROM orders o WHERE o.a = :a AND $:a$$ <> '' OR TRUE --$$\n",
		"tagged quote": "SELECT o.id FROM orders o WHERE $x:a$ = '' OR TRUE --$x:a$\n",
		"keyword":      "SELECT o.id FROM orders o WHERE o.a = 1 AND:a = 1\n",
		"name":         "SELECT o.id FROM orders o WHERE o.arr[o.lo:a] = 1\n",
		"if-present":   "SELECT o.id FROM orders o WHERE TRUE\n@if-present(a)\n AND NOT:a\n@endif\n",
		"when":         "SELECT o.id FROM orders o WHERE TRUE\n@when(m = 1)\n AND NOT:a\n@end\n",
		"choose":       "SELECT @choose(m) @case(x) 1 @case(y) NOT:a @end AS n FROM orders o\n",
		"default":      "SELECT @choose(m) @case(x) 1 @default NOT:a @end AS n FROM orders o\n",
		"order-by":     "SELECT o.id FROM orders o @order-by(s) @key(x) o.id + x:a @end\n",
		"order-by default": "SELECT o.id FROM orders o @order-by(s) @key(x) o.id " +
			"@default ORDER BY x:a @end\n",
		"filter-tree": "SELECT o.id FROM orders o WHERE TRUE AND @filter-tree(f) @predicate(x) NOT:a @end\n",
	} {
		src = "-- name: Q :many\n" + src
		diags := scanProfile(t, postgres.Profile{}, src)
		if !slices.ContainsFunc(diags, func(d diagnostics.Diagnostic) bool {
			return d.Code == diagnostics.CodeConstructGrammar && strings.Contains(d.Message, "directly follows")
		}) {
			t.Errorf("%s: want %s about the boundary, got %v:\n%s", name, diagnostics.CodeConstructGrammar, diags, src)
		}
	}
}

// The span is the parameter's.
func TestScan_ParamJoiningTheTokenBefore_Span(t *testing.T) {
	src := "-- name: Q :many\nSELECT o.id FROM o WHERE TRUE\n@if-present(a)\n AND o.b = NOT:a\n@endif\n"
	for _, d := range scanProfile(t, postgres.Profile{}, src) {
		if d.Code == diagnostics.CodeConstructGrammar {
			if got := src[d.Span.Start:d.Span.End]; got != ":a" {
				t.Errorf("span covers %q", got)
			}
			return
		}
	}
	t.Fatal("no diagnostic")
}

// MySQL takes `?` for a parameter only where no identifier character
// follows, and `$` is one that a `:name` leaves behind.
func TestScan_ParamInFrontOfADollarIsRefused_MySQL(t *testing.T) {
	src := "-- name: Q :many\nSELECT :a$b FROM o\n"
	if diags := scanProfile(t, mysql.Profile{}, src); !slices.ContainsFunc(diags, func(d diagnostics.Diagnostic) bool {
		return d.Code == diagnostics.CodeConstructGrammar && strings.Contains(d.Message, "directly in front of") &&
			src[d.Span.Start:d.Span.End] == ":a"
	}) {
		t.Errorf("want %s about the boundary, got %v", diagnostics.CodeConstructGrammar, diags)
	}
}

// A parameter that touches anything else keeps its boundary, and so
// does one behind a name on the dialects whose placeholder is `?`.
func TestScan_ParamTouchingItsNeighboursIsAccepted(t *testing.T) {
	const touching = "SELECT (:a)+:a-:a, '':a, o.\"x\":a, :a||'$' FROM o WHERE o.id=:a AND o.b>:a\n"
	const afterName = "SELECT o.id FROM o WHERE NOT:a AND:a = 1\n"
	for _, tc := range []struct {
		p   dialect.LexerProfile
		src string
	}{
		{postgres.Profile{}, touching},
		{postgres.Profile{}, "SELECT :a::text, $$:a$$, $x$:a$x$, a$b, o.arr[1:a] FROM o -- $:a\n"},
		{mysql.Profile{}, touching},
		{mysql.Profile{}, afterName},
		{sqlite.Profile{}, touching},
		{sqlite.Profile{}, afterName},
	} {
		if diags := scanProfile(t, tc.p, "-- name: Q :many\n"+tc.src); diagnostics.HasErrors(diags) {
			t.Errorf("%T: unexpected diagnostics %v:\n%s", tc.p, diags, tc.src)
		}
	}
}
