package ast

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

// lexTexts returns the token texts of sql, or ok=false when the profile
// cannot lex it. Runs of white space are one token however long.
func lexTexts(p dialect.LexerProfile, sql string) (out []string, ok bool) {
	src := []byte(sql)
	for pos := 0; ; {
		tok, err := p.NextToken(src, pos)
		if err != nil {
			return nil, false
		}
		switch tok.Kind {
		case dialect.KindEOF:
			return out, true
		case dialect.KindWhitespace:
			out = append(out, " ")
		default:
			out = append(out, tok.Text)
		}
		pos = tok.End
	}
}

// Every rendering of an accepted template has the template's tokens,
// with a placeholder for each parameter: writing the placeholder moves
// no boundary. Judged for every short text over the characters that can
// join a placeholder.
func TestRender_PlaceholderMovesNoTokenBoundary(t *testing.T) {
	parts := []string{"$", "x", "1", "'", " ", ":a", ":b", ".", "E", "=", "?", "@", "-", "\"", "\n"}
	for _, p := range []dialect.LexerProfile{postgres.Profile{}, mysql.Profile{}, sqlite.Profile{}} {
		accepted := 0
		check := func(s string) {
			src := "-- name: Q :many\nSELECT 2 " + s
			f, diags := template.NewScanner(p).ScanFile("q.sql", []byte(src))
			if diagnostics.HasErrors(diags) || len(f.Queries) != 1 {
				return
			}
			r, err := Render(p, f.Queries[0], nil)
			if err != nil {
				t.Errorf("%T %q: %v", p, s, err)
				return
			}
			want, ok := lexTexts(p, src[strings.Index(src, "\nSELECT"):])
			if !ok {
				t.Errorf("%T %q: accepted text that does not lex", p, s)
				return
			}
			accepted++
			num := map[string]string{}
			for i, w := range want {
				if len(w) < 2 || w[0] != ':' || w[1] == ':' {
					continue
				}
				if want[i] = "?"; dialect.StyleOf(p) == dialect.PlaceholderDollar {
					if num[w] == "" {
						num[w] = "$" + string(rune('1'+len(num)))
					}
					want[i] = num[w]
				}
			}
			got, ok := lexTexts(p, r.SQL)
			if !ok || strings.Join(got, "\x00") != strings.Join(want, "\x00") {
				t.Errorf("%T %q: rendered %q has tokens %q, want %q", p, s, r.SQL, got, want)
			}
		}
		var gen func(prefix string, left int)
		gen = func(prefix string, left int) {
			if strings.Contains(prefix, ":") {
				check(prefix)
			}
			if left == 0 || t.Failed() {
				return
			}
			for _, x := range parts {
				gen(prefix+x, left-1)
			}
		}
		gen("", 5)
		if accepted < 1000 && !t.Failed() {
			t.Errorf("%T: only %d texts were accepted", p, accepted)
		}
	}
}
