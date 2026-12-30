package template

import (
	"strings"
	"testing"

	"github.com/moznion/go-sqletch/internal/diagnostics"
)

// whenKindsSrc is a query with one @when block per condition.
func whenKindsSrc(conds ...string) string {
	var b strings.Builder
	b.WriteString("-- name: Q :many\nSELECT 1 FROM t WHERE TRUE\n")
	for _, c := range conds {
		b.WriteString("@when(" + c + ")\n  AND t.flag\n@end\n")
	}
	b.WriteString(";\n")
	return b.String()
}

// A @when parameter is typed by its literal and has one Go type, so every
// literal it is compared with in a query must be of one kind. A second
// kind used to pass the scan, and the generated guard compared a string
// field with an integer: code that does not compile.
func TestScan_When_LiteralKinds_Rejected(t *testing.T) {
	for _, tc := range []struct {
		name  string
		conds []string
		// bad are the conditions that must be reported, by index.
		bad []int
	}{
		{"string then integer", []string{"m = 'a'", "m = 1"}, []int{1}},
		{"integer then string", []string{"m = 1", "m = 'a'"}, []int{1}},
		{"string then boolean", []string{"m = 'a'", "m = true"}, []int{1}},
		{"boolean then string", []string{"m = false", "m = 'false'"}, []int{1}},
		{"integer then boolean", []string{"m = 1", "m = true"}, []int{1}},
		{"boolean then integer", []string{"m = true", "m = 1"}, []int{1}},
		{"not-equal conditions", []string{"m != 'a'", "m <> 1"}, []int{1}},
		{"mixed operators", []string{"m = 'a'", "m != 0"}, []int{1}},
		{"the first kind stands", []string{"m = 'a'", "m = 1", "m = 'b'", "m = true"}, []int{1, 3}},
		{"another parameter between", []string{"m = 'a'", "n = 1", "m = 2"}, []int{2}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			src := whenKindsSrc(tc.conds...)
			_, diags := scan(t, src)
			var got []diagnostics.Diagnostic
			for _, d := range diags {
				if d.Code != diagnostics.CodeWhenLiteralKinds {
					t.Errorf("unexpected diagnostic:\n%s", d.Render([]byte(src)))
					continue
				}
				got = append(got, d)
			}
			if len(got) != len(tc.bad) {
				t.Fatalf("want %d %s, got %d:\n%s", len(tc.bad), diagnostics.CodeWhenLiteralKinds, len(got), renderAll(diags, src))
			}
			for i, d := range got {
				want := "@when(" + tc.conds[tc.bad[i]] + ")"
				if text := src[d.Span.Start:d.Span.End]; text != want {
					t.Errorf("span covers %q, want the condition %q", text, want)
				}
				if d.Severity != diagnostics.Error {
					t.Errorf("severity = %v, want an error", d.Severity)
				}
				// The message states the rule and why; the hint the rewrite.
				for _, part := range []string{"\"m\"", "one kind", "one Go type"} {
					if !strings.Contains(d.Message, part) {
						t.Errorf("message lacks %q: %s", part, d.Message)
					}
				}
				if !strings.Contains(d.Hint, "separate parameter") {
					t.Errorf("hint must show the rewrite, got %q", d.Hint)
				}
			}
		})
	}
}

func TestScan_When_LiteralKinds_Accepted(t *testing.T) {
	for _, tc := range []struct {
		name  string
		conds []string
	}{
		{"strings", []string{"m = 'a'", "m = 'b'", "m != 'c'"}},
		{"integers", []string{"m = 1", "m = 2", "m != 0"}},
		{"booleans", []string{"m = true", "m = false", "m != TRUE"}},
		{"the same condition twice", []string{"m = 1", "m = 1"}},
		{"one kind per parameter", []string{"a = 'x'", "b = 1", "c = true", "a = 'y'", "b = 2", "c = false"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			scanClean(t, whenKindsSrc(tc.conds...))
		})
	}
}

// The rule is per query: a parameter name means nothing across queries.
func TestScan_When_LiteralKinds_PerQuery(t *testing.T) {
	scanClean(t, "-- name: A :many\nSELECT 1 FROM t WHERE TRUE\n@when(m = 'a')\n  AND t.flag\n@end\n;\n"+
		"-- name: B :many\nSELECT 1 FROM t WHERE TRUE\n@when(m = 1)\n  AND t.flag\n@end\n;\n")
}
