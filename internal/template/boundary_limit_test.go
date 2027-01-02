package template

import (
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/moznion/go-sqletch/internal/diagnostics"
)

// The boundary check remembers every end the text can have, and each
// fragment adds one. It must not run for a query that has too many
// guards: its time grows with the cube of their number, and the query is
// refused anyway.
func TestScan_NoBoundaryCheckBeyondTheGuardLimit(t *testing.T) {
	src := func(guards int) string {
		var b strings.Builder
		b.WriteString("-- name: Q :many\nSELECT id FROM t WHERE TRUE\n")
		for i := range guards {
			fmt.Fprintf(&b, "@if-present(p%d)\nAND a = :p%d\n@endif\n", i, i)
		}
		// Without the last fragment, `1` and `2` are composed as `12`.
		b.WriteString("AND r = 1@if-present(p0)\nAND b = :p0\n@endif2;\n")
		return b.String()
	}
	count := func(guards int, code diagnostics.Code) (n int) {
		_, diags := scan(t, src(guards))
		for _, d := range diags {
			if d.Code == code && (code != diagnostics.CodeConstructGrammar || strings.Contains(d.Message, "some shape of this query joins")) {
				n++
			}
		}
		return n
	}
	if got := count(MaxGuards, diagnostics.CodeConstructGrammar); got != 1 {
		t.Errorf("at the limit: %d boundary diagnostics, want 1", got)
	}
	if got := count(MaxGuards+1, diagnostics.CodeTooManyGuards); got != 1 {
		t.Errorf("beyond the limit: %d diagnostics of the limit, want 1", got)
	}
	if got := count(MaxGuards+1, diagnostics.CodeConstructGrammar); got != 0 {
		t.Errorf("beyond the limit: %d boundary diagnostics, want 0", got)
	}
}

// The same holds for a block with more alternatives than a shape key holds.
func TestScan_NoBoundaryCheckBeyondTheEncodingLimits(t *testing.T) {
	src := func(cases int) string {
		var b strings.Builder
		b.WriteString("-- name: Q :many\nSELECT id FROM t WHERE r = 1@if-present(p)\nAND b = :p\n@endif2\n@choose(s)\n")
		for i := range cases {
			fmt.Fprintf(&b, "@case(c%d)\nORDER BY c%d\n", i, i)
		}
		b.WriteString("@default\nORDER BY id\n@end;\n")
		return b.String()
	}
	joined := func(cases int) bool {
		_, diags := scan(t, src(cases))
		return slices.ContainsFunc(diags, func(d diagnostics.Diagnostic) bool {
			return strings.Contains(d.Message, "some shape of this query joins")
		})
	}
	if !joined(MaxChooseOrdinals - 1) {
		t.Error("at the limit: no boundary diagnostic")
	}
	if joined(MaxChooseOrdinals) {
		t.Error("beyond the limit: a boundary diagnostic")
	}
}
