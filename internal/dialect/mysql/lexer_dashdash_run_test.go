package mysql

import (
	"errors"
	"fmt"
	"testing"

	"github.com/moznion/go-sqletch/internal/dialect"
)

// dashDashOpenBytes is every byte dashDashOpens accepts, listed by hand
// so that the tests do not read the set from the predicate they judge.
var dashDashOpenBytes = []byte{'\t', '\n', '\v', '\f', '\r', ' '}

// One predicate decides whether two dashes open a comment, and an
// operator run obeys it: the server lexes each `-` on its own
// (MY_LEX_MINUS_OR_COMMENT), so `1+--<VT>:x` is `1+` and a comment. The
// run used to stop only before space, tab, LF and CR; before VT and FF it
// absorbed the dashes, and the `:x` behind them was a parameter to
// sqletch and comment text to the server.
func TestLexer_DashDashInsideOperatorRun(t *testing.T) {
	for _, b := range dashDashOpenBytes {
		for _, run := range []string{"+", "-", "=-", "<=>", "@"} {
			t.Run(fmt.Sprintf("%s--0x%02X", run, b), func(t *testing.T) {
				src := "1" + run + "--" + string([]byte{b}) + ":x\n0"
				toks := lexAll(t, src)
				if len(toks) < 3 {
					t.Fatalf("%q: tokens = %v", src, toks)
				}
				if toks[1].Kind != dialect.KindOperator || toks[1].Text != run {
					t.Errorf("%q: second token = %v %q, want the operator %q", src, toks[1].Kind, toks[1].Text, run)
				}
				want := "--" + string([]byte{b}) + ":x"
				if b == '\n' {
					want = "--" // the comment ends at once; `:x` is live on the next line
				}
				if toks[2].Kind != dialect.KindLineComment || toks[2].Text != want {
					t.Errorf("%q: third token = %v %q, want the line comment %q", src, toks[2].Kind, toks[2].Text, want)
				}
				params := 0
				for _, tok := range toks {
					if tok.Kind == dialect.KindParamRef {
						params++
					}
				}
				wantParams := 0
				if b == '\n' {
					wantParams = 1
				}
				if params != wantParams {
					t.Errorf("%q: %d parameter tokens, want %d", src, params, wantParams)
				}
			})
		}
	}
}

// The same bytes outside an operator run, after each kind of token that
// can stand before the dashes.
func TestLexer_DashDashOutsideOperatorRun(t *testing.T) {
	for _, b := range dashDashOpenBytes {
		for _, before := range []string{"", "a ", "a", "1", "(", ")", ",", "'s'", "`q`", "?", ":p", "/* c */"} {
			src := before + "--" + string([]byte{b}) + ":x"
			toks := lexAll(t, src)
			var comment *dialect.Token
			for i := range toks {
				if toks[i].Kind == dialect.KindLineComment {
					comment = &toks[i]
					break
				}
			}
			want := "--" + string([]byte{b}) + ":x"
			if b == '\n' {
				want = "--"
			}
			if comment == nil || comment.Text != want {
				t.Errorf("%q: want the line comment %q, tokens = %v", src, want, toks)
			}
		}
	}
}

// End of input after the dashes opens a comment inside a run as well.
func TestLexer_DashDashAtEOFInsideOperatorRun(t *testing.T) {
	toks := lexAll(t, "1+--")
	if len(toks) < 3 || toks[1].Text != "+" || toks[2].Kind != dialect.KindLineComment || toks[2].Text != "--" {
		t.Errorf("`1+--`: tokens = %v, want 1, +, comment", toks)
	}
}

// Double negation stays an operator run: no byte outside the set ends it.
func TestLexer_DashDashOperatorRunKeepsNegation(t *testing.T) {
	for _, src := range []string{"1+--2", "1--2", "1+--:x", "1+--?", "1---2", "1+--(2)"} {
		for _, tok := range lexAll(t, src) {
			if tok.Kind == dialect.KindLineComment {
				t.Errorf("%q must not open a comment", src)
			}
		}
	}
	// Three dashes: the first is an operator, the last two open the comment.
	toks := lexAll(t, "1---\v:x")
	if len(toks) < 3 || toks[1].Text != "-" || toks[2].Kind != dialect.KindLineComment {
		t.Errorf("`1---<VT>:x`: tokens = %v, want 1, -, comment", toks)
	}
}

// A disputed byte is refused inside an operator run too, at the dashes.
func TestLexer_DashDashDisputedInsideOperatorRunRefused(t *testing.T) {
	var disputed []byte
	for b := 0x00; b <= 0x08; b++ {
		disputed = append(disputed, byte(b))
	}
	for b := 0x0E; b <= 0x1F; b++ {
		disputed = append(disputed, byte(b))
	}
	disputed = append(disputed, 0x7F, 0x85, 0xA0)
	for _, b := range disputed {
		src := []byte("SELECT 1+--" + string([]byte{b}) + ":x")
		pos := 0
		var err error
		for {
			var tok dialect.Token
			tok, err = Profile{}.NextToken(src, pos)
			if err != nil || tok.Kind == dialect.KindEOF {
				break
			}
			pos = tok.End
		}
		le, ok := errors.AsType[*dialect.LexError](err)
		if !ok {
			t.Errorf("byte 0x%02X after `+--`: want a LexError, got %v", b, err)
			continue
		}
		if le.Pos != 9 {
			t.Errorf("byte 0x%02X after `+--`: LexError at %d, want 9 (the dashes)", b, le.Pos)
		}
	}
}
