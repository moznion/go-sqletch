package dialect

import "fmt"

// MaxParseDepth is the highest ParseDepth that reaches a dialect's
// parser. The parsers and the code that reads their trees recurse once or
// twice per nested node, and a stack overflow cannot be recovered from:
// libpg_query ends the process from about 20,000 nested operators on (8 MB C
// stack), and the SQLite tree at some millions.
const MaxParseDepth = 10_000

// CheckParseDepth refuses SQL whose tree could be too deep. Every call of
// a dialect's parser goes through it.
func CheckParseDepth(profile LexerProfile, sql string) error {
	if depth, pos := parseDepth(profile, sql, MaxParseDepth); depth > MaxParseDepth {
		return &ParseError{Pos: pos, Msg: fmt.Sprintf(
			"the expression or clause nests too deeply: sqletch parses at most %d tokens that are not separated by a comma, a parser runs out of stack on more", MaxParseDepth)}
	}
	return nil
}

// parseDepth returns an upper bound of the height of the tree that a
// parser builds from sql, in tokens, and stops at the token where it
// exceeds limit. A node needs at least one token of its own, so an item
// of a comma-separated list is at most as high as its tokens plus the
// highest bracket in it (`a+1+1+1` nests to the left once per operator).
// Items of one list are siblings. A set operation nests across them:
// `SELECT 1, 2 UNION SELECT 1, 2 UNION …`.
//
// Text that the profile cannot read counts one per byte.
func parseDepth(profile LexerProfile, sql string, limit int) (depth, pos int) {
	type level struct {
		item   int // tokens of the current item
		inner  int // the highest bracket in the current item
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
	src := []byte(sql)
	for pos < len(src) {
		tok, err := profile.NextToken(src, pos)
		if err != nil {
			open[len(open)-1].item += len(src) - pos
			break
		}
		if tok.Kind == KindEOF {
			break
		}
		cur := &open[len(open)-1]
		switch tok.Kind {
		case KindWhitespace, KindLineComment, KindBlockComment:
			pos = tok.End
			continue
		}
		switch tok.Text {
		case "(", "[", "{":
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
			if tok.Kind == KindIdent && isSetOp(tok.Text) {
				cur.setOps++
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

func isSetOp(word string) bool {
	switch ASCIIUpper(word) {
	case "UNION", "INTERSECT", "EXCEPT", "MINUS":
		return true
	}
	return false
}
