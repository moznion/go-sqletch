package postgres

import (
	"fmt"

	"github.com/moznion/go-sqletch/internal/dialect"
)

// maxParseDepth is the highest parseDepth that reaches libpg_query. It
// recurses per nested node, and its C stack cannot be recovered: it ends
// the process from about 20,000 nested operators on (8 MB stack).
const maxParseDepth = 10_000

// checkParseDepth refuses SQL whose tree could be too deep.
func checkParseDepth(sql string) error {
	if depth, pos := parseDepth(sql, maxParseDepth); depth > maxParseDepth {
		return &dialect.ParseError{Pos: pos, Msg: fmt.Sprintf(
			"the expression or clause nests too deeply: sqletch parses at most %d tokens that no comma separates, the parser runs out of stack on more", maxParseDepth)}
	}
	return nil
}

// parseDepth returns an upper bound of the height of the tree that
// PostgreSQL's parser builds from sql, in tokens, and stops at the token
// where it exceeds limit. A node needs at least one token of its own, and
// every comma stands between siblings, so the part between two commas is at
// most as high as its tokens plus the highest bracket in it (`a+1+1+1`
// nests to the left once per operator). Only a set operation nests across
// commas (`SELECT 1, 2 UNION SELECT 1, 2 UNION …`).
//
// The lexer reads a run of operator characters as one token where the
// parser can find many (`+++1`), so a run counts its length. Text that the
// lexer cannot read counts one per byte.
func parseDepth(sql string, limit int) (depth, pos int) {
	type level struct {
		item   int // tokens since the last comma
		inner  int // the highest bracket among them
		done   int // the highest finished item
		setOps int
	}
	height := func(l level) int { return l.setOps + max(l.done, l.item+l.inner) }
	open := []level{{}}
	// closeLevel makes the innermost level a bracket of the one around it.
	closeLevel := func() {
		h := height(open[len(open)-1])
		open = open[:len(open)-1]
		outer := &open[len(open)-1]
		outer.inner = max(outer.inner, h)
	}
	setOp := false     // the last token is a word that can be a set operation
	qualified := false // the last token is the dot of a qualified name
	src := []byte(sql)
	for pos < len(src) {
		tok, err := Profile{}.NextToken(src, pos)
		if err != nil {
			open[len(open)-1].item += len(src) - pos
			break
		}
		if tok.Kind == dialect.KindEOF {
			break
		}
		cur := &open[len(open)-1]
		switch tok.Kind {
		case dialect.KindWhitespace, dialect.KindLineComment, dialect.KindBlockComment:
			pos = tok.End
			continue
		}
		text := tok.Text
		if tok.Kind == dialect.KindIdent {
			text = dialect.ASCIIUpper(text)
		}
		if setOp {
			// A set operation has an operand behind it, the name in
			// `1 AS union` has not. AS itself does not tell them apart: it
			// can be a name too (`1 AS as UNION SELECT 1`).
			switch text {
			case "SELECT", "VALUES", "TABLE", "ALL", "DISTINCT", "(":
				cur.item--
				cur.setOps++
			}
		}
		// Behind a dot stands a name (`t.union`, `s.union(1)`); the lexer
		// keeps the point of `1.` in the number.
		setOp = !qualified && (text == "UNION" || text == "INTERSECT" || text == "EXCEPT")
		qualified = text == "."
		switch text {
		case "(", "[", "{":
			if len(open) > limit {
				return len(open), tok.Start
			}
			cur.item++
			open = append(open, level{})
		case ")", "]", "}":
			if len(open) > 1 {
				closeLevel()
			}
		case ",":
			cur.done, cur.item, cur.inner = max(cur.done, cur.item+cur.inner), 0, 0
		case ";":
			if len(open) == 1 {
				*cur = level{done: height(*cur)} // the next statement is a sibling
			}
		default:
			if tok.Kind == dialect.KindOperator {
				cur.item += len(text)
			} else {
				cur.item++
			}
		}
		if h := height(open[len(open)-1]); h > limit {
			return h, tok.Start
		}
		pos = tok.End
	}
	for len(open) > 1 {
		closeLevel()
	}
	return height(open[0]), min(pos, max(len(src)-1, 0))
}
