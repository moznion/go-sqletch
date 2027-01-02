// Package postgres implements the PostgreSQL dialect driver. This file
// is the lexer profile: token boundaries only, no SQL understanding.
package postgres

import (
	"bytes"
	"slices"
	"strings"

	"github.com/moznion/go-sqletch/internal/cache"
	"github.com/moznion/go-sqletch/internal/dialect"
)

type Profile struct{}

var (
	_ dialect.LexerProfile           = Profile{}
	_ dialect.Placeholders           = Profile{}
	_ dialect.ReservedClauseKeywords = Profile{}
	_ dialect.RowReferences          = Profile{}
	_ dialect.PartialColumnLists     = Profile{}
)

// ReservedClauseKeyword leaves out only SET, which PostgreSQL does not
// reserve.
func (Profile) ReservedClauseKeyword(up string) bool {
	switch up {
	case "GROUP", "HAVING", "ORDER", "LIMIT", "OFFSET", "FETCH", "FOR", "RETURNING",
		"WINDOW", "UNION", "INTERSECT", "EXCEPT":
		return true
	}
	return false
}

// PlaceholderStyle declares PostgreSQL's numbered-with-reuse binding.
func (Profile) PlaceholderStyle() dialect.PlaceholderStyle { return dialect.PlaceholderDollar }

// LiteralPrefixes are scan.l's xbstart, xhstart, xnstart, xusstart and
// xuistart. NextToken reads an E'…' string as one token.
func (Profile) LiteralPrefixes() []string { return []string{"b'", "x'", "n'", "u&'", "u&\""} }

// BreaksToken is scan.l's integer_junk, numeric_junk, real_junk and
// param_junk: a number or `$1` directly in front of a letter is an error.
// A `$` continues a name, so behind a number that ends in letters and
// digits it is one too: `1e5$` is the number 1 and the junk `e5$`.
func (Profile) BreaksToken(_, tok string, kind dialect.TokenKind, next string) bool {
	switch {
	case kind != dialect.KindNumber && kind != dialect.KindPositionalParam:
		return false
	case next[0] == '$' && kind == dialect.KindNumber:
		word := tok[strings.LastIndexAny(tok, ".+-")+1:]
		return strings.ContainsFunc(word, func(r rune) bool { return r < '0' || r > '9' })
	}
	return isIdentStart(next[0])
}

// TableInheritance reports that PostgreSQL has inheritance children and
// partitions (dialect.TableInheritance).
func (Profile) TableInheritance() bool { return true }

// RelationsVersion is the version of the relations record
// (dialect.RelationsRecord), cache.InheritanceVersion.
func (Profile) RelationsVersion() int { return cache.InheritanceVersion }

// NullabilityRecord reports that a PostgreSQL snapshot states the version
// of its nullability record (dialect.NullabilityRecord).
func (Profile) NullabilityRecord() bool { return true }

// PartialColumnLists reports that `WITH c (a) AS (SELECT 1, 2 AS b)` has
// the columns a and b (dialect.PartialColumnLists).
func (Profile) PartialColumnLists() bool { return true }

// RowReference reports that PostgreSQL reads a bare name that is no
// column as the row of the FROM item of that name (dialect.RowReferences).
// The system column names are columns of every table.
func (Profile) RowReference(name string) bool {
	return !slices.Contains(systemColumns, name)
}

var systemColumns = []string{"tableoid", "xmin", "cmin", "xmax", "cmax", "ctid"}

// NameResolution implements dialect.NameResolution.
func (Profile) NameResolution() dialect.Resolution {
	return dialect.Resolution{ImplicitColumns: systemColumns}
}

// isSpace is scan.l's {space} class, [ \t\n\r\f\v] (scansup.c's
// scanner_isspace must match it): form feed and vertical tab separate
// tokens exactly like a blank.
func isSpace(c byte) bool {
	return c == ' ' || c == '\t' || c == '\n' || c == '\r' || c == '\f' || c == '\v'
}
func isDigit(c byte) bool { return c >= '0' && c <= '9' }
func isIdentStart(c byte) bool {
	return c == '_' || (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || c >= 0x80
}
func isIdentCont(c byte) bool { return isIdentStart(c) || isDigit(c) || c == '$' }

// PostgreSQL operator characters (lexer rules), minus paren/comma
// handled separately. '@' is included: constructs are matched by the
// scanner *before* this profile ever sees the '@'.
func isOpChar(c byte) bool {
	switch c {
	case '+', '-', '*', '/', '<', '>', '=', '~', '!', '@', '#', '%', '^', '&', '|', '`', '?':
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
	case isSpace(c):
		i := pos
		for i < len(src) && isSpace(src[i]) {
			i++
		}
		return mk(dialect.KindWhitespace, i)

	// A line comment ends at '\n' or '\r', exactly as PostgreSQL's own
	// scanner (scan.l: non_newline = [^\n\r]) — which pg_query shares.
	// (MySQL/SQLite end only at '\n'; lone CRs are SQLETCH024 everywhere.)
	case c == '-' && pos+1 < len(src) && src[pos+1] == '-':
		i := pos + 2
		for i < len(src) && src[i] != '\n' && src[i] != '\r' {
			i++
		}
		return mk(dialect.KindLineComment, i)

	case c == '/' && pos+1 < len(src) && src[pos+1] == '*':
		depth := 1
		i := pos + 2
		for i < len(src) && depth > 0 {
			if i+1 < len(src) && src[i] == '/' && src[i+1] == '*' {
				depth++
				i += 2
			} else if i+1 < len(src) && src[i] == '*' && src[i+1] == '/' {
				depth--
				i += 2
			} else {
				i++
			}
		}
		if depth > 0 {
			return dialect.Token{}, &dialect.LexError{Pos: pos, Msg: "unterminated block comment"}
		}
		return mk(dialect.KindBlockComment, i)

	case c == '\'':
		end, err := lexQuoted(src, pos+1, '\'', false)
		if err != nil {
			return dialect.Token{}, err
		}
		return mk(dialect.KindString, end)

	case (c == 'e' || c == 'E') && pos+1 < len(src) && src[pos+1] == '\'':
		end, err := lexEString(src, pos)
		if err != nil {
			return dialect.Token{}, err
		}
		return mk(dialect.KindString, end)

	case c == '"':
		end, err := lexQuoted(src, pos+1, '"', false)
		if err != nil {
			return dialect.Token{}, err
		}
		return mk(dialect.KindQuotedIdent, end)

	case c == '$':
		// $tag$…$tag$ or $$…$$ dollar-quoted string; $1 positional.
		if end, ok := lexDollarQuote(src, pos); ok {
			if end < 0 {
				return dialect.Token{}, &dialect.LexError{Pos: pos, Msg: "unterminated dollar-quoted string"}
			}
			return mk(dialect.KindString, end)
		}
		if pos+1 < len(src) && isDigit(src[pos+1]) {
			i := pos + 1
			for i < len(src) && isDigit(src[i]) {
				i++
			}
			return mk(dialect.KindPositionalParam, i)
		}
		return mk(dialect.KindOther, pos+1)

	case c == ':':
		if pos+1 < len(src) && src[pos+1] == ':' {
			return mk(dialect.KindCast, pos+2)
		}
		if pos+1 < len(src) && isIdentStart(src[pos+1]) {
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

	case isIdentStart(c):
		i := pos
		for i < len(src) && isIdentCont(src[i]) {
			i++
		}
		return mk(dialect.KindIdent, i)

	case isDigit(c) || (c == '.' && pos+1 < len(src) && isDigit(src[pos+1])):
		return mk(dialect.KindNumber, lexNumber(src, pos))

	case isOpChar(c):
		i := pos
		for i < len(src) && isOpChar(src[i]) {
			// operators never absorb a comment start
			if i+1 < len(src) && ((src[i] == '-' && src[i+1] == '-') || (src[i] == '/' && src[i+1] == '*')) {
				break
			}
			i++
		}
		if i == pos {
			i = pos + 1
		}
		return mk(dialect.KindOperator, i)

	default:
		return mk(dialect.KindOther, pos+1)
	}
}

// lexNumber returns the end of the numeric literal starting at pos,
// following scan.l (PostgreSQL 16+):
//
//	decinteger  {decdigit}(_?{decdigit})*
//	hexinteger  0[xX](_?{hexdigit})+   (octinteger 0[oO], bininteger 0[bB])
//	numeric     ({decinteger}\.{decinteger}?)|(\.{decinteger})
//	numericfail {decinteger}\.\.      -> the integer alone
//	real        ({decinteger}|{numeric})[Ee][-+]?{decinteger}
//
// At most ONE `.` belongs to a number, and `1..` is ICONST `1` followed
// by DOT_DOT: absorbing every `.` and then an exponent used to read
// `0..E0$$` as number `0..E0` plus a dollar-quote opener, where
// PostgreSQL scans identifier `E0$$`. The *_junk / *fail forms
// (`1x`, `1_`, `0x`, `1e+`) are scan errors to PostgreSQL, so how they
// lex here never reaches a server.
func lexNumber(src []byte, pos int) int {
	if src[pos] == '0' && pos+1 < len(src) {
		var digit func(byte) bool
		switch src[pos+1] {
		case 'x', 'X':
			digit = isHexDigit
		case 'o', 'O':
			digit = func(c byte) bool { return c >= '0' && c <= '7' }
		case 'b', 'B':
			digit = func(c byte) bool { return c == '0' || c == '1' }
		}
		if digit != nil {
			if end := lexDigits(src, pos+2, digit, true); end > pos+2 {
				return end
			}
		}
	}
	i := pos
	if src[i] != '.' {
		i = lexDigits(src, i, isDigit, false)
		if i < len(src) && src[i] == '.' {
			if i+1 < len(src) && src[i+1] == '.' {
				return i // numericfail: `..` is DOT_DOT, not part of the number
			}
			i++
			if i < len(src) && isDigit(src[i]) {
				i = lexDigits(src, i, isDigit, false)
			}
		}
	} else {
		i = lexDigits(src, i+1, isDigit, false)
	}
	if i < len(src) && (src[i] == 'e' || src[i] == 'E') {
		j := i + 1
		if j < len(src) && (src[j] == '+' || src[j] == '-') {
			j++
		}
		if j < len(src) && isDigit(src[j]) {
			i = lexDigits(src, j, isDigit, false)
		}
	}
	return i
}

// lexDigits returns the end of a digit run starting at i in which single
// `_` separators sit between digits (scan.l's (_?{digit})); leadingSep
// also admits a separator before the first digit (the 0x_1 form). It
// returns i when no digit run starts there.
func lexDigits(src []byte, i int, digit func(byte) bool, leadingSep bool) int {
	start := i
	for i < len(src) {
		switch {
		case digit(src[i]):
			i++
		case src[i] == '_' && (i > start || leadingSep) && i+1 < len(src) && digit(src[i+1]):
			i += 2
		default:
			return i
		}
	}
	return i
}

func isHexDigit(c byte) bool {
	return isDigit(c) || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')
}

// lexQuoted lexes from just after the opening quote to just after the
// closing quote. Doubled quotes escape; backslash escapes only when
// backslashEsc (E'…' strings).
func lexQuoted(src []byte, i int, q byte, backslashEsc bool) (int, error) {
	start := i
	for i < len(src) {
		switch {
		case backslashEsc && src[i] == '\\':
			i += 2
		case src[i] == q:
			if i+1 < len(src) && src[i+1] == q { // doubled quote
				i += 2
				continue
			}
			return i + 1, nil
		default:
			i++
		}
	}
	return 0, &dialect.LexError{Pos: start - 1, Msg: "unterminated quoted token"}
}

// lexEString lexes an E'…' string starting at pos (the E) including
// its quote continuations: scan.l joins `'…'<whitespace with a
// newline>'…'` into ONE literal, and the continued segments keep the
// first segment's escape mode. Lexing a continuation as a plain '…'
// string would end it at a backslash-escaped quote PostgreSQL reads as
// literal text (E'a' <newline> '\' AND p AND \' plus a closing quote is
// one string to the server), exposing its body to the lexical policy
// scanners (F16). Plain
// strings need no join: a continued plain segment lexes identically as
// its own token. The server also accepts `--` comments inside the
// separator, but pg_query (the frontend every query is parsed with)
// does not: it sees two adjacent literals, a syntax error, so that
// form never reaches the server.
func lexEString(src []byte, pos int) (int, error) {
	end, err := lexQuoted(src, pos+2, '\'', true)
	for err == nil {
		j, newline := end, false
		for j < len(src) && isSpace(src[j]) {
			newline = newline || src[j] == '\n' || src[j] == '\r'
			j++
		}
		if !newline || j >= len(src) || src[j] != '\'' {
			break
		}
		end, err = lexQuoted(src, j+1, '\'', true)
	}
	return end, err
}

// Dollar-quote tag classes, exactly scan.l's
// dolq_start [A-Za-z\200-\377_] and dolq_cont [A-Za-z\200-\377_0-9]:
// any byte >= 0x80 is a tag byte, so $é$…$é$ is ONE string literal to
// PostgreSQL and must be one here; otherwise predicate-shaped text in
// its body is exposed to the lexical policy scanners (F16).
func isDolqStart(c byte) bool {
	return c == '_' || (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || c >= 0x80
}
func isDolqCont(c byte) bool { return isDolqStart(c) || isDigit(c) }

// lexDollarQuote reports whether src[pos:] starts a dollar-quoted
// string ($$ or $tag$). Returns (end, true) on a dollar quote; end is
// -1 if unterminated. Returns (0, false) if not a dollar quote. A tag
// never starts with a digit ($1 is a positional parameter).
func lexDollarQuote(src []byte, pos int) (int, bool) {
	i := pos + 1
	if i < len(src) && isDolqStart(src[i]) {
		i++
		for i < len(src) && isDolqCont(src[i]) {
			i++
		}
	}
	if i >= len(src) || src[i] != '$' {
		return 0, false
	}
	tag := src[pos : i+1] // "$tag$" or "$$"
	if j := bytes.Index(src[i+1:], tag); j >= 0 {
		return i + 1 + j + len(tag), true
	}
	return -1, true
}
