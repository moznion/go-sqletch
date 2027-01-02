package template

import (
	"strings"
	"testing"

	"github.com/moznion/go-sqletch/internal/diagnostics"
	"github.com/moznion/go-sqletch/internal/dialect"
	"github.com/moznion/go-sqletch/internal/dialect/mysql"
	"github.com/moznion/go-sqletch/internal/dialect/postgres"
	"github.com/moznion/go-sqletch/internal/dialect/sqlite"
)

// constructWordBodies puts %s, a construct word that does not end the
// body, into each kind of construct body.
var constructWordBodies = map[string]struct {
	words []string
	src   string
}{
	"if-present": {[]string{"key", "case", "default", "predicate"},
		"SELECT t.id FROM t WHERE TRUE\n@if-present(a)\n  AND t.a = :a AND t.b = @%s\n@endif\n"},
	"when": {[]string{"key", "case", "default", "predicate"},
		"SELECT t.id FROM t WHERE TRUE\n@when(a = 1)\n  AND t.b = @%s\n@end\n"},
	"choose": {[]string{"key", "predicate"},
		"SELECT @choose(m) @case(a) t.b = @%s @case(b) 0 @end AS n FROM t\n"},
	"order-by": {[]string{"case", "predicate"},
		"SELECT t.id FROM t @order-by(o) @key(a) t.b = @%s @key(b) t.id @end\n"},
	"filter-tree": {[]string{"case", "default", "key"},
		"SELECT t.id FROM t WHERE TRUE AND @filter-tree(f) @predicate(a) t.b = @%s @end\n"},
}

// SQLite reads such a word as its bind variable, which nobody binds and
// which shifts the bind indexes behind it, so it is refused like `@x`.
func TestScan_ConstructWordInBodyIsAnEngineVariable_SQLite(t *testing.T) {
	for name, tc := range constructWordBodies {
		for _, w := range tc.words {
			for _, suffix := range []string{"", "_x", "1", "::x", "(a)"} {
				src := "-- name: Q :many\n" + strings.Replace(tc.src, "%s", w+suffix, 1)
				if !hasCode(scanProfile(t, sqlite.Profile{}, src), diagnostics.CodePositionalParam) {
					t.Errorf("%s: want %s:\n%s", name, diagnostics.CodePositionalParam, src)
				}
			}
		}
	}
}

// On PostgreSQL `@` is an operator (absolute value), and on MySQL
// `@key` a user variable: neither is a bind variable, and the text of
// the body stays as written.
func TestScan_ConstructWordInBodyIsSQLElsewhere(t *testing.T) {
	for _, p := range []dialect.LexerProfile{postgres.Profile{}, mysql.Profile{}} {
		for name, tc := range constructWordBodies {
			for _, w := range tc.words {
				src := "-- name: Q :many\n" + strings.Replace(tc.src, "%s", w, 1)
				if diags := scanProfile(t, p, src); diagnostics.HasErrors(diags) {
					t.Errorf("%T %s: unexpected diagnostics %v:\n%s", p, name, diags, src)
				}
			}
		}
	}
}

// Both walks over a body read such a word with the token behind it: to
// PostgreSQL `@keyE'\'` is `@`, the name keyE and a one-character string,
// not an escape string that runs on past the marker.
func TestScan_ConstructWordInBodyKeepsTokenBoundary(t *testing.T) {
	src := `-- name: Q :many
SELECT @choose(m) @case(a) @keyE'\' @case(b) 0 @end AS n FROM t WHERE t.s = '';
`
	f, diags := NewScanner(postgres.Profile{}).ScanFile("test.sql", []byte(src))
	if diagnostics.HasErrors(diags) || len(f.Queries) != 1 {
		t.Fatalf("unexpected diagnostics: %v", diags)
	}
	for _, it := range f.Queries[0].Items {
		if c, ok := it.(*Choose); ok {
			if len(c.Cases) != 2 || c.Cases[0].Body != `@keyE'\'` || c.Cases[1].Body != "0" {
				t.Fatalf("cases = %+v", c.Cases)
			}
			return
		}
	}
	t.Fatal("no @choose item")
}
