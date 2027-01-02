// Package mysql implements the MySQL dialect driver (Tier 2). This
// file is the lexer profile: token boundaries only, no SQL
// understanding. Lexing assumes the default sql_mode — double quotes
// delimit strings (not ANSI_QUOTES) and backslash escapes are active
// (not NO_BACKSLASH_ESCAPES).
package mysql

import (
	"bytes"
	"fmt"
	"strings"

	"github.com/moznion/go-sqletch/internal/dialect"
)

type Profile struct{}

var (
	_ dialect.LexerProfile           = Profile{}
	_ dialect.Placeholders           = Profile{}
	_ dialect.InEmpty                = Profile{}
	_ dialect.CaseInsensitiveIdents  = Profile{}
	_ dialect.PipesOr                = Profile{}
	_ dialect.IntervalQuantity       = Profile{}
	_ dialect.AtVariables            = Profile{}
	_ dialect.ReservedClauseKeywords = Profile{}
	_ dialect.CTEReferenceScope      = Profile{}
	_ dialect.NamedProvenance        = Profile{}
)

// MergeTables implements dialect.MergeTables (ENGINE=MERGE).
func (Profile) MergeTables() bool { return true }

// ZeroTakesNextValue implements dialect.GeneratedZeros.
func (Profile) ZeroTakesNextValue() bool { return true }

// ReservedClauseKeyword leaves out OFFSET and RETURNING, which are
// unreserved, and INTERSECT, which is so before 8.0.31.
func (Profile) ReservedClauseKeyword(up string) bool {
	switch up {
	case "GROUP", "HAVING", "ORDER", "LIMIT", "FETCH", "FOR", "WINDOW", "UNION",
		"EXCEPT", "SET":
		return true
	}
	return false
}

// PlaceholderStyle declares MySQL's '?' per-occurrence binding.
func (Profile) PlaceholderStyle() dialect.PlaceholderStyle { return dialect.PlaceholderQuestion }

// CaseInsensitiveIdents reports that MySQL resolves aliases and column
// references case-insensitively, so R3/R2 name matching must fold.
func (Profile) CaseInsensitiveIdents() bool { return true }

// LiteralPrefixes are the hex, bit and national string prefixes. A
// character set introducer (`_utf8mb4'…'`) is none: the server reads it
// as one token with and without white space before the quote. Behind a
// dot (`t.x'…'`) the server reads a name, but the TiDB parser a literal.
func (Profile) LiteralPrefixes() []string { return []string{"x'", "b'", "n'"} }

// BreaksToken follows the server's lexer:
//
//   - `?` is a parameter only where no identifier character follows;
//   - a number ends before a letter (`1.5AND`, `1e5AND`; NextToken
//     already reads `1AND` as the name it is), but an `e` behind a decimal
//     (`1.5END`) opens an exponent, and without digits that is an error;
//   - behind a name and its dot, digits are a name too, so `d.1AND` is the
//     column 1AND, and a name in front of `.5` is followed by the name 5;
//   - a `.` continues the name of a user variable (`@v.x`).
func (Profile) BreaksToken(before, tok string, kind dialect.TokenKind, next string) bool {
	dotDigit := next[0] == '.' && len(next) > 1 && isDigit(next[1])
	switch kind {
	case dialect.KindPositionalParam:
		return isIdentCont(next[0])
	case dialect.KindNumber:
		if tok[0] == '.' && before != "" && (isIdentCont(before[len(before)-1]) || before[0] == '`') {
			return isIdentCont(next[0]) || dotDigit
		}
		return (next[0] == 'e' || next[0] == 'E') && !strings.ContainsAny(tok, "eE")
	case dialect.KindIdent, dialect.KindQuotedIdent:
		return dotDigit || next[0] == '.' && strings.HasSuffix(before, "@")
	}
	return false
}

// PipesOr reports that MySQL parses `||` as logical OR under the default
// sql_mode (TiDB grammar: `pipes`/`or` < `xor` < `and`), so it binds
// looser than AND. With PIPES_AS_CONCAT it is concatenation instead;
// treating it as OR-class then costs only a redundant wrap.
func (Profile) PipesOr() bool { return true }

// IntervalUnit reports the keywords that end the quantity of an INTERVAL
// (TiDB grammar: `INTERVAL Expression TimeUnit`).
func (Profile) IntervalUnit(up string) bool {
	switch strings.TrimPrefix(up, "SQL_TSI_") {
	case "MICROSECOND", "SECOND", "MINUTE", "HOUR", "DAY", "WEEK", "MONTH", "QUARTER", "YEAR",
		"SECOND_MICROSECOND", "MINUTE_MICROSECOND", "MINUTE_SECOND",
		"HOUR_MICROSECOND", "HOUR_SECOND", "HOUR_MINUTE",
		"DAY_MICROSECOND", "DAY_SECOND", "DAY_MINUTE", "DAY_HOUR", "YEAR_MONTH":
		return true
	}
	return false
}

// AtVariableByte reports the characters of an unquoted variable name.
func (Profile) AtVariableByte(c byte) bool { return isVarChar(c) }

// CTEReferenceScope reports that MySQL resolves a CTE's body in the scope
// of each reference (TestNullabilityNameFold_MySQL*).
func (Profile) CTEReferenceScope() bool { return true }

// NamedProvenance reports that MySQL's result metadata names the source of
// a column read through a derived table or CTE (design 05 §2a):
// org_name is the subquery's output name, and org_table the table's name, a
// CTE's name or an alias inside the subquery
// (TestMySQLNullabilitySoundnessAdversarial).
func (Profile) NamedProvenance() bool { return true }

// RelationsVersion is the version of the relations record
// (dialect.RelationsRecord). A catalog without it can hold a MERGE table
// whose members it does not name.
func (Profile) RelationsVersion() int { return 1 }

// ViewReadsVersion is the version of the rules of Oracle.viewReads
// (dialect.ViewReadsRecord). 1 took a usage row hidden from the account
// for a relation the view does not read; 2 reads the view's body too.
func (Profile) ViewReadsVersion() int { return 2 }

// InEmptySQL is the arity-0 @in emission (FALSE even for NULL
// operands; MySQL needs FROM DUAL to attach a WHERE).
func (Profile) InEmptySQL() string { return "IN (SELECT NULL FROM DUAL WHERE FALSE)" }

// isSpace reports the bytes that the server and TiDB skip between tokens:
// space, \t, \n, \v, \f, \r.
func isSpace(c byte) bool { return c == ' ' || (c >= '\t' && c <= '\r') }
func isDigit(c byte) bool { return c >= '0' && c <= '9' }

// dashDashOpens reports the bytes after `--` on which the server
// (my_isspace || my_iscntrl) and TiDB (unicode.IsSpace) both open a
// comment.
func dashDashOpens(c byte) bool { return c == ' ' || (c >= '\t' && c <= '\r') }

// dashDashDisputed reports the bytes after `--` on which they disagree:
// other control bytes open a comment only on the server, 0x85/0xA0 only
// in TiDB.
func dashDashDisputed(c byte) bool {
	return (c < 0x20 && !dashDashOpens(c)) || c == 0x7F || c == 0x85 || c == 0xA0
}

// dashDashAt reports whether the two dashes at src[i] are read as a
// comment opener by the server or by TiDB: followed by end of input, an
// agreed byte (a comment) or a disputed one (refused). It is the one
// test of that, at a token's start and inside an operator run alike.
func dashDashAt(src []byte, i int) bool {
	return i+1 < len(src) && src[i] == '-' && src[i+1] == '-' &&
		(i+2 >= len(src) || dashDashOpens(src[i+2]) || dashDashDisputed(src[i+2]))
}

// TiDBCommentAt reports whether a TiDB feature comment `/*T! … */` starts
// at src[i].
func TiDBCommentAt(src []byte, i int) bool {
	return bytes.HasPrefix(src[i:], []byte("/*T!"))
}

// lineCommentEnd returns the end of a line comment whose body starts at
// i: the next '\n' (excluded) or end of input.
func lineCommentEnd(src []byte, i int) int {
	for i < len(src) && src[i] != '\n' {
		i++
	}
	return i
}

// MySQL unquoted identifiers allow '$' anywhere, and may start with a
// digit (lexNumberOrIdent decides between number and identifier).
func isIdentStart(c byte) bool {
	return c == '_' || c == '$' || (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || c >= 0x80
}
func isIdentCont(c byte) bool { return isIdentStart(c) || isDigit(c) }

// MySQL operator characters, minus paren/comma handled separately.
// '@' is not among them: it starts a variable (variableEnd) and ends
// an operator run. Template constructs are matched by the scanner
// *before* this profile ever sees their '@'.
func isOpChar(c byte) bool {
	switch c {
	case '+', '-', '*', '/', '<', '>', '=', '~', '!', '%', '^', '&', '|':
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

	// Line comments end ONLY at '\n', as on the server and in TiDB
	// (startWithSharp/startWithDash: incAsLongAs(ch != '\n')). A lone
	// '\r' does NOT end one (security audit F11): ending it there made a
	// policy conjunct after `-- note<CR>` live SQL to sqletch but comment
	// text to the engine. The scanner rejects lone CRs anyway
	// (SQLETCH024); the profile still has to agree with the engine.
	case c == '#':
		return mk(dialect.KindLineComment, lineCommentEnd(src, pos+1))

	// `--` opens a comment only before a whitespace/control byte or at
	// end of input; `1--2` is double negation. The server's test is
	// my_isspace || my_iscntrl (0x00–0x20, 0x7F); TiDB's is
	// unicode.IsSpace on the byte ('\t' '\n' '\v' '\f' '\r' ' ' 0x85
	// 0xA0). Where they agree the profile follows them; where they
	// disagree no reading can match both, so it refuses (fail closed).
	case dashDashAt(src, pos):
		if pos+2 < len(src) && dashDashDisputed(src[pos+2]) {
			return dialect.Token{}, &dialect.LexError{Pos: pos,
				Msg: fmt.Sprintf("`--` followed by byte 0x%02X: the MySQL server and the TiDB frontend disagree on whether this starts a comment, so sqletch cannot read the query the way the engine will; put a space after `--` for a comment, or a space between the two `-` for double negation", src[pos+2])}
		}
		return mk(dialect.KindLineComment, lineCommentEnd(src, pos+2))

	case c == '/' && pos+1 < len(src) && src[pos+1] == '*':
		// MySQL executable comments `/*! ... */` (and version-gated
		// `/*!NNNNN ... */`) are OUTSIDE sqletch's supported surface: the
		// server STRIPS the `/*!`/`*/` markers and executes the content as
		// live SQL, so a `?`/`:param` inside one is counted by the server
		// but invisible to a lexer that treats it as an inert comment (0
		// vs 1 placeholders → a bind-slot mismatch and native-oracle
		// byte-identity divergence). Fail closed: refuse it with a clear
		// diagnostic rather than silently miscount.
		if pos+2 < len(src) && src[pos+2] == '!' {
			return dialect.Token{}, &dialect.LexError{Pos: pos,
				Msg: "MySQL executable comment /*! ... */ is not supported: the server strips the markers and executes the content, so placeholders inside it are invisible to sqletch; move the SQL out of the comment (drop the /*! and */), or gate the version outside the template"}
		}
		// `/*T! ... */`, with or without a feature list, is the opposite: a
		// comment to the server and live SQL to the TiDB parser, whose tree
		// would then describe another statement than the one that runs.
		if TiDBCommentAt(src, pos) {
			return dialect.Token{}, &dialect.LexError{Pos: pos,
				Msg: "TiDB comment /*T! ... */ is not supported: the MySQL server skips its content, but the parser that sqletch checks the query with reads it as SQL; remove the T! or the whole comment"}
		}
		// MySQL block comments do NOT nest: the first */ closes.
		i := pos + 2
		for i+1 < len(src) {
			if src[i] == '*' && src[i+1] == '/' {
				return mk(dialect.KindBlockComment, i+2)
			}
			i++
		}
		return dialect.Token{}, &dialect.LexError{Pos: pos, Msg: "unterminated block comment"}

	case c == '\'' || c == '"':
		end, err := lexQuoted(src, pos+1, c)
		if err != nil {
			return dialect.Token{}, err
		}
		return mk(dialect.KindString, end)

	case c == '`':
		end, err := lexBacktick(src, pos)
		if err != nil {
			return dialect.Token{}, err
		}
		return mk(dialect.KindQuotedIdent, end)

	case c == '@':
		end, err := variableEnd(src, pos)
		if err != nil {
			return dialect.Token{}, err
		}
		if end == pos+1 {
			return mk(dialect.KindOperator, end) // no name follows
		}
		return mk(dialect.KindVariable, end)

	case c == '?':
		return mk(dialect.KindPositionalParam, pos+1)

	case c == ':':
		if pos+1 < len(src) && src[pos+1] == '=' {
			return mk(dialect.KindOperator, pos+2)
		}
		if pos+1 < len(src) && isIdentStart(src[pos+1]) && src[pos+1] != '$' {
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

	case c == '.' && identEndsAt(src, pos, 1):
		return mk(dialect.KindOther, pos+1)
	case isDigit(c) && pos > 0 && src[pos-1] == '.' && identEndsAt(src, pos-1, 1):
		return mk(dialect.KindIdent, identRunEnd(src, pos))

	case isDigit(c) || (c == '.' && pos+1 < len(src) && isDigit(src[pos+1])):
		kind, end := lexNumberOrIdent(src, pos)
		return mk(kind, end)

	case isIdentStart(c):
		return mk(dialect.KindIdent, identRunEnd(src, pos))

	case isOpChar(c):
		i := pos
		for i < len(src) && isOpChar(src[i]) {
			// operators never absorb a comment start
			if i+1 < len(src) && src[i] == '/' && src[i+1] == '*' {
				break
			}
			// The server lexes each '-' on its own, so the dashes open a
			// comment after any operator. Stopping here hands them to the
			// case above, which also refuses the disputed bytes.
			if dashDashAt(src, i) {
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

// isVarChar reports the characters of an unquoted variable name: those of
// an identifier and the dot (`@a.b` is one user variable).
func isVarChar(c byte) bool { return isIdentCont(c) || c == '.' }

// variableEnd returns the end of the user or system variable that starts
// at the '@' at pos, or pos+1 when no name follows it. The name belongs
// to the variable's token on the server and in TiDB, so a clause keyword
// (`@limit`, `@@session.group`) is no keyword there. Forms: `@name`,
// `@'name'`, `@"name"`, @ and a backtick-quoted name, and the same after
// `@@`, whose optional scope (`@@session.`) can stand before a quoted name.
func variableEnd(src []byte, pos int) (int, error) {
	i := pos + 1
	system := i < len(src) && src[i] == '@'
	if system {
		i++
	}
	start := i
	for i < len(src) && isVarChar(src[i]) {
		i++
	}
	if i < len(src) && (i == start || system && src[i-1] == '.') {
		switch src[i] {
		case '\'', '"':
			return lexQuoted(src, i+1, src[i])
		case '`':
			return lexBacktick(src, i)
		}
	}
	if i == start {
		return pos + 1, nil
	}
	return i, nil
}

// lexBacktick returns the end of the backtick identifier that opens at
// pos. Doubled backticks escape; a backslash is literal.
func lexBacktick(src []byte, pos int) (int, error) {
	for i := pos + 1; i < len(src); i++ {
		if src[i] != '`' {
			continue
		}
		if i+1 < len(src) && src[i+1] == '`' {
			i++
			continue
		}
		return i + 1, nil
	}
	return 0, &dialect.LexError{Pos: pos, Msg: "unterminated quoted identifier"}
}

// identRunEnd returns the end of the identifier characters at i.
func identRunEnd(src []byte, i int) int {
	for i < len(src) && isIdentCont(src[i]) {
		i++
	}
	return i
}

// identEndsAt reports whether an identifier ends at pos, the offset of a
// dot. The dot then separates a qualified name, and the characters after
// it are a name even if they start with a digit or look like a number:
// `o.1limit` and `o.1e5` are columns, for the server and for TiDB. With
// white space before the dot, and after a number, `.1` is a number.
//
// dots is how many further dots the name may hold: one, because a name
// has at most three parts (`db.table.column`).
func identEndsAt(src []byte, pos, dots int) bool {
	start := pos
	for start > 0 && isIdentCont(src[start-1]) {
		start--
	}
	switch {
	case start == pos:
		// TiDB reads a name here; the server refuses the statement.
		return pos > 0 && src[pos-1] == '`'
	case start > 0 && src[start-1] == ':':
		return false // a parameter
	case !isDigit(src[start]):
		return true
	case dots > 0 && start > 0 && src[start-1] == '.' && identEndsAt(src, start-1, dots-1):
		return true // the middle of `a.1.b`
	}
	// A number that ends before pos leaves an identifier: `1e5abc`.
	kind, end := lexNumberOrIdent(src, start)
	return kind == dialect.KindIdent || end < pos
}

// lexNumberOrIdent lexes the token starting at a digit (or a `.`
// followed by one) the way the TiDB frontend does, mirroring the
// server's MY_LEX_NUMBER_IDENT:
//
//   - 0x/0X + hex digits and 0b/0B + binary digits are a number only
//     when no identifier character continues them (`0x1Fg`, `0b012`,
//     `0x` are identifiers);
//   - a digit run continued by an identifier character is ONE
//     identifier (`1abc`, `1_000`, `1$`), except that [Ee][+-]?digit
//     makes an exponent that ends the number (`1e5abc` is `1e5` + `abc`,
//     while `1e`/`1ex`/`1e+x`'s `1e` is an identifier);
//   - a number takes at most ONE `.` (`1.2.3` is `1.2` then `.3`).
//
// The old loop absorbed every `.` and always ended a number at the first
// non-digit, splitting identifiers like `1abc` into number + identifier.
func lexNumberOrIdent(src []byte, pos int) (dialect.TokenKind, int) {
	if src[pos] == '0' && pos+1 < len(src) {
		var digit func(byte) bool
		switch src[pos+1] {
		case 'x', 'X':
			digit = func(c byte) bool { return isDigit(c) || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F') }
		case 'b', 'B':
			digit = func(c byte) bool { return c == '0' || c == '1' }
		}
		if digit != nil {
			i := pos + 2
			for i < len(src) && digit(src[i]) {
				i++
			}
			if i > pos+2 && (i >= len(src) || !isIdentCont(src[i])) {
				return dialect.KindNumber, i
			}
			return dialect.KindIdent, identRunEnd(src, pos)
		}
	}
	digits := func(i int) int {
		for i < len(src) && isDigit(src[i]) {
			i++
		}
		return i
	}
	exponent := func(i int) (int, bool) {
		if i < len(src) && (src[i] == 'e' || src[i] == 'E') {
			j := i + 1
			if j < len(src) && (src[j] == '+' || src[j] == '-') {
				j++
			}
			if j < len(src) && isDigit(src[j]) {
				return digits(j), true
			}
		}
		return i, false
	}
	i := pos
	if src[i] != '.' {
		i = digits(i)
		if i >= len(src) || src[i] != '.' {
			if end, ok := exponent(i); ok {
				return dialect.KindNumber, end
			}
			if i < len(src) && isIdentCont(src[i]) {
				return dialect.KindIdent, identRunEnd(src, i)
			}
			return dialect.KindNumber, i
		}
	}
	i = digits(i + 1) // past the one `.`
	i, _ = exponent(i)
	return dialect.KindNumber, i
}

// lexQuoted lexes a MySQL string from just after the opening quote to
// just after the closing quote. Both doubled quotes and backslash
// escapes are active (default sql_mode).
func lexQuoted(src []byte, i int, q byte) (int, error) {
	start := i
	for i < len(src) {
		switch src[i] {
		case '\\':
			i += 2
		case q:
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

// NameResolution implements dialect.NameResolution. `_rowid` is the
// single-column integer key of a table.
func (Profile) NameResolution() dialect.Resolution {
	return dialect.Resolution{
		QualifierFallsThrough: true,
		ImplicitColumns:       []string{"_rowid"},
		RowKey:                []string{"_rowid"},
	}
}
