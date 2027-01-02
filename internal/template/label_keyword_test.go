package template_test

import (
	"strings"
	"testing"

	"github.com/moznion/go-sqletch/internal/diagnostics"
	"github.com/moznion/go-sqletch/internal/dialect/postgres"
	"github.com/moznion/go-sqletch/internal/template"
)

// A word after AS is an output label, so it moves neither the recorded
// clause positions nor the clause context a construct is judged in.
func TestScan_LabelIsNoClauseKeyword(t *testing.T) {
	scan := func(src string) (*template.QueryTemplate, []diagnostics.Diagnostic) {
		t.Helper()
		f, diags := template.NewScanner(postgres.Profile{}).ScanFile("t.sql", []byte(src))
		if len(f.Queries) != 1 {
			t.Fatalf("%d queries in %q", len(f.Queries), src)
		}
		return f.Queries[0], diags
	}

	src := "-- name: Q :many\nSELECT o.a AS where, o.b AS group FROM orders o WHERE o.c GROUP BY o.a\n"
	q, diags := scan(src)
	if len(diags) != 0 {
		t.Fatalf("diagnostics: %+v", diags)
	}
	if want := strings.Index(src, "WHERE") + len("WHERE"); q.WhereKwEnd != want {
		t.Errorf("WhereKwEnd = %d, want %d", q.WhereKwEnd, want)
	}

	src = "-- name: Q :many\nSELECT o.a AS where, o.b AS group FROM orders o GROUP BY o.a\n"
	q, _ = scan(src)
	if want := strings.Index(src, "GROUP BY"); q.WhereKwEnd != -1 || q.TailStart != want {
		t.Errorf("WhereKwEnd = %d, TailStart = %d, want -1 and %d", q.WhereKwEnd, q.TailStart, want)
	}

	// @in belongs in WHERE/HAVING: the label does not open one.
	_, diags = scan("-- name: Q :many\nSELECT o.a AS where, o.b @in(:xs) FROM orders o\n")
	if len(diags) != 1 || diags[0].Code != diagnostics.CodeConstructBadSlot {
		t.Errorf("@in after the label `where`: want one %s, got %+v", diagnostics.CodeConstructBadSlot, diags)
	}
}
