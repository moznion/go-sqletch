package dialect

import (
	"fmt"
	"strings"
)

// MaxParseDepth is the highest ParseDepth that reaches a dialect's
// parser. The parsers and the code that reads their trees recurse once or
// twice per nested node, and a stack overflow cannot be recovered from:
// libpg_query ends the process from about 20,000 nested operators on (8 MB C
// stack), and the walks over SQLite's tree from about 600,000 joins on.
const MaxParseDepth = 10_000

// CheckParseDepth refuses SQL whose tree could be too deep. Every call of
// a dialect's parser goes through it.
func CheckParseDepth(profile LexerProfile, sql string) error {
	if depth, pos := parseDepth(profile, sql, MaxParseDepth); depth > MaxParseDepth {
		return &ParseError{Pos: pos, Msg: fmt.Sprintf(
			"the expression or clause nests too deeply: sqletch parses at most %d tokens that no list separates, a parser runs out of stack on more", MaxParseDepth)}
	}
	return nil
}

// parseDepth returns an upper bound of the height of the tree that a
// parser builds from sql, in tokens, and stops at the token where it
// exceeds limit. A node needs at least one token of its own, so an item
// of a comma-separated list is at most as high as its tokens plus the
// highest bracket in it (`a+1+1+1` nests to the left once per operator).
// Items of one list are siblings, with two exceptions:
//
//   - a set operation nests across them
//     (`SELECT 1, 2 UNION SELECT 1, 2 UNION …`);
//   - a comma between FROM items is a join, which nests to the left like
//     every other (SQLite, MySQL), so it separates nothing. The same holds
//     between the tables of MySQL's `UPDATE a, b SET …`, and in a bracket
//     that stands where a table can: `FROM (a, b)`, `UPDATE IGNORE (a, b)`.
//     A word that only the next clause can start with ends the list.
//
// The lexer reads a run of operator characters as one token where a
// parser can find many (`+++1`), so a run counts its length. Text that
// the profile cannot read counts one per byte.
func parseDepth(profile LexerProfile, sql string, limit int) (depth, pos int) {
	type level struct {
		item   int // tokens of the current item
		inner  int // the highest bracket in the current item
		done   int // the highest finished item
		setOps int
		joins  bool // in a list of tables: a comma is a join
		table  bool // a table comes next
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
	prev := "" // the last token, a word in upper case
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
		text := tok.Text
		if tok.Kind == KindIdent {
			text = ASCIIUpper(text)
		}
		switch text {
		case "(", "[", "{":
			if len(open) > limit {
				return len(open), tok.Start
			}
			cur.item++
			open = append(open, level{joins: cur.table, table: cur.table})
		case ")", "]", "}":
			if len(open) > 1 {
				closeLevel()
			}
		case ",":
			if cur.joins {
				cur.item++
				cur.table = true
			} else {
				cur.done, cur.item, cur.inner = max(cur.done, cur.item+cur.inner), 0, 0
			}
		case ";":
			if len(open) == 1 {
				*cur = level{done: height(*cur)} // the next statement is a sibling
			}
		case "UNION", "INTERSECT", "EXCEPT", "MINUS":
			cur.setOps++ // the SELECT behind it ends the tables
		default:
			switch {
			case prev == ".": // a name, whatever it is spelled like
				cur.table = false
			case text == "UPDATE" && (prev == "FOR" || prev == "KEY" || prev == "ON"):
				cur.joins, cur.table = false, false // a locking clause, an upsert or a foreign key
			case text == "FROM" || text == "UPDATE":
				cur.joins, cur.table = true, true
			case strings.HasSuffix(text, "JOIN") || text == "USING":
				cur.table = cur.joins
			case text == "LOW_PRIORITY" || text == "IGNORE" || prev == "{":
				// Words in front of a table: modifiers, and the OJ of `{oj a JOIN b}`.
			case endsTables(profile, prev, text), cur.item == 0 && (text == "SELECT" || text == "VALUES" || text == "WITH"):
				cur.joins, cur.table = false, false
			default:
				cur.table = false
			}
			if tok.Kind == KindOperator {
				cur.item += len(text)
			} else {
				cur.item++
			}
		}
		prev = text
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

// endsTables reports whether word, in upper case, starts a clause with a
// list of its own behind the tables. It must be reserved: a word that can also be a name can
// stand within the list, and the commas behind it would be joins.
func endsTables(profile LexerProfile, prev, word string) bool {
	switch word {
	case "SET":
		return true
	case "SELECT", "VALUES": // of the next operand; rqlite/sql also reads `ON SELECT …`
		switch prev {
		case "UNION", "INTERSECT", "EXCEPT", "MINUS", "ALL", "DISTINCT":
			return true
		}
		return false
	case "FOR":
		return false // MySQL's `USE INDEX FOR JOIN (…)` belongs to a table
	}
	return prev != "FOR" && ClauseKeywordIsReserved(profile, word) // nor does `FOR ORDER BY` end one
}
