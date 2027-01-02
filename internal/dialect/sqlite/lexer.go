// Package sqlite implements the SQLite dialect driver (Tier 2). This
// file is the lexer profile: token boundaries only, no SQL
// understanding.
package sqlite

import (
	"bytes"

	"github.com/moznion/go-sqletch/internal/dialect"
)

type Profile struct{}

var (
	_ dialect.LexerProfile           = Profile{}
	_ dialect.AtVariables            = Profile{}
	_ dialect.Placeholders           = Profile{}
	_ dialect.InEmpty                = Profile{}
	_ dialect.CaseInsensitiveIdents  = Profile{}
	_ dialect.IdentFolds             = Profile{}
	_ dialect.TrailingJoinQual       = Profile{}
	_ dialect.FirstColumnMerges      = Profile{}
	_ dialect.ReservedClauseKeywords = Profile{}
	_ dialect.NullSums               = Profile{}
)

// ReservedClauseKeyword leaves out OFFSET, FETCH, FOR and WINDOW, which
// are legal bare columns in SQLite.
func (Profile) ReservedClauseKeyword(up string) bool {
	switch up {
	case "GROUP", "HAVING", "ORDER", "LIMIT", "RETURNING", "UNION", "INTERSECT",
		"EXCEPT", "SET":
		return true
	}
	return false
}

// PlaceholderStyle declares SQLite's '?' per-occurrence binding.
func (Profile) PlaceholderStyle() dialect.PlaceholderStyle { return dialect.PlaceholderQuestion }

// CaseInsensitiveIdents reports that SQLite resolves aliases and column
// references case-insensitively, so R3/R2 name matching must fold.
func (Profile) CaseInsensitiveIdents() bool { return true }

// FoldColumn folds identifier case for ASCII letters ONLY, as SQLite
// does (sqlite3StrICmp) for columns and relations alike and with no
// server configuration involved: `É` and `é` are different names, the
// Kelvin sign is not `k`.
func (Profile) FoldColumn(name string) string { return dialect.ASCIILower(name) }

// FoldRelationMay is FoldColumn: SQLite relation names fold the same way.
func (Profile) FoldRelationMay(name string) string { return dialect.ASCIILower(name) }

// FoldRelationMust is FoldColumn: there is no configuration to vary it.
func (Profile) FoldRelationMust(name string) string { return dialect.ASCIILower(name) }

// TrailingJoinQual reports that SQLite's join chain is strictly
// left-associative with an optional qualification after each operand:
// `a LEFT JOIN b JOIN c ON p` is `(a LEFT JOIN b) JOIN c ON p`.
func (Profile) TrailingJoinQual() bool { return true }

// BreaksToken is the end of tokenize.c's CC_DIGIT: a number directly in
// front of an identifier character is an illegal token. `?` is not.
func (Profile) BreaksToken(_, _ string, kind dialect.TokenKind, next string) bool {
	return kind == dialect.KindNumber && isIdentCont(next[0])
}

// FirstColumnMerges reports that `a JOIN b JOIN c USING (k)` compares
// a.k even when b has a k too.
func (Profile) FirstColumnMerges() bool { return true }

// RelationsVersion is the version of the relations record
// (dialect.RelationsRecord). A catalog without it can lack the tables and
// views whose name starts with "sqlite"; version 1 does not say which
// relations a virtual table reads, version 2 not which constraints delete a
// colliding row.
func (Profile) RelationsVersion() int { return 3 }

// ViewReadsVersion is the version of the rules of setViewReads
// (dialect.ViewReadsRecord). 1 left out a virtual table that a view reads
// in function form (`FROM docs('x')`); 2 records it.
func (Profile) ViewReadsVersion() int { return 2 }

// TableFunction lists the table-valued functions of the bundled engine
// that read no relation (dialect.TableFunctions). Every other name in
// function form can be a virtual table's.
func (Profile) TableFunction(name string) bool {
	switch dialect.ASCIILower(name) {
	case "json_each", "json_tree", "jsonb_each", "jsonb_tree", "generate_series":
		return true
	}
	return false
}

// NullSums reports that SQLite returns NULL for the sum of +Inf and -Inf. The
// declared type of a column does not rule them out.
func (Profile) NullSums() bool { return true }

// InEmptySQL is the arity-0 @in emission (FALSE even for NULL
// operands; SQLite allows a FROM-less SELECT with WHERE).
func (Profile) InEmptySQL() string { return "IN (SELECT NULL WHERE 0)" }

// isSpace is the engine's sqlite3Isspace.
func isSpace(c byte) bool { return c == ' ' || (c >= '\t' && c <= '\r') }

// byteOrderMark (U+FEFF) is white space where a token can start
// (tokenize.c CC_BOM) and an identifier character inside one.
const byteOrderMark = "\xEF\xBB\xBF"

// spaceEnd returns the end of the white space that starts at pos, or pos.
// A vertical tab continues a run of blanks but does not start one
// (tokenize.c: CC_ILLEGAL, accepted by CC_SPACE's sqlite3Isspace loop).
func spaceEnd(src []byte, pos int) int {
	blank := false // the previous byte is one of isSpace
	for pos < len(src) {
		switch {
		case isSpace(src[pos]) && (blank || src[pos] != '\v'):
			blank = true
			pos++
		case bytes.HasPrefix(src[pos:], []byte(byteOrderMark)):
			blank = false
			pos += len(byteOrderMark)
		default:
			return pos
		}
	}
	return pos
}

func isDigit(c byte) bool { return c >= '0' && c <= '9' }
func isHexDigit(c byte) bool {
	return isDigit(c) || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')
}
func isIdentStart(c byte) bool {
	return c == '_' || (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || c >= 0x80
}

// isIdentCont is SQLite's IdChar: alphanumerics, `_`, bytes >= 0x80,
// and `$` (tokenize.c; the engine runs `SELECT a$b FROM t`). A leading
// `$` is not an identifier start: it opens an engine variable.
func isIdentCont(c byte) bool { return isIdentStart(c) || isDigit(c) || c == '$' }

// AtVariableByte reports the characters of an @name bind variable. A
// template cannot use one: NextToken returns the token the scanner refuses.
func (Profile) AtVariableByte(c byte) bool { return isIdentCont(c) }

// SQLite operator characters, minus paren/comma handled separately.
// '@' is included for a bare one: template constructs are matched by
// the scanner *before* this profile ever sees the '@', and an '@' in
// front of an identifier character is an engine variable (NextToken).
func isOpChar(c byte) bool {
	switch c {
	case '+', '-', '*', '/', '<', '>', '=', '~', '!', '@', '%', '^', '&', '|':
		return true
	}
	return false
}

func (Profile) NextToken(src []byte, pos int) (dialect.Token, error) {
	if pos >= len(src) {
		return dialect.Token{Kind: dialect.KindEOF, Start: pos, End: pos}, nil
	}
	c := src[pos]
	mk := func(kind dialect.TokenKind, end int) (dialect.Token, error) {
		return dialect.Token{Kind: kind, Start: pos, End: end, Text: string(src[pos:end])}, nil
	}

	switch {
	case spaceEnd(src, pos) > pos:
		return mk(dialect.KindWhitespace, spaceEnd(src, pos))

	// SQLite line comments need no whitespace after the dashes, and end
	// ONLY at '\n' — SQLite's tokenizer (`c!='\n'`) and rqlite's scanner
	// (`case -1, '\n'`) alike. A lone '\r' does NOT end one (security
	// audit F12): ending it there let sqletch weave a predicate into
	// what the engine reads as comment text. The scanner rejects lone
	// CRs anyway (SQLETCH024); the profile still has to agree with the
	// engine.
	case c == '-' && pos+1 < len(src) && src[pos+1] == '-':
		i := pos + 2
		for i < len(src) && src[i] != '\n' {
			i++
		}
		return mk(dialect.KindLineComment, i)

	case c == '/' && pos+1 < len(src) && src[pos+1] == '*':
		// SQLite block comments do NOT nest: the first */ closes.
		i := pos + 2
		for i+1 < len(src) {
			if src[i] == '*' && src[i+1] == '/' {
				return mk(dialect.KindBlockComment, i+2)
			}
			i++
		}
		return dialect.Token{}, &dialect.LexError{Pos: pos, Msg: "unterminated block comment"}

	// Blob literal x'...' / X'...'.
	case (c == 'x' || c == 'X') && pos+1 < len(src) && src[pos+1] == '\'':
		i := pos + 2
		for i < len(src) && isHexDigit(src[i]) {
			i++
		}
		if i >= len(src) || src[i] != '\'' {
			return dialect.Token{}, &dialect.LexError{Pos: pos, Msg: "unterminated blob literal"}
		}
		return mk(dialect.KindString, i+1)

	case c == '\'':
		// Doubled quotes escape; backslash is literal in SQLite.
		end, err := lexQuoted(src, pos+1, '\'')
		if err != nil {
			return dialect.Token{}, err
		}
		return mk(dialect.KindString, end)

	case c == '"':
		end, err := lexQuoted(src, pos+1, '"')
		if err != nil {
			return dialect.Token{}, err
		}
		return mk(dialect.KindQuotedIdent, end)

	case c == '`':
		end, err := lexQuoted(src, pos+1, '`')
		if err != nil {
			return dialect.Token{}, err
		}
		return mk(dialect.KindQuotedIdent, end)

	case c == '[':
		// Bracket identifier: terminated by ']', no escaping.
		i := pos + 1
		for i < len(src) {
			if src[i] == ']' {
				return mk(dialect.KindQuotedIdent, i+1)
			}
			i++
		}
		return dialect.Token{}, &dialect.LexError{Pos: pos, Msg: "unterminated bracket identifier"}

	case c == '?':
		i := pos + 1
		for i < len(src) && isDigit(src[i]) {
			i++
		}
		return mk(dialect.KindPositionalParam, i)

	// The engine's other bind variables (variableEnd). sqletch binds
	// only its own `:name`, and SQLite binds NULL to a variable nobody
	// bound, so they share the token kind of `?`, which the scanner
	// refuses. A `:` before an identifier start is a sqletch parameter,
	// which never reaches the engine in that spelling.
	case (c == '$' || c == '@' || c == '#' || c == ':') &&
		(c != ':' || pos+1 >= len(src) || !isIdentStart(src[pos+1])):
		if end, ok := variableEnd(src, pos); ok {
			return mk(dialect.KindPositionalParam, end)
		}
		if c == '@' {
			return mk(dialect.KindOperator, opEnd(src, pos))
		}
		return mk(dialect.KindOther, pos+1)

	case c == ':':
		if pos+1 < len(src) && isIdentStart(src[pos+1]) {
			// A sqletch `:name` ends before `$` on every dialect: the
			// template parameter grammar is sqletch's, not the engine's.
			i := pos + 1
			for i < len(src) && isIdentCont(src[i]) && src[i] != '$' {
				i++
			}
			return mk(dialect.KindParamRef, i)
		}
		return mk(dialect.KindOther, pos+1)

	case c == '(':
		return mk(dialect.KindLParen, pos+1)
	case c == ')':
		return mk(dialect.KindRParen, pos+1)
	case c == ',':
		return mk(dialect.KindComma, pos+1)
	case c == ';':
		return mk(dialect.KindSemicolon, pos+1)

	case isDigit(c) || (c == '.' && pos+1 < len(src) && isDigit(src[pos+1])):
		return mk(dialect.KindNumber, lexNumber(src, pos))

	case isIdentStart(c):
		i := pos
		for i < len(src) && isIdentCont(src[i]) {
			i++
		}
		return mk(dialect.KindIdent, i)

	case isOpChar(c):
		return mk(dialect.KindOperator, opEnd(src, pos))

	default:
		return mk(dialect.KindOther, pos+1)
	}
}

// opEnd returns the end of the operator run starting at pos. A `@`
// behind another operator character is not part of the run: no SQLite
// operator holds one, and it can open a variable (`=@x`) or a template
// construct.
func opEnd(src []byte, pos int) int {
	i := pos
	for i < len(src) && isOpChar(src[i]) && (i == pos || src[i] != '@') {
		// operators never absorb a comment start
		if i+1 < len(src) && ((src[i] == '-' && src[i+1] == '-') || (src[i] == '/' && src[i+1] == '*')) {
			break
		}
		i++
	}
	if i == pos {
		i = pos + 1
	}
	return i
}

// variableEnd follows the engine's tokenizer for a variable that opens
// with `$`, `@`, `:` or `#` at pos (tokenize.c CC_DOLLAR and
// CC_VARALPHA, TK_VARIABLE): identifier characters, with `::` allowed
// anywhere among them, then an optional parenthesized suffix that runs
// to the first `)` and holds no whitespace. It is a variable when it
// has at least one identifier character; ok is false otherwise (`$`,
// `@::`), which the engine refuses as an illegal token. A suffix that
// never closes is illegal to the engine too: the name before it is
// still returned as a variable, so the scanner refuses it.
// TestLexer_EngineVariablesMatchSQLite holds this to the bundled engine.
func variableEnd(src []byte, pos int) (end int, ok bool) {
	n := 0
	i := pos + 1
	for i < len(src) {
		c := src[i]
		switch {
		case isIdentCont(c):
			n++
			i++
			continue
		case c == ':' && i+1 < len(src) && src[i+1] == ':':
			i += 2
			continue
		case c == '(' && n > 0:
			j := i + 1
			for j < len(src) && src[j] != ')' && src[j] != 0 && !isSpace(src[j]) {
				j++
			}
			if j < len(src) && src[j] == ')' {
				return j + 1, true
			}
		}
		break
	}
	return i, n > 0
}

// lexNumber returns the end of the numeric literal starting at pos,
// following SQLite's tokenizer (tokenize.c CC_DIGIT/CC_DOT, 3.46+
// digit separators): a hex literal is 0x/0X plus a hex digit run, a
// decimal is a digit run, at most ONE `.` and its digit run, then an
// exponent only when [Ee][+-]? is followed by a digit; `_` is accepted
// only between two digits, the one place the engine accepts it. The
// old loop absorbed every `.` (`1.2.3`), which SQLite reads as `1.2`
// then `.3`. Trailing identifier characters (`1x`) make the engine's
// token illegal, so that form never runs and is not modeled.
func lexNumber(src []byte, pos int) int {
	if src[pos] == '0' && pos+2 < len(src) && (src[pos+1] == 'x' || src[pos+1] == 'X') && isHexDigit(src[pos+2]) {
		return lexDigits(src, pos+2, isHexDigit)
	}
	i := pos
	if src[i] != '.' {
		i = lexDigits(src, i, isDigit)
	}
	if i < len(src) && src[i] == '.' {
		i++
		if i < len(src) && isDigit(src[i]) {
			i = lexDigits(src, i, isDigit)
		}
	}
	if i < len(src) && (src[i] == 'e' || src[i] == 'E') {
		j := i + 1
		if j < len(src) && (src[j] == '+' || src[j] == '-') {
			j++
		}
		if j < len(src) && isDigit(src[j]) {
			i = lexDigits(src, j, isDigit)
		}
	}
	return i
}

// lexDigits returns the end of the digit run starting at i (which must
// be a digit), with single `_` separators between digits.
func lexDigits(src []byte, i int, digit func(byte) bool) int {
	for i < len(src) {
		switch {
		case digit(src[i]):
			i++
		case src[i] == '_' && i+1 < len(src) && digit(src[i+1]):
			i += 2
		default:
			return i
		}
	}
	return i
}

// lexQuoted lexes from just after the opening quote to just after the
// closing quote. Doubled quotes escape; backslash is literal.
func lexQuoted(src []byte, i int, q byte) (int, error) {
	start := i
	for i < len(src) {
		if src[i] == q {
			if i+1 < len(src) && src[i+1] == q { // doubled quote
				i += 2
				continue
			}
			return i + 1, nil
		}
		i++
	}
	return 0, &dialect.LexError{Pos: start - 1, Msg: "unterminated quoted token"}
}

// NameResolution implements dialect.NameResolution.
func (Profile) NameResolution() dialect.Resolution {
	return dialect.Resolution{
		QualifierFallsThrough: true,
		ImplicitColumns:       []string{"rowid", "oid", "_rowid_"},
		RowKey:                []string{"rowid", "oid", "_rowid_"},
		RowKeyDefaulted:       true, // an INTEGER PRIMARY KEY is assigned
	}
}
