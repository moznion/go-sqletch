package mysql

import (
	"strings"
	"testing"

	"github.com/moznion/go-sqletch/internal/dialect"
)

// The profile skips the white space that the TiDB parser skips, and no
// other control byte: TestMySQLLexer_SpaceMatchesServer asks the server
// the same.
func TestLexer_SpaceMatchesParser(t *testing.T) {
	for b := byte(0); b <= 0x7F; b++ {
		if b > ' ' && b < 0x7F {
			continue
		}
		sql := "SELECT 1," + string([]byte{b}) + "2"
		_, err := Frontend{}.Parse(sql)
		tok, lexErr := Profile{}.NextToken([]byte(sql), len("SELECT 1,"))
		if lexErr != nil {
			t.Fatalf("0x%02X: %v", b, lexErr)
		}
		if space := tok.Kind == dialect.KindWhitespace; space != (err == nil) {
			t.Errorf("0x%02X: white space to the profile: %v, accepted by the parser: %v", b, space, err == nil)
		}
	}
}

// A derived table stays one when a form feed or a vertical tab follows its
// parenthesis: the relation locator must not enter it and take the column
// spelled like the table for the table.
func TestLocateRelations_SpaceBeforeSubquery(t *testing.T) {
	for _, sp := range []string{"\f", "\v", " \f\v\t"} {
		sql := "SELECT 1 FROM users u JOIN (" + sp + "SELECT 1, orders FROM stats o JOIN regions r ON 1) s ON 1 LEFT JOIN orders o ON 1"
		tree, err := Frontend{}.Parse(sql)
		if err != nil {
			t.Fatal(err)
		}
		rels := tree.Relations()
		if got, want := rels[len(rels)-1].Loc, strings.LastIndex(sql, "orders"); got != want {
			t.Errorf("%q: orders is located at %d, want %d", sp, got, want)
		}
	}
}
