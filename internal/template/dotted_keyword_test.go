package template_test

import (
	"strings"
	"testing"

	"github.com/moznion/go-sqletch/internal/diagnostics"
	"github.com/moznion/go-sqletch/internal/dialect"
	"github.com/moznion/go-sqletch/internal/dialect/mysql"
	"github.com/moznion/go-sqletch/internal/dialect/postgres"
	"github.com/moznion/go-sqletch/internal/dialect/sqlite"
	"github.com/moznion/go-sqletch/internal/template"
)

// A part of a qualified name moves neither the clause context a construct
// is judged in nor the recorded clause positions, however it is spelled.
func TestScan_QualifiedNameIsNoClauseKeyword(t *testing.T) {
	scan := func(p dialect.LexerProfile, body string) (*template.QueryTemplate, []diagnostics.Diagnostic) {
		t.Helper()
		f, diags := template.NewScanner(p).ScanFile("t.sql", []byte("-- name: Q :many\n"+body+"\n"))
		if len(f.Queries) != 1 {
			t.Fatalf("%d queries in %q", len(f.Queries), body)
		}
		return f.Queries[0], diags
	}
	const choose = " AND\n@choose(m)\n@case(a) o.v\n@case(b) o.v OR o.w\n@end"

	// @choose over an expression belongs in the select list.
	for _, tc := range []struct {
		p    dialect.LexerProfile
		body string
	}{
		{postgres.Profile{}, "SELECT o.a FROM orders o WHERE o.select" + choose},
		{postgres.Profile{}, "SELECT o.a FROM orders o WHERE o . /* x */ select" + choose},
		{postgres.Profile{}, "SELECT o.a FROM orders o JOIN f ON f.select" + choose},
		{postgres.Profile{}, "DELETE FROM orders o WHERE o.select" + choose},
		{mysql.Profile{}, "SELECT o.a FROM orders o JOIN f AS `select` WHERE select.id" + choose},
	} {
		_, diags := scan(tc.p, tc.body)
		if len(diags) != 1 || diags[0].Code != diagnostics.CodeChooseStructure {
			t.Errorf("%q: want one %s, got %+v", tc.body, diagnostics.CodeChooseStructure, diags)
		}
	}

	// The positions are those of the real keywords.
	for _, tc := range []struct {
		p           dialect.LexerProfile
		body        string
		where, tail string // text that starts at WhereKwEnd / TailStart
	}{
		{postgres.Profile{}, "SELECT o.where, o.group FROM orders o WHERE o.c ORDER BY o.a", " o.c", ""},
		{postgres.Profile{}, "SELECT o.where FROM orders o JOIN b ON b.id = o.limit ORDER BY o.a", "", "ORDER BY"},
		{mysql.Profile{}, "SELECT o.a FROM orders o JOIN b AS `group` ON group.id = o.a ORDER BY o.a", "", "ORDER BY"},
		{sqlite.Profile{}, "SELECT o.a FROM orders o JOIN b AS offset ON offset.id = o.a LIMIT 1", "", "LIMIT"},
		{postgres.Profile{}, "SELECT o.a FROM orders o OFFSET.5", "", "OFFSET"},
		{postgres.Profile{}, "SELECT o.a FROM orders o WHERE.5 < o.a", ".5 <", ""},
		// The conflict clause after a join on a column named conflict, with a
		// column named cross before it.
		{sqlite.Profile{}, "INSERT INTO t (a) SELECT x.a FROM x JOIN y ON cross = y.id JOIN z ON conflict = 1 WHERE x.a > 0", " x.a > 0", ""},
	} {
		q, diags := scan(tc.p, tc.body)
		if len(diags) != 0 {
			t.Errorf("%q: %+v", tc.body, diags)
		}
		src := "-- name: Q :many\n" + tc.body + "\n"
		for _, c := range []struct {
			name string
			off  int
			want string
		}{{"WhereKwEnd", q.WhereKwEnd, tc.where}, {"TailStart", q.TailStart, tc.tail}} {
			if c.want == "" {
				if c.off >= 0 {
					t.Errorf("%q: %s = %d, want none", tc.body, c.name, c.off)
				}
			} else if c.off < 0 || !strings.HasPrefix(src[c.off:], c.want) {
				t.Errorf("%q: %s = %d, want the offset of %q", tc.body, c.name, c.off, c.want)
			}
		}
	}

	// A construct after such a name keeps its slot.
	q, diags := scan(postgres.Profile{}, "SELECT o.a FROM orders o WHERE o.select\n@if-present(x)\n AND o.b = :x\n@endif\nORDER BY o.a")
	if len(diags) != 0 || len(q.Items) < 2 {
		t.Fatalf("diagnostics: %+v", diags)
	}
	if c, ok := q.Items[1].(*template.IfPresent); !ok || c.Slot != template.SlotWhereConjunct {
		t.Errorf("item = %#v, want a WHERE conjunct", q.Items[1])
	}
}

// A conjunct that ends in a column named where is an anchor: the formatter
// does not write one behind it.
func TestFormat_QualifiedNameIsNoClauseKeyword(t *testing.T) {
	src := "-- name: Q :many\nSELECT o.a FROM orders o WHERE o.where\n@if-present(x)\n  AND o.b = :x\n@endif\n"
	got, diags := template.Format(postgres.Profile{}, "t.sql", []byte(src))
	if len(diags) != 0 || string(got) != src {
		t.Errorf("diagnostics %+v, got:\n%s", diags, got)
	}
}
