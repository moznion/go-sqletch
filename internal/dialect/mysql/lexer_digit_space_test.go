package mysql_test

import (
	"slices"
	"strings"
	"testing"

	"github.com/moznion/go-sqletch/internal/dialect"
	"github.com/moznion/go-sqletch/internal/dialect/mysql"
)

// A name that starts with a digit is read after a name and a dot, and every
// white space character of the server ends it or stands beside the dot as a
// space does.
func TestLexer_DigitNameBesideWhiteSpace(t *testing.T) {
	lex := func(sql string) []string {
		var out []string
		for pos := 0; pos < len(sql); {
			tok, err := mysql.Profile{}.NextToken([]byte(sql), pos)
			if err != nil {
				t.Fatalf("%q at %d: %v", sql, pos, err)
			}
			if tok.Kind != dialect.KindWhitespace {
				out = append(out, tok.Text)
			}
			pos = tok.End
		}
		return out
	}
	want := []string{"SELECT", "e", ".", "1limit", "FROM", "db", ".", "2024events", "AS", "e", "WHERE", "e", ".", "1or", "=", "1"}
	sql := "SELECT e.1limit FROM db.2024events AS e WHERE e.1or = 1"
	beside := "SELECT e . 1limit FROM db. 2024events"
	for _, ws := range []string{" ", "\t", "\n", "\v", "\f", "\r\n"} {
		if got := lex(strings.ReplaceAll(sql, " ", ws)); !slices.Equal(got, want) {
			t.Errorf("white space %q: got %q", ws, got)
		}
		if got, space := lex(strings.ReplaceAll(beside, " ", ws)), lex(beside); !slices.Equal(got, space) {
			t.Errorf("white space %q beside the dot: got %q, with a space %q", ws, got, space)
		}
	}
}
