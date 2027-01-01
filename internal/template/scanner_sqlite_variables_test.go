package template

import (
	"strings"
	"testing"

	"github.com/moznion/go-sqletch/internal/diagnostics"
	"github.com/moznion/go-sqletch/internal/dialect/sqlite"
)

// SQLite reads `$x`, `@x`, `#x`, `:1` and `?1` as bind variables, also
// with `::` in the name or a parenthesized suffix. sqletch
// binds only its own `:name` parameters, so any other variable would
// reach the engine unbound, and SQLite binds NULL to it without an
// error. Each spelling is refused, in the skeleton and in a body.
func TestScan_SQLiteEngineVariablesAreRefused(t *testing.T) {
	for _, v := range []string{"$1", "$tid", "@tid", "@1", ":1", ":1a", "?", "?3",
		"#tid", "$::x", "@::x", ":::x", "$x(a)", "$a::b", "#a::b(c)"} {
		for name, src := range map[string]string{
			"skeleton": "-- name: Q :many\nSELECT t.id FROM t WHERE t.tenant_id = " + v + ";\n",
			"guarded body": "-- name: Q :many\nSELECT t.id FROM t WHERE TRUE\n@if-present(a)\n  AND t.a = :a AND t.tenant_id = " + v +
				"\n@endif\n;\n",
		} {
			for _, op := range []string{"=", "<>", "||", "- "} {
				glued := strings.Replace(src, "= "+v, op+v, 1)
				if !hasCode(scanProfile(t, sqlite.Profile{}, glued), diagnostics.CodePositionalParam) {
					t.Errorf("%s: want %s:\n%s", name, diagnostics.CodePositionalParam, glued)
				}
			}
			t.Run(v+" in "+name, func(t *testing.T) {
				diags := scanProfile(t, sqlite.Profile{}, src)
				for _, d := range diags {
					if d.Code == diagnostics.CodePositionalParam {
						return
					}
				}
				t.Fatalf("want %s, got %v", diagnostics.CodePositionalParam, diags)
			})
		}
	}
}

// A construct directly after an operator is a construct: the operator
// run ends before its `@`.
func TestScan_SQLiteConstructAfterOperator(t *testing.T) {
	src := "-- name: Q :many\nSELECT 1 +@choose(m) @case(a) 1 @case(b) 2 @end AS n FROM t;\n"
	f, diags := NewScanner(sqlite.Profile{}).ScanFile("test.sql", []byte(src))
	if diagnostics.HasErrors(diags) || len(f.Queries) != 1 {
		t.Fatalf("unexpected diagnostics: %v", diags)
	}
	for _, it := range f.Queries[0].Items {
		if _, ok := it.(*Choose); ok {
			return
		}
	}
	t.Fatalf("no @choose item in %+v", f.Queries[0].Items)
}

// What is not a variable stays accepted: `$` inside an identifier, a
// sqletch parameter, and the same characters inside strings.
func TestScan_SQLiteVariableLookalikesAreAccepted(t *testing.T) {
	src := "-- name: Q :many\nSELECT t.a$b, '$1 @x :1' FROM t WHERE t.id = :id AND t.\"@x\" = 1;\n"
	diags := scanProfile(t, sqlite.Profile{}, src)
	if diagnostics.HasErrors(diags) {
		t.Fatalf("unexpected diagnostics: %v", diags)
	}
}
