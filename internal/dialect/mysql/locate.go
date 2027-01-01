package mysql

import (
	"strings"

	"github.com/moznion/go-sqletch/internal/dialect"
)

// The TiDB parser gives relation nodes no offsets, so this file reads the
// table references from the token stream and matches them with the tree's.
// The reading and the tree check each other: a location is assigned only
// when both hold the same table references, name, qualifier and alias
// included. A misreading of the text therefore cannot point a relation at
// another word of the statement (design 14 §11.40).

// refsStart says where a statement's table references begin.
type refsStart int

const (
	refsAfterFrom   refsStart = iota // SELECT … FROM refs, DELETE [t, …] FROM refs
	refsAfterUsing                   // DELETE FROM t, … USING refs
	refsAfterUpdate                  // UPDATE refs SET …
	refsAfterInsert                  // INSERT / REPLACE [INTO] table
	refsOfSetOp                      // the FROM of every operand, or its TABLE t
)

// tableRef is one table reference as the text spells it; name is "" for a
// derived table.
type tableRef struct {
	schema, name, alias string
	loc                 int // offset of the name (not of its qualifier), -1 for a derived table
}

// identity is the reference without its location.
func (r tableRef) identity() tableRef {
	r.loc = 0
	return r
}

func identityOf(r dialect.RelRef) tableRef {
	return tableRef{schema: r.Schema, name: r.Table, alias: r.Alias}
}

// locateRelations sets Loc on the named relations of a statement: all of
// them, or none (-1) when the text and the tree do not hold the same
// table references.
//
// The tree's order is the text's, except below a parenthesized RIGHT JOIN
// that TiDB rewrites to a LEFT JOIN with its operands swapped. Then the
// relations are matched by what they are, which needs each to be unique.
func locateRelations(sql string, start refsStart, rels []dialect.RelRef) {
	if len(rels) == 0 {
		return
	}
	r, ok := newRefsReader(sql)
	if !ok || !r.read(start) || len(r.refs) != len(rels) {
		return
	}
	inOrder := true
	for i, ref := range r.refs {
		inOrder = inOrder && ref.identity() == identityOf(rels[i])
	}
	if inOrder {
		for i, ref := range r.refs {
			rels[i].Loc = ref.loc
		}
		return
	}
	// Two references spelled alike share an entry, which the first relation
	// takes: the second one then finds none.
	byIdentity := map[tableRef]int{} // identity -> offset
	for _, ref := range r.refs {
		byIdentity[ref.identity()] = ref.loc
	}
	locs := make([]int, len(rels))
	for i, rel := range rels {
		loc, ok := byIdentity[identityOf(rel)]
		if !ok {
			return
		}
		delete(byIdentity, identityOf(rel))
		locs[i] = loc
	}
	for i := range rels {
		rels[i].Loc = locs[i]
	}
}

// refsReader reads table references (MySQL's table_references) from a
// statement the parser accepted.
type refsReader struct {
	src    []byte
	toks   []dialect.Token // significant tokens
	closer []int           // index of the ')' of the '(' at the same index
	query  []bool          // whether the '(' at the same index encloses a query
	refs   []tableRef
}

// newRefsReader reports false for text that does not lex or whose
// parentheses do not pair.
func newRefsReader(sql string) (*refsReader, bool) {
	r := &refsReader{src: []byte(sql)}
	var open []int
	for pos := 0; ; {
		tok, err := Profile{}.NextToken(r.src, pos)
		if err != nil {
			return nil, false
		}
		if tok.Kind == dialect.KindEOF {
			break
		}
		pos = tok.End
		switch tok.Kind {
		case dialect.KindWhitespace, dialect.KindLineComment, dialect.KindBlockComment:
			continue
		case dialect.KindLParen:
			open = append(open, len(r.toks))
		case dialect.KindRParen:
			if len(open) == 0 {
				return nil, false
			}
			r.closer[open[len(open)-1]] = len(r.toks)
			open = open[:len(open)-1]
		}
		r.toks = append(r.toks, tok)
		r.closer = append(r.closer, -1)
	}
	if len(open) > 0 {
		return nil, false
	}
	r.query = make([]bool, len(r.toks))
	for i := len(r.toks) - 1; i >= 0; i-- {
		r.query[i] = r.kind(i) == dialect.KindLParen && r.opensQuery(i)
	}
	return r, true
}

func (r *refsReader) kind(i int) dialect.TokenKind {
	if i < 0 || i >= len(r.toks) {
		return dialect.KindEOF
	}
	return r.toks[i].Kind
}

func (r *refsReader) is(i int, text string) bool {
	return i >= 0 && i < len(r.toks) && r.toks[i].Text == text
}

// word returns the token at i in upper case when it can be a keyword, and
// "" otherwise. A quoted word is a name. So is a part of a qualified name
// (`m.from`, `group.id`) and a variable's (`@from`), which MySQL accepts
// for reserved words too.
func (r *refsReader) word(i int) string {
	if r.kind(i) != dialect.KindIdent {
		return ""
	}
	tok := r.toks[i]
	if r.is(i-1, ".") || tok.End < len(r.src) && r.src[tok.End] == '.' {
		return ""
	}
	if tok.Start > 0 && r.src[tok.Start-1] == '@' {
		return ""
	}
	return dialect.ASCIIUpper(tok.Text)
}

// name returns the identifier at i, unquoted.
func (r *refsReader) name(i int) (string, bool) {
	switch r.kind(i) {
	case dialect.KindIdent:
		return r.toks[i].Text, true
	case dialect.KindQuotedIdent:
		t := r.toks[i].Text
		return strings.ReplaceAll(t[1:len(t)-1], "``", "`"), true
	}
	return "", false
}

// find returns the index after the first of the given keywords at or
// after i, outside parentheses.
func (r *refsReader) find(i int, words ...string) (int, bool) {
	for ; i < len(r.toks); i++ {
		if r.kind(i) == dialect.KindLParen {
			i = r.closer[i]
			continue
		}
		w := r.word(i)
		for _, want := range words {
			if w == want {
				return i + 1, true
			}
		}
	}
	return 0, false
}

// skip returns the index of the first token at or after i that is none of
// the given keywords.
func (r *refsReader) skip(i int, words ...string) int {
next:
	for {
		w := r.word(i)
		for _, s := range words {
			if w == s {
				i++
				continue next
			}
		}
		return i
	}
}

func (r *refsReader) read(start refsStart) bool {
	var i int
	var ok bool
	switch start {
	case refsOfSetOp:
		return r.setOperation()
	case refsAfterInsert:
		if i, ok = r.find(0, "INSERT", "REPLACE"); !ok {
			return false
		}
		_, ok = r.tableName(r.skip(i, "LOW_PRIORITY", "DELAYED", "HIGH_PRIORITY", "IGNORE", "INTO"))
		return ok
	case refsAfterUpdate:
		i, ok = r.find(0, "UPDATE")
		i = r.skip(i, "LOW_PRIORITY", "IGNORE")
	case refsAfterUsing:
		if i, ok = r.find(0, "FROM"); ok {
			i, ok = r.find(i, "USING")
		}
	default:
		i, ok = r.find(0, "FROM")
	}
	if !ok {
		return false
	}
	_, ok = r.references(i)
	return ok
}

// setOperation reads the FROM clause of every operand, or its `TABLE t`.
// A '(' where an operand can start opens a parenthesized operand, which
// the scan enters; any other one is skipped whole, a quantified
// `> ALL (SELECT …)` too.
func (r *refsReader) setOperation() bool {
	operand := true // at the start, after a set operator, inside an operand's '('
	for i := 0; i < len(r.toks); i++ {
		if r.kind(i) == dialect.KindLParen {
			if operand {
				continue
			}
			// The body of a WITH item: another item follows, or the
			// first operand.
			operand = r.word(i-1) == "AS"
			i = r.closer[i]
			continue
		}
		switch r.word(i) {
		case "UNION", "INTERSECT", "EXCEPT":
			operand = true
		case "ALL", "DISTINCT":
			// Keeps the position after a set operator; anywhere else
			// operand is false already.
		case "FROM":
			next, ok := r.references(i + 1)
			if !ok {
				return false
			}
			operand = false
			i = next - 1
		case "TABLE":
			// The operand `TABLE t`, which has no FROM and no alias.
			if !operand {
				continue
			}
			next, ok := r.tableName(i + 1)
			if !ok {
				return false
			}
			operand = false
			i = next - 1
		default:
			operand = false
		}
	}
	return true
}

// endsReferences reports the reserved words that can follow the table
// references of a statement.
func endsReferences(word string) bool {
	switch word {
	case "WHERE", "GROUP", "HAVING", "WINDOW", "ORDER", "LIMIT", "FETCH", "FOR", "LOCK",
		"INTO", "PROCEDURE", "UNION", "INTERSECT", "EXCEPT", "SET":
		return true
	}
	return false
}

// followsTable reports the reserved words that can follow a table name
// where an alias could stand.
func followsTable(word string) bool {
	switch word {
	case "ON", "USING", "JOIN", "INNER", "CROSS", "LEFT", "RIGHT", "NATURAL", "STRAIGHT_JOIN",
		"USE", "IGNORE", "FORCE", "PARTITION", "TABLESAMPLE":
		return true
	}
	return endsReferences(word)
}

// references reads the table references that start at i and returns the
// index of the token that ends them. Between two operands stand a comma or
// a join, and after an operand its ON or USING, whose parentheses are
// skipped: no comma and no JOIN stands outside them in an expression.
func (r *refsReader) references(i int) (int, bool) {
	groups := 0
	expectRef := true
	for i < len(r.toks) {
		tok := r.toks[i]
		if expectRef {
			switch {
			case tok.Kind == dialect.KindLParen && !r.query[i]:
				groups++
				i++
			case tok.Text == "{": // the ODBC join `{ OJ refs }`
				i += 2
			default:
				next, ok := r.reference(i)
				if !ok {
					return 0, false
				}
				i, expectRef = next, false
			}
			continue
		}
		word := r.word(i)
		switch {
		case tok.Kind == dialect.KindLParen:
			i = r.closer[i]
		case tok.Kind == dialect.KindRParen:
			if groups == 0 {
				return i, true // closes a parenthesized operand
			}
			groups--
		case tok.Kind == dialect.KindComma, word == "JOIN", word == "STRAIGHT_JOIN":
			expectRef = true
		case tok.Kind == dialect.KindSemicolon, endsReferences(word):
			return i, groups == 0
		}
		i++
	}
	return i, groups == 0 && !expectRef
}

// opensQuery reports whether the '(' at i encloses a query, not a group of
// table references. Both can start with further parentheses:
// `((SELECT …) UNION …) AS d` and `((SELECT …) AS d JOIN t)`. It reads the
// answer for the next '(' from r.query, which is filled from the end.
func (r *refsReader) opensQuery(i int) bool {
	if r.kind(i+1) != dialect.KindLParen {
		switch r.word(i + 1) {
		case "SELECT", "WITH", "VALUES", "TABLE":
			return true
		}
		return false
	}
	if !r.query[i+1] {
		return false
	}
	after := r.closer[i+1] + 1
	return r.kind(after) == dialect.KindRParen || endsReferences(r.word(after))
}

// reference reads one table or derived table with its alias and hints.
func (r *refsReader) reference(i int) (int, bool) {
	if r.word(i) == "LATERAL" {
		i++
	}
	if r.kind(i) == dialect.KindLParen {
		i = r.closer[i] + 1
		r.refs = append(r.refs, tableRef{loc: -1})
		i = r.alias(i)
		if r.kind(i) == dialect.KindLParen { // column list
			i = r.closer[i] + 1
		}
		return i, true
	}
	if r.word(i) == "DUAL" { // no relation in the tree
		return i + 1, true
	}
	i, ok := r.tableName(i)
	if !ok {
		return 0, false
	}
	if r.word(i) == "PARTITION" && r.kind(i+1) == dialect.KindLParen {
		i = r.closer[i+1] + 1
	}
	return r.indexHints(r.alias(i))
}

// tableName reads a table name with its optional qualifier.
func (r *refsReader) tableName(i int) (int, bool) {
	name, ok := r.name(i)
	if !ok {
		return 0, false
	}
	schema := ""
	if r.is(i+1, ".") {
		schema = name
		i += 2
		if name, ok = r.name(i); !ok {
			return 0, false
		}
	}
	r.refs = append(r.refs, tableRef{schema: schema, name: name, loc: r.toks[i].Start})
	return i + 1, true
}

// alias reads the optional alias of the last reference. TiDB's
// `AS OF TIMESTAMP …` is none.
func (r *refsReader) alias(i int) int {
	if r.word(i) == "AS" {
		if r.word(i+1) == "OF" && r.word(i+2) == "TIMESTAMP" {
			return i
		}
		i++
	} else if followsTable(r.word(i)) {
		return i
	}
	if name, ok := r.name(i); ok {
		r.refs[len(r.refs)-1].alias = name
		i++
	}
	return i
}

// indexHints skips `USE INDEX FOR ORDER BY (…)` and the like, whose FOR,
// JOIN, ORDER and GROUP are no clause or join.
func (r *refsReader) indexHints(i int) (int, bool) {
	for {
		switch r.word(i) {
		case "USE", "IGNORE", "FORCE":
		default:
			return i, true
		}
		i = r.skip(i+1, "INDEX", "KEY", "FOR", "JOIN", "ORDER", "GROUP", "BY")
		if r.kind(i) != dialect.KindLParen {
			return 0, false
		}
		i = r.closer[i] + 1
	}
}
