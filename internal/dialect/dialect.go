// Package dialect defines the driver interfaces separating the
// dialect-agnostic core from database specifics. v0.1 ships only the
// LexerProfile half; Frontend/Oracle land in P2/P4.
package dialect

import (
	"fmt"
)

type TokenKind int

const (
	KindEOF TokenKind = iota
	KindWhitespace
	KindLineComment
	KindBlockComment
	KindString      // includes dollar-quoted and E'' strings
	KindQuotedIdent // "ident"
	KindIdent
	KindNumber
	KindParamRef        // :name (Text includes the colon)
	KindPositionalParam // $1, $2, …
	KindCast            // ::
	KindVariable        // an engine variable: MySQL @name, @@name
	KindOperator
	KindLParen
	KindRParen
	KindComma
	KindSemicolon
	KindOther // ., [, ], and anything else structurally irrelevant
)

type Token struct {
	Kind  TokenKind
	Start int // byte offset into src, inclusive
	End   int // exclusive
	Text  string
}

// LexerProfile lets the shared template scanner walk dialect SQL
// without parsing it. Implementations only need correct token
// *boundaries* (strings, comments, params, operators), not SQL
// understanding.
type LexerProfile interface {
	// NextToken lexes the token starting at src[pos:]. pos is
	// guaranteed to be a token boundary. At end of input it returns
	// a token with Kind == KindEOF.
	NextToken(src []byte, pos int) (Token, error)
}

// PlaceholderStyle is how a dialect binds parameters in prepared SQL.
type PlaceholderStyle int

const (
	// PlaceholderDollar: $1, $2, … numbered in first-occurrence order;
	// repeated references to one bind source reuse the number
	// (PostgreSQL).
	PlaceholderDollar PlaceholderStyle = iota
	// PlaceholderQuestion: '?', one placeholder per occurrence;
	// repeated references repeat the bind (MySQL, SQLite).
	PlaceholderQuestion
)

// Placeholders is implemented by lexer profiles to declare their
// dialect's bind-placeholder style. Profiles that do not implement it
// default to PlaceholderDollar.
type Placeholders interface {
	PlaceholderStyle() PlaceholderStyle
}

// StyleOf resolves a profile's placeholder style.
func StyleOf(profile LexerProfile) PlaceholderStyle {
	if p, ok := profile.(Placeholders); ok {
		return p.PlaceholderStyle()
	}
	return PlaceholderDollar
}

// InEmpty is implemented by expanding-dialect profiles to provide the
// arity-0 @in emission: a fragment completing `expr <here>` so that an
// empty list matches nothing — FALSE even for a NULL operand,
// matching PostgreSQL's `= ANY('{}')`.
type InEmpty interface {
	InEmptySQL() string
}

// InEmptyOf resolves a profile's arity-0 @in emission.
func InEmptyOf(profile LexerProfile) string {
	if p, ok := profile.(InEmpty); ok {
		return p.InEmptySQL()
	}
	// The MySQL form, kept as the default for compatibility.
	return "IN (SELECT NULL FROM DUAL WHERE FALSE)"
}

// CaseInsensitiveIdents is implemented by lexer profiles whose dialect
// resolves identifier references case-insensitively: an alias written
// `A` is matched by a reference `a`, and a column `Kind` by `kind`
// (MySQL, SQLite). PostgreSQL case-folds unquoted identifiers at parse
// time, so its facade already yields folded names — it leaves this
// unimplemented and folding is then the identity.
type CaseInsensitiveIdents interface {
	CaseInsensitiveIdents() bool
}

// IdentFolds is implemented by case-insensitive profiles to state how
// their ENGINE compares identifiers. Each method maps a name to a
// comparison key; two names compare equal exactly when their keys do.
// Relation names (tables, aliases) get two keys because their case
// sensitivity can depend on server configuration that sqletch cannot see
// offline (MySQL's lower_case_table_names): a "may" key under which two
// names are equal whenever ANY configuration could treat them as the
// same relation, and a "must" key under which they are equal only when
// EVERY configuration does. Guard checks resolve through "may" (a
// reference is checked against every relation it could mean — fail
// closed); decisions that SKIP a check (subquery shadowing, parameter
// nullability) use "must".
type IdentFolds interface {
	FoldColumn(name string) string
	FoldRelationMay(name string) string
	FoldRelationMust(name string) string
}

func identity(s string) string { return s }

// ColumnFold returns the profile's column-name comparison key (column
// names, output aliases). Identity where the profile does not implement
// IdentFolds: PostgreSQL's facade already yields folded names.
func ColumnFold(profile LexerProfile) func(string) string {
	if f, ok := profile.(IdentFolds); ok {
		return f.FoldColumn
	}
	return identity
}

// RelationFolds returns the profile's "may" and "must" relation-name
// comparison keys (see IdentFolds). Identity where the profile does not
// implement IdentFolds.
func RelationFolds(profile LexerProfile) (may, must func(string) string) {
	if f, ok := profile.(IdentFolds); ok {
		return f.FoldRelationMay, f.FoldRelationMust
	}
	return identity, identity
}

// ASCIIUpper upper-cases ASCII letters and leaves every other byte
// untouched. It is the ONLY spelling for keyword recognition: every
// engine matches keywords ASCII-only (MySQL and SQLite accept `lımıt`
// and `offſet` as ordinary identifiers), while strings.ToUpper maps
// `ı`→`I` and `ſ`→`S` and would read them as LIMIT and OFFSET.
func ASCIIUpper(s string) string {
	for i := 0; i < len(s); i++ {
		if c := s[i]; c >= 'a' && c <= 'z' {
			b := []byte(s)
			for j := i; j < len(b); j++ {
				if b[j] >= 'a' && b[j] <= 'z' {
					b[j] -= 'a' - 'A'
				}
			}
			return string(b)
		}
	}
	return s
}

// ASCIILower lower-cases ASCII letters and leaves every other byte —
// non-ASCII runes and invalid UTF-8 alike — untouched (SQLite's
// sqlite3StrICmp, and MySQL's handling of the ASCII plane).
func ASCIILower(s string) string {
	for i := 0; i < len(s); i++ {
		if c := s[i]; c >= 'A' && c <= 'Z' {
			b := []byte(s)
			for j := i; j < len(b); j++ {
				if b[j] >= 'A' && b[j] <= 'Z' {
					b[j] += 'a' - 'A'
				}
			}
			return string(b)
		}
	}
	return s
}

// LiteralPrefixes is implemented by lexer profiles whose engine reads
// letters and the quote directly behind them as the start of one literal
// (`x'41'`) where NextToken returns the letters and the quoted part as
// tokens of their own. The prefixes are in ASCII lower case, quote
// included. White space in between is no prefix to the engine: `x '41'`
// is the name x and a string.
type LiteralPrefixes interface {
	LiteralPrefixes() []string
}

// LiteralPrefixesOf returns profile's literal prefixes, if any.
func LiteralPrefixesOf(profile LexerProfile) []string {
	if p, ok := profile.(LiteralPrefixes); ok {
		return p.LiteralPrefixes()
	}
	return nil
}

// TokenTail is implemented by lexer profiles whose engine refuses, or
// reads otherwise, some tokens when a certain byte follows directly
// although NextToken ends the token before that byte (PostgreSQL's
// trailing junk, MySQL's `?` in front of a letter).
type TokenTail interface {
	// BreaksToken reports whether next, the text directly behind tok,
	// does that. before is the token that touches tok in front, if any.
	BreaksToken(before, tok string, kind TokenKind, next string) bool
}

// TokenBrokenBy asks profile; without the interface nothing breaks a
// token.
func TokenBrokenBy(profile LexerProfile, before, tok string, kind TokenKind, next string) bool {
	p, ok := profile.(TokenTail)
	return ok && next != "" && p.BreaksToken(before, tok, kind, next)
}

// TableFunctions is implemented by lexer profiles whose dialect writes a
// read of a table and a call of a table-valued function alike
// (dialect.TableRef.Call). TableFunction reports whether name, as written,
// is one of the engine's own functions that return rows made from their
// arguments alone. A relation of the schema can still carry the name, and
// the engine then reads the relation.
type TableFunctions interface {
	TableFunction(name string) bool
}

// IsTableFunction reports whether name is such a function of profile's
// dialect; false for a dialect that implements no TableFunctions.
func IsTableFunction(profile LexerProfile, name string) bool {
	p, ok := profile.(TableFunctions)
	return ok && p.TableFunction(name)
}

// PipesOr is implemented by lexer profiles whose dialect parses the `||`
// operator as logical OR — binding LOOSER than AND — under its default
// configuration (MySQL: unless sql_mode has PIPES_AS_CONCAT). Clause
// scanners that decide whether an appended conjunct needs parentheses
// treat such an operator exactly like OR. On PostgreSQL and SQLite `||`
// is string concatenation (tighter than AND), so they leave it
// unimplemented. Over-reporting is safe (an extra wrap); under-reporting
// is a tenant leak in policy weaving.
type PipesOr interface {
	PipesOr() bool
}

// PipesAreOr reports whether profile's dialect parses `||` as logical OR.
func PipesAreOr(profile LexerProfile) bool {
	p, ok := profile.(PipesOr)
	return ok && p.PipesOr()
}

// IntervalQuantity is implemented by lexer profiles whose dialect takes a
// whole expression, AND and OR included, between INTERVAL and a unit
// keyword (MySQL: `INTERVAL a AND b DAY`). A clause reader must not take
// such an AND for one between two conjuncts. PostgreSQL accepts only a
// string constant there and SQLite has no intervals, so they leave it
// unimplemented.
type IntervalQuantity interface {
	// IntervalUnit reports whether up (ASCII upper case) is a unit.
	IntervalUnit(up string) bool
}

// AtVariables is implemented by lexer profiles whose engine reads @name as
// one variable token (MySQL, SQLite). AtVariableByte reports whether c can
// go on such a name. The template scanner asks it where more text follows a
// construct's word directly: `@end_date` is a variable on both, `@end.x`
// on MySQL only, and `@default.5` elsewhere is the construct with the body
// `.5`. PostgreSQL has no such variables and leaves it unimplemented.
type AtVariables interface {
	AtVariableByte(c byte) bool
}

// ContinuesAtVariable reports whether c can go on an @name variable of
// profile's dialect.
func ContinuesAtVariable(profile LexerProfile, c byte) bool {
	p, ok := profile.(AtVariables)
	return ok && p.AtVariableByte(c)
}

// TableInheritance is implemented by lexer profiles whose engine lets a
// table return the rows of other tables (PostgreSQL: inheritance
// children and partitions). A catalog of such a dialect says which
// relations inherit from which (cache.Catalog.Inherits) and that it was asked
// (cache.Catalog.Inheritance); without that mark, nothing rules out that
// two of its tables share rows. The nullability analyzer asks it. MySQL
// leaves it unimplemented although its MERGE tables return the rows of
// their members, which Inherits lists too: a MERGE table drops no NOT NULL.
type TableInheritance interface {
	TableInheritance() bool
}

// TablesInherit reports whether profile's engine has table inheritance.
func TablesInherit(profile LexerProfile) bool {
	p, ok := profile.(TableInheritance)
	return ok && p.TableInheritance()
}

// SystemRelations is implemented by lexer profiles whose engine has
// relations of its own (pg_catalog.pg_class, information_schema.tables,
// sqlite_master), which the catalog snapshot leaves out.
type SystemRelations interface {
	// SystemRelation reports whether the name, as a query writes it
	// (schema "" when unqualified), certainly is a relation of the engine
	// whenever the snapshot holds no relation it can stand for. It must
	// under-report: a user's view mistaken for a system relation is read
	// outside every policy (design 14 §20).
	SystemRelation(schema, name string) bool
}

// RelationsRecord is implemented by lexer profiles whose snapshot states
// the version of the rules under which it lists the relations of a schema
// and which of them return rows of another (cache.Catalog.Inheritance).
// RelationsVersion is the version of the current rules; raise it with every
// change that lets the snapshot list a relation or an edge it left out
// before. The policy check does not trust a catalog of a lower version, and
// generate takes the snapshot again when policies are declared (design 14
// §17.3).
type RelationsRecord interface {
	RelationsVersion() int
}

// RelationsVersion returns the version of the relations record a catalog
// of profile's dialect must state to be trusted by the policy check; 0 for
// a dialect without the record.
func RelationsVersion(profile LexerProfile) int {
	if p, ok := profile.(RelationsRecord); ok {
		return p.RelationsVersion()
	}
	return 0
}

// MergeTables is implemented by lexer profiles whose engine has MERGE
// tables (MySQL): the snapshot records a member as inheriting from the
// MERGE table (cache.Catalog.Inherits), whose columns the engine maps to
// the member's by position, not by name.
type MergeTables interface {
	MergeTables() bool
}

// HasMergeTables reports whether profile's engine has MERGE tables.
func HasMergeTables(profile LexerProfile) bool {
	p, ok := profile.(MergeTables)
	return ok && p.MergeTables()
}

// NullabilityRecord is implemented by lexer profiles whose catalog
// snapshot states under which rules it read the facts the nullability
// analyzer narrows from (cache.Catalog.Nullability, PostgreSQL). A
// committed catalog of such a dialect with a version below
// cache.NullabilityVersion was taken under older rules; generate takes
// the snapshot again. MySQL and SQLite catalogs carry no such record
// and leave it unimplemented.
type NullabilityRecord interface {
	NullabilityRecord() bool
}

// RecordsNullability reports whether profile's catalog snapshot carries
// the nullability record.
func RecordsNullability(profile LexerProfile) bool {
	p, ok := profile.(NullabilityRecord)
	return ok && p.NullabilityRecord()
}

// ViewReadsRecord is implemented by lexer profiles whose snapshot changed
// how it determines what a view reads (cache.Table.Reads) after catalogs
// with that record were released. ViewReadsVersion is the version of the
// current rules, 2 or higher; raise it with every change that lets the
// record name a relation it left out before, or call a view unknown it
// did not. A catalog of a lower version is not trusted by the policy
// check, and generate takes the snapshot again (design 14 §17.3). A
// dialect with its first rules leaves it unimplemented.
type ViewReadsRecord interface {
	ViewReadsVersion() int
}

// ViewReadsVersion returns the version of the rules under which profile's
// snapshot records what a view reads.
func ViewReadsVersion(profile LexerProfile) int {
	if p, ok := profile.(ViewReadsRecord); ok {
		return p.ViewReadsVersion()
	}
	return 1
}

// TrailingJoinQual is implemented by lexer profiles whose dialect allows
// a join qualification (ON/USING) only directly after the join's right
// operand, and allows EVERY join to have none — an outer join included
// (SQLite). A join there is complete at the next join keyword, so an ON
// that follows belongs to the later join. On PostgreSQL and MySQL an
// outer join without a qualification so far is still open and takes a
// later one (`a LEFT JOIN b JOIN c ON p ON q`), so they leave it
// unimplemented.
type TrailingJoinQual interface {
	TrailingJoinQual() bool
}

// JoinQualIsTrailing reports whether profile's dialect has the
// TrailingJoinQual property.
func JoinQualIsTrailing(profile LexerProfile) bool {
	p, ok := profile.(TrailingJoinQual)
	return ok && p.TrailingJoinQual()
}

// FirstColumnMerges is implemented by lexer profiles whose engine takes
// the left column of a USING or NATURAL join from the first relation that
// has the name (SQLite). PostgreSQL and MySQL refuse the statement when
// two relations have it that no earlier join merged, so they leave it
// unimplemented.
type FirstColumnMerges interface {
	FirstColumnMerges() bool
}

// MergesFirstColumn reports whether profile's engine has the
// FirstColumnMerges property.
func MergesFirstColumn(profile LexerProfile) bool {
	p, ok := profile.(FirstColumnMerges)
	return ok && p.FirstColumnMerges()
}

// ReservedClauseKeywords is implemented by lexer profiles to say which
// words that can follow a WHERE or ON expression (GROUP, ORDER, LIMIT,
// SET, …) are reserved, i.e. never an unquoted column. Such a word ends
// the expression whatever stands before it. up is ASCII upper case.
type ReservedClauseKeywords interface {
	ReservedClauseKeyword(up string) bool
}

// ClauseKeywordIsReserved asks profile whether up is reserved; without
// the interface nothing is.
func ClauseKeywordIsReserved(profile LexerProfile, up string) bool {
	p, ok := profile.(ReservedClauseKeywords)
	return ok && p.ReservedClauseKeyword(up)
}

// CTEReferenceScope is implemented by lexer profiles whose engine resolves
// the names in a CTE's body again at each reference, in the scope of the
// reference: a WITH nested there can redefine a table or CTE the body
// reads. MySQL does; PostgreSQL and SQLite bind the body where it is
// defined, so they leave it unimplemented.
type CTEReferenceScope interface {
	CTEReferenceScope() bool
}

// CTEBodiesUseReferenceScope reports whether profile's engine resolves CTE
// bodies in the scope of each reference.
func CTEBodiesUseReferenceScope(profile LexerProfile) bool {
	p, ok := profile.(CTEReferenceScope)
	return ok && p.CTEReferenceScope()
}

// NamedProvenance is implemented by lexer profiles whose engine reports the
// source of a column read through a derived table or CTE by names the query
// chose, not by the column that supplies the value. MySQL does: the column
// is the subquery's output name, and the table can be the name of a CTE or
// an alias inside the subquery. PostgreSQL and SQLite report the column
// itself, so they leave it unimplemented.
type NamedProvenance interface {
	NamedProvenance() bool
}

// ProvenanceIsNamed reports whether profile's engine reports such sources
// by names the query chose.
func ProvenanceIsNamed(profile LexerProfile) bool {
	p, ok := profile.(NamedProvenance)
	return ok && p.NamedProvenance()
}

// PartialColumnLists is implemented by lexer profiles whose engine lets
// the column list of a CTE name only its first columns; the others keep
// their names (PostgreSQL). MySQL and SQLite require a name for each.
type PartialColumnLists interface {
	PartialColumnLists() bool
}

// ColumnListIsPartial reports whether profile's engine has the
// PartialColumnLists property.
func ColumnListIsPartial(profile LexerProfile) bool {
	p, ok := profile.(PartialColumnLists)
	return ok && p.PartialColumnLists()
}

// NullSums is implemented by lexer profiles whose engine can return NULL for
// sum and avg over values that are all non-NULL. SQLite does: the sum of +Inf
// and -Inf is NaN, which it returns as NULL. PostgreSQL returns NaN and MySQL
// stores no infinity, so they leave it unimplemented.
type NullSums interface {
	NullSums() bool
}

// SumsCanBeNull reports whether profile's engine has such sums.
func SumsCanBeNull(profile LexerProfile) bool {
	p, ok := profile.(NullSums)
	return ok && p.NullSums()
}

// RowReferences is implemented by lexer profiles whose engine reads an
// unqualified name that is no column as the row of the FROM item of that
// name (PostgreSQL: `WHERE o IS NOT NULL`, `count(o)`, `to_jsonb(o)`,
// `(o).name`, `name(o)`). A column of that name always wins. MySQL and
// SQLite read such a name only as a column (SQLite also reads a
// double-quoted one as a string), so they leave it unimplemented.
type RowReferences interface {
	// RowReference reports whether name, as the parser returns it, can be
	// read as a row. It cannot when the engine gives every table a column
	// of that name (a system column).
	RowReference(name string) bool
}

// NameReadsRow reports whether profile's engine can read the unqualified
// name, when it is no column, as the row of a relation.
func NameReadsRow(profile LexerProfile, name string) bool {
	p, ok := profile.(RowReferences)
	return ok && p.RowReference(name)
}

// NameResolution is implemented by lexer profiles to say how the engine
// finds what a column reference reads.
type NameResolution interface {
	NameResolution() Resolution
}

// Resolution is what NameResolution reports.
type Resolution struct {
	// QualifierFallsThrough: when the relation that a qualifier names in a
	// subquery has no such column, the engine looks for a relation of that
	// name in the enclosing query (MySQL, SQLite). PostgreSQL stops at the
	// nearest relation of the name.
	QualifierFallsThrough bool
	// ImplicitColumns are the columns that a table has without declaring
	// them, in folded form.
	ImplicitColumns []string
	// RowKey are those of them that are a second name of an integer NOT NULL
	// key column and can be written: a write to one changes that column. A
	// declared column of the name hides it.
	RowKey []string
	// RowKeyDefaulted: the catalog gives that key column a default.
	RowKeyDefaulted bool
}

// ResolutionOf returns the Resolution of profile's engine.
func ResolutionOf(profile LexerProfile) Resolution {
	if p, ok := profile.(NameResolution); ok {
		return p.NameResolution()
	}
	return Resolution{}
}

// LexError is returned for unterminated strings/comments; the scanner
// converts it into a diagnostic at Pos.
type LexError struct {
	Pos int
	Msg string
}

func (e *LexError) Error() string { return fmt.Sprintf("lex error at %d: %s", e.Pos, e.Msg) }

// GeneratedZeros is implemented by lexer profiles whose engine stores the
// next generated value when a statement inserts 0 into a generated column
// (MySQL AUTO_INCREMENT without NO_AUTO_VALUE_ON_ZERO).
type GeneratedZeros interface {
	ZeroTakesNextValue() bool
}

// ZeroTakesNextValue reports GeneratedZeros of profile.
func ZeroTakesNextValue(profile LexerProfile) bool {
	p, ok := profile.(GeneratedZeros)
	return ok && p.ZeroTakesNextValue()
}
