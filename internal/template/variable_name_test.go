package template_test

import (
	"testing"

	"github.com/moznion/go-sqletch/internal/diagnostics"
	"github.com/moznion/go-sqletch/internal/dialect"
	"github.com/moznion/go-sqletch/internal/dialect/mysql"
	"github.com/moznion/go-sqletch/internal/dialect/sqlite"
	"github.com/moznion/go-sqletch/internal/template"
)

// A MySQL variable whose name starts like a construct is a variable,
// with or without white space before it, in the skeleton and in a body.
func TestScan_VariableNamedLikeAConstruct(t *testing.T) {
	scan := func(p dialect.LexerProfile, body string) []diagnostics.Diagnostic {
		_, diags := template.NewScanner(p).ScanFile("t.sql", []byte("-- name: Q :many\nSELECT id FROM t WHERE "+body+"\n"))
		return diags
	}
	for _, v := range []string{"@end_date", "@end1", "@end$x", "@end.x", "@endX", "@endé", "@in_x", "@when_x", "@case_id", "@key_1", "@default_v"} {
		for _, body := range []string{
			"a <=" + v, "a <= " + v, "a <= " + v + " AND b = 1",
			"b = 1 @if-present(x) AND a = :x AND c <= " + v + " @endif",
		} {
			if diags := scan(mysql.Profile{}, body); len(diags) != 0 {
				t.Errorf("%q: %+v", body, diags)
			}
		}
		// SQLite takes the same text for a bind variable of its own, which
		// sqletch never binds.
		for _, body := range []string{"a <= " + v, "b = 1 @if-present(x) AND a = :x AND c <= " + v + " @endif"} {
			if diags := scan(sqlite.Profile{}, body); len(diags) == 0 {
				t.Errorf("SQLite, %q: accepted", body)
			}
		}
	}
	// The bare word is still the construct.
	for _, body := range []string{"a <= @end", "a <= @end ", "a <= @end)", "a <= @end,b"} {
		if diags := scan(mysql.Profile{}, body); len(diags) == 0 || diags[0].Code != diagnostics.CodeConstructGrammar {
			t.Errorf("%q: want %s, got %+v", body, diagnostics.CodeConstructGrammar, diags)
		}
	}
}
