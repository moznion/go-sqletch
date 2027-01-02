// Package diagnostics defines the user-facing error model shared by
// every compiler phase. All user mistakes surface as Diagnostics with
// stable codes; bare Go errors are reserved for environmental failures.
package diagnostics

import (
	"fmt"
	"sort"
	"strings"
	"unicode/utf8"
)

// Span is a byte range into an original template file. It lives here
// (not in internal/template) so that every package can attach spans to
// diagnostics without import cycles.
type Span struct {
	File  string
	Start int // byte offset, inclusive
	End   int // byte offset, exclusive
}

func (s Span) IsZero() bool { return s.File == "" && s.Start == 0 && s.End == 0 }

type Severity int

const (
	Error Severity = iota
	Warning
)

func (sv Severity) String() string {
	if sv == Warning {
		return "warning"
	}
	return "error"
}

// Code is a stable diagnostic identifier (e.g. "SQLETCH001").
// Ranges: 0xx lexical/structural (scanner), 1xx rules, 2xx oracle,
// 3xx codegen/config.
type Code string

// Scanner-phase codes (see docs/design/01-template-scanner.md).
const (
	CodeConstructGrammar   Code = "SQLETCH001" // malformed/unterminated construct
	CodeBadIdentifier      Code = "SQLETCH002" // guard/case/param names must be snake_case
	CodeMissingHeader      Code = "SQLETCH003" // statement without -- name: header
	CodeDuplicateQueryName Code = "SQLETCH004"
	CodeMultipleStatements Code = "SQLETCH005"
	CodeConstructNested    Code = "SQLETCH006" // construct inside parens/subquery
	CodeConstructBadSlot   Code = "SQLETCH007" // construct at a non-slot clause
	CodeConjunctNeedsAnd   Code = "SQLETCH008"
	CodeChooseStructure    Code = "SQLETCH009"
	CodeTooManyGuards      Code = "SQLETCH010"
	CodePositionalParam    Code = "SQLETCH011"
	CodeConstructNesting   Code = "SQLETCH012" // guard inside guard (R5)
	CodeTooManyParams      Code = "SQLETCH013" // more parameters than the bind plan's int16 index holds
	CodeWhenIntLiteral     Code = "SQLETCH014" // @when integer literal is ambiguous (leading zero) or out of int64 range
	CodeWhenStringLiteral  Code = "SQLETCH015" // @when string literal is not a plain single-quoted SQL string (delimiters/escapes would survive into the generated guard)
	CodeBadNoLint          Code = "SQLETCH016" // malformed `-- @nolint`, or it names a code that is not a performance lint
	CodeBadTimeout         Code = "SQLETCH017" // `-- @timeout` malformed, non-positive, or repeated (docs/design/23-query-timeout.md)
	CodeBadNullable        Code = "SQLETCH018" // `-- @nullable` malformed, or repeated for one column (docs/design/25-nullable-directive.md)
)

// Go-source input codes: templates authored in a `//sqletch:query`
// const inside a .go file (see docs/design/13-go-source-input.md).
// They sit in the scanner band because they report on the same phase —
// getting template bytes out of a file and into the scanner.
const (
	CodeGoParse        Code = "SQLETCH020" // the .go file does not parse
	CodeGoMarkerTarget Code = "SQLETCH021" // //sqletch:query on a non-const declaration
	CodeGoNotRawString Code = "SQLETCH022" // marked const's value is not a raw string literal
	CodeGoBadConstSpec Code = "SQLETCH023" // marked const has no value, or names/values disagree
)

// CodeLoneCR reports a carriage return not followed by a line feed, outside a
// string literal or quoted identifier. Engines disagree on whether it
// ends a line comment, so sqletch's reading of the query could differ
// from the engine's (security audit F11/F12; docs/design/01 §1).
const CodeLoneCR Code = "SQLETCH024"

// CodeWhenLiteralKinds reports @when conditions that compare one parameter
// with literals of two kinds (string, integer, boolean) in one query. The
// parameter has one Go type, taken from the literal, so the generated
// comparison against the other kind would not compile.
const CodeWhenLiteralKinds Code = "SQLETCH025"

// Rules-phase codes (R1 runs in P2's pipeline position; see
// docs/design/02-rendering.md and 03-structural-rules.md).
const (
	CodeRenderingParse    Code = "SQLETCH100" // a rendering fails to parse
	CodeJoinTypeForbidden Code = "SQLETCH101" // optional join not INNER/LEFT (R2)
	CodeNodeIncomplete    Code = "SQLETCH102" // fragment is not one complete node (R1)
	CodeNotSingleDML      Code = "SQLETCH103" // not exactly one SELECT/UPDATE/INSERT/DELETE

	CodeVacuousGuard       Code = "SQLETCH110" // required param used as guard (R9)
	CodeGuardNeverBinds    Code = "SQLETCH111" // guard param binds nowhere under itself (R9)
	CodeChooseParamBinds   Code = "SQLETCH112" // @choose control param used as :name (R9)
	CodeUnanchoredClause   Code = "SQLETCH113" // all conjuncts optional, no anchor (R6)
	CodeAmbiguousRef       Code = "SQLETCH114" // unqualified ref matches several relations
	CodeScopeViolation     Code = "SQLETCH115" // reference into optional join w/o guard (R3)
	CodePlannerSensitive   Code = "SQLETCH116" // e.g. FOR UPDATE + optional LEFT JOIN
	CodeStarExpansion      Code = "SQLETCH117" // SELECT * would include optional-join columns (R2)
	CodeUnanchoredSet      Code = "SQLETCH118" // every SET/INSERT-list item optional, no anchor (R6)
	CodePairedGuards       Code = "SQLETCH119" // INSERT column/value guard pairing broken (R7)
	CodeInParamScalarMix   Code = "SQLETCH120" // an @in list param also bound as a plain scalar (R9)
	CodeOrderByDistinct    Code = "SQLETCH122" // @order-by under DISTINCT ON (prefix-sensitive)
	CodeOrderByNeedsDflt   Code = "SQLETCH123" // WITH TIES requires an @order-by @default
	CodePolicyUnscoped     Code = "SQLETCH124" // designated table without the scoping conjunct in every shape
	CodePolicyUnweavable   Code = "SQLETCH125" // a policy applies but cannot be woven into this query
	CodePolicyBadOptOut    Code = "SQLETCH126" // @policy-optout names an unknown or inapplicable policy
	CodePolicyUnannotated  Code = "SQLETCH127" // require_annotation: the query neither applies nor opts out
	CodePolicyViewRead     Code = "SQLETCH134" // a view over a designated table is read, and the policy cannot scope it (128–133 are retired lint spellings)
	CodeUntypedOutputRef   Code = "SQLETCH135" // an @order-by/@choose sort or grouping item reads a result column that is a parameter without a cast (premise P1)
	CodePolicyUnknownTable Code = "SQLETCH136" // a policy designates a table the schema does not have

	// Column encryption (docs/design/28-column-encryption.md).
	CodeEncryptedUse    Code = "SQLETCH137" // an encrypted column stands where only ciphertext would be read or plaintext stored
	CodeEncryptedRecord Code = "SQLETCH138" // the statement does not identify, or changes, the record an encrypted value is bound to
	CodeEncryptedSchema Code = "SQLETCH139" // `encryption` declares a column the schema does not have or that cannot hold a stored value
)

// Performance-lint codes (docs/design/24-performance-lints.md), in
// their own SQLETCHLnnn space: a separate, OPT-IN axis from soundness
// (`lint: true` in sqletch.yaml, or --lint). Every one is a WARNING,
// never fails a run, and is the only kind of code a `-- @nolint`
// directive may name.
const (
	CodePerfWrappedColumn Code = "SQLETCHL001" // function/cast applied to the column side of a WHERE/ON comparison
	CodePerfLeadingLike   Code = "SQLETCHL002" // LIKE/ILIKE pattern starts with a wildcard
	CodePerfManyNoLimit   Code = "SQLETCHL003" // :many query with a reachable shape that has no LIMIT
	CodePerfOffsetPaging  Code = "SQLETCHL004" // OFFSET pagination with a non-constant offset
	CodePerfTypeMismatch  Code = "SQLETCHL005" // column compared with a parameter of a type that forces a column-side conversion
	CodePerfNoLintUnused  Code = "SQLETCHL006" // `-- @nolint` names a lint that does not fire on this query
)

// PerfLintCodes are the codes a `-- @nolint` directive may suppress, in
// code order. SQLETCHL006 (an unused @nolint) is deliberately absent: it
// reports on the directive itself, so suppressing it would let a stale
// suppression silence its own staleness report.
var PerfLintCodes = []Code{
	CodePerfWrappedColumn,
	CodePerfLeadingLike,
	CodePerfManyNoLimit,
	CodePerfOffsetPaging,
	CodePerfTypeMismatch,
}

// IsPerfLint reports whether c is one of PerfLintCodes.
func IsPerfLint(c Code) bool {
	for _, p := range PerfLintCodes {
		if p == c {
			return true
		}
	}
	return false
}

// Oracle-phase codes (see docs/design/04-type-oracle.md).
const (
	CodeServerVersionMismatch Code = "SQLETCH200" // pinned version != connected server
	CodeIndeterminateParam    Code = "SQLETCH201" // undetermined parameter type (add a cast)
	CodeOracleFailure         Code = "SQLETCH202" // prepare/describe failed
	CodeCacheServerDrift      Code = "SQLETCH203" // committed cache was generated against a different server version
	CodeDestructiveReset      Code = "SQLETCH204" // refused to reset a user-supplied database's schema (pass --allow-destructive)
	CodeCacheMismatch         Code = "SQLETCH205" // check --exhaustive: the committed cache differs from what the database reports
	CodeDevSQLMode            Code = "SQLETCH206" // MySQL dev database session has a sql_mode that changes how statements are parsed
	CodeCatalogStale          Code = "SQLETCH207" // check/LSP: the committed catalog was written under older nullability rules (run generate)
	CodeDevSession            Code = "SQLETCH208" // dev database session reads statements differently, or is on another database, after the schema files
	CodeColumnAgreement       Code = "SQLETCH210" // renderings disagree on result columns
	CodeParamAgreement        Code = "SQLETCH211" // renderings disagree on a param's type, or a @when literal with it
	CodeOptionalInsertNotNull Code = "SQLETCH212" // optional NOT NULL column without default (warning)
	CodeParamHintConflict     Code = "SQLETCH213" // `-- @param` hint disagrees with the oracle (Tier 1)
	CodeNativeUnsupported     Code = "SQLETCH214" // native oracle: query construct outside the modeled subset
	CodeNativeDDL             Code = "SQLETCH215" // native oracle: schema DDL outside the catalog builder's subset
	CodeColumnHintConflict    Code = "SQLETCH216" // `-- @column` hint disagrees with the oracle's column type
)

// Codegen/config codes.
const (
	CodeConfigParse     Code = "SQLETCH300" // sqletch.yaml unreadable/unknown keys
	CodeConfigInvalid   Code = "SQLETCH301" // sqletch.yaml field validation
	CodeExpansionLarge  Code = "SQLETCH302" // static expansion exceeds max_shapes
	CodePolicyInvalid   Code = "SQLETCH303" // a policy declaration is malformed
	CodeShapeCapReached Code = "SQLETCH304" // shape enumeration stopped at its cap (explain --max-shapes, verification.max_shapes)
	CodePathEscape      Code = "SQLETCH306" // cache.path/output.path escapes the project directory
	// A result column's name does not form a valid Go identifier once
	// mapped (an oracle column or quoted alias carrying spaces, braces,
	// punctuation, …): emitting it verbatim would either fail gofmt with
	// no span or, worse, splice attacker-influenced text into the
	// generated package. Refuse it and ask for an `AS` alias / `-- @column`.
	CodeInvalidColumnIdentifier Code = "SQLETCH307"
	CodeSourceUnreadable        Code = "SQLETCH308" // a glob-matched template file could not be read (LSP degrades past it)
	CodeNameCollision           Code = "SQLETCH310" // generated Go identifiers collide
	CodeUnsupportedType         Code = "SQLETCH311" // no Go mapping for a database type
	// Nullability-override hygiene (sqletch.yaml `overrides` and
	// `-- @nullable` directives alike): overrides are the analyzer's
	// escape hatch and are applied by RESULT-COLUMN NAME, so a key that
	// matches nothing is dead and a key matching several same-named
	// columns forces all of them at once.
	CodeOverrideUnknownColumn   Code = "SQLETCH312" // a nullability override names no result column of the query
	CodeOverrideAmbiguousColumn Code = "SQLETCH313" // a nullability override matches multiple same-named result columns
	// A result column's nullability is forced from two places at once
	// (sqletch.yaml `overrides` AND a `-- @nullable` directive), even
	// when they agree: one declaration per column, so a reviewer never
	// has to reconcile two (docs/design/25-nullable-directive.md).
	CodeNullOverrideConflict Code = "SQLETCH319"

	// Multi-target resolution (docs/design/19-multi-target-output.md §4).
	// A template file belongs to exactly one generated package, and an
	// output directory to exactly one package name — otherwise "which
	// package is this query in" has no answer, and generate would emit
	// two packages over one directory.
	CodeTargetFileOverlap Code = "SQLETCH314" // a template file is claimed by two targets
	CodeTargetCollision   Code = "SQLETCH315" // two targets resolve to one path with different packages
	CodeTargetNoMatch     Code = "SQLETCH316" // a queries pattern matched no file (warning)
	CodeTargetNameSpan    Code = "SQLETCH317" // an overrides/static_expansion name exists in several targets (warning)

	// CodeBadDefaultTimeout: query_timeout.default is not a positive Go
	// duration (docs/design/23-query-timeout.md).
	CodeBadDefaultTimeout Code = "SQLETCH318"

	// CodeEnumLabelIdent (warning): a database enum's labels do not map
	// to distinct Go identifiers, so its generated type carries no
	// constants (docs/design/26-postgres-enum-types.md D2).
	CodeEnumLabelIdent Code = "SQLETCH320"

	// CodeDevDSNPolicy: a PostgreSQL database.dsn is refused by the
	// dev-database DSN policy — a key outside the allow-list, or more
	// than one host (security audit F4; docs/design/07-cli-config.md
	// "Dev-database DSN policy").
	CodeDevDSNPolicy Code = "SQLETCH321"

	// CodeSQLiteFileAccess: a SQLite schema statement names a database
	// file (ATTACH, VACUUM INTO, a directory-redirecting PRAGMA). The
	// engine runs in-process over the host filesystem, so it would
	// write outside the project, bypassing SQLETCH306 (security audit
	// F15). Also: it creates something in the temp schema, which the
	// catalog snapshot does not show.
	CodeSQLiteFileAccess Code = "SQLETCH322"

	// CodeGeneratedStale: `check` found a generated file on disk that
	// is not what `generate` writes for the current templates, schema
	// and config — different bytes, missing, or a leftover *.gen.go,
	// also in a directory that no target writes into any more (a warning
	// from `generate`)
	// (docs/design/07-cli-config.md "Generated-code currency").
	CodeGeneratedStale Code = "SQLETCH323"
)

type Diagnostic struct {
	Code     Code
	Severity Severity
	Span     Span
	Message  string
	Hint     string
}

func Errorf(code Code, span Span, format string, args ...any) Diagnostic {
	return Diagnostic{Code: code, Severity: Error, Span: span, Message: fmt.Sprintf(format, args...)}
}

func Warnf(code Code, span Span, format string, args ...any) Diagnostic {
	return Diagnostic{Code: code, Severity: Warning, Span: span, Message: fmt.Sprintf(format, args...)}
}

func (d Diagnostic) WithHint(format string, args ...any) Diagnostic {
	d.Hint = fmt.Sprintf(format, args...)
	return d
}

// HasErrors reports whether any diagnostic is of Error severity.
func HasErrors(diags []Diagnostic) bool {
	for _, d := range diags {
		if d.Severity == Error {
			return true
		}
	}
	return false
}

// Sort orders diagnostics by (file, offset, code) for stable output.
func Sort(diags []Diagnostic) {
	sort.SliceStable(diags, func(i, j int) bool {
		a, b := diags[i], diags[j]
		if a.Span.File != b.Span.File {
			return a.Span.File < b.Span.File
		}
		if a.Span.Start != b.Span.Start {
			return a.Span.Start < b.Span.Start
		}
		return a.Code < b.Code
	})
}

// Render produces the human-readable one-line form
// "file:line:col: error[CODE]: message". The full excerpt renderer
// arrives in P7; this form is enough for tests and early CLI output.
func (d Diagnostic) Render(src []byte) string {
	return d.RenderWith(src, NewLineMap(src))
}

// RenderWith is Render reusing a precomputed line index. Rendering a
// batch of diagnostics for one file builds the index once (O(n)) and
// then locates each diagnostic in O(log lines) instead of O(offset) —
// see PrintDiags. Output is byte-identical to Render.
func (d Diagnostic) RenderWith(src []byte, lm *LineMap) string {
	line, col := lm.LineCol(d.Span.Start)
	var b strings.Builder
	fmt.Fprintf(&b, "%s:%d:%d: %s[%s]: %s", EscapeLine(d.Span.File), line, col, d.Severity, d.Code, EscapeMessage(d.Message))
	if d.Hint != "" {
		fmt.Fprintf(&b, "\nhelp: %s", EscapeMessage(d.Hint))
	}
	return b.String()
}

// RenderExcerpt produces the multi-line form with a source excerpt and
// caret underline (design 07 §3):
//
//	file:12:7: error[SQLETCHnnn]: message
//	   |
//	12 |   AND organization_id = :org
//	   |       ^^^^^^^^^^^^^^^
//	help: …
func (d Diagnostic) RenderExcerpt(src []byte) string {
	return d.RenderExcerptWith(src, NewLineMap(src))
}

// RenderExcerptWith is RenderExcerpt reusing a precomputed line index
// (see RenderWith / PrintDiags). Output is byte-identical to
// RenderExcerpt.
func (d Diagnostic) RenderExcerptWith(src []byte, lm *LineMap) string {
	// Defense in depth: every in-tree Span constructor clamps offsets
	// into [0,len(src)], but this exported renderer must never panic on
	// a hand-built out-of-range span — a negative Start would index
	// src[-1] below. Mirror the constructors' clamp here so the CLI/LSP
	// printer stays panic-free whatever span it is handed.
	if d.Span.Start < 0 {
		d.Span.Start = 0
	}
	if d.Span.Start > len(src) {
		d.Span.Start = len(src)
	}
	if d.Span.End < d.Span.Start {
		d.Span.End = d.Span.Start
	}
	if d.Span.End > len(src) {
		d.Span.End = len(src)
	}
	if len(src) == 0 || d.Span.Start >= len(src) {
		return d.RenderWith(src, lm)
	}
	line, _ := lm.LineCol(d.Span.Start)
	lineStart := d.Span.Start
	for lineStart > 0 && src[lineStart-1] != '\n' {
		lineStart--
	}
	lineEnd := d.Span.Start
	for lineEnd < len(src) && src[lineEnd] != '\n' {
		lineEnd++
	}
	spanEnd := d.Span.End
	if spanEnd > lineEnd || spanEnd <= d.Span.Start {
		spanEnd = d.Span.Start + 1
	}
	capEnd := min(lineEnd, spanEnd)

	lineText, prefixRunes, caretRunes := excerptLine(src, lineStart, lineEnd, d.Span.Start, capEnd)

	gutter := fmt.Sprintf("%d", line)
	pad := strings.Repeat(" ", len(gutter))
	var b strings.Builder
	lineNo, col := lm.LineCol(d.Span.Start)
	fmt.Fprintf(&b, "%s:%d:%d: %s[%s]: %s\n", EscapeLine(d.Span.File), lineNo, col, d.Severity, d.Code, EscapeMessage(d.Message))
	fmt.Fprintf(&b, "%s |\n", pad)
	fmt.Fprintf(&b, "%s | %s\n", gutter, lineText)
	fmt.Fprintf(&b, "%s | %s%s", pad, strings.Repeat(" ", prefixRunes), strings.Repeat("^", caretRunes))
	if d.Hint != "" {
		fmt.Fprintf(&b, "\nhelp: %s", EscapeMessage(d.Hint))
	}
	return b.String()
}

const (
	// A line at or below this many bytes renders in full, exactly as
	// before. Past it the excerpt is windowed around the span: a single
	// pathological line (e.g. a 1 MB one-liner) otherwise made each
	// diagnostic copy the whole line and rune-count the whole prefix —
	// O(line) per diagnostic, gigabytes of output across many.
	excerptFullMaxBytes = 320
	// Context runes shown on each side of the span in a windowed excerpt.
	excerptCtxRunes = 48
	// Longest caret underline in a windowed excerpt; a span covering a
	// huge line is shown truncated rather than underlined end to end.
	excerptMaxCaretRunes = 160
)

// excerptLine returns the excerpt line text, the rune count before the
// caret (left padding), and the caret length in runes. For lines up to
// excerptFullMaxBytes it is the whole line; longer lines are windowed
// around [start,capEnd] with ellipses so both the work and the output
// stay bounded.
func excerptLine(src []byte, lineStart, lineEnd, start, capEnd int) (text string, prefixRunes, caretRunes int) {
	if lineEnd > lineStart && lineEnd < len(src) && src[lineEnd-1] == '\r' {
		// The CR of a CRLF line end is no part of the line.
		lineEnd--
		start, capEnd = min(start, lineEnd), min(capEnd, lineEnd)
	}
	// A span can begin or end inside a character. The caret covers whole
	// ones.
	if start < lineEnd {
		_, last := runeAt(src, lineStart, lineEnd, max(start, capEnd-1))
		start, _ = runeAt(src, lineStart, lineEnd, start)
		capEnd = last
	}
	winStart, winEnd, caretEnd := lineStart, lineEnd, capEnd
	if lineEnd-lineStart > excerptFullMaxBytes {
		// Windowed: never rune-count or copy beyond the window, so cost is
		// O(excerptCtxRunes + excerptMaxCaretRunes) regardless of line length.
		caretEnd = fwdRunes(src, start, capEnd, excerptMaxCaretRunes)
		winStart = backRunes(src, start, lineStart, excerptCtxRunes)
		winEnd = fwdRunes(src, caretEnd, lineEnd, excerptCtxRunes)
	}

	// The line is foreign text (terminal.go), and the caret is placed
	// under what is shown, so it is counted in the escaped text. A tab
	// stays, as one column. The line number stands before the text.
	from, to := start-winStart, caretEnd-winStart
	text = escapeControls(string(src[winStart:winEnd]), behindText, &from, &to)
	prefixRunes, caretRunes = utf8.RuneCountInString(text[:from]), max(utf8.RuneCountInString(text[from:to]), 1)
	if winStart > lineStart {
		text = "…" + text
		prefixRunes++
	}
	if winEnd < lineEnd {
		text += "…"
	}
	return text, prefixRunes, caretRunes
}

// runeAt returns the bounds of the character that holds src[pos], within
// [lo,hi). A byte that is no part of a valid one stands alone.
func runeAt(src []byte, lo, hi, pos int) (start, end int) {
	for start = pos; start >= lo && start > pos-utf8.UTFMax; start-- {
		if utf8.RuneStart(src[start]) {
			if _, size := utf8.DecodeRune(src[start:hi]); start+size > pos {
				return start, start + size
			}
			break
		}
	}
	return pos, pos + 1
}

// backRunes returns the byte offset n runes before pos, not crossing lo.
// It is bounds-safe on invalid UTF-8 (stray continuation bytes only make
// it stop sooner).
func backRunes(src []byte, pos, lo, n int) int {
	for pos > lo && n > 0 {
		pos--
		for pos > lo && src[pos]&0xC0 == 0x80 {
			pos--
		}
		n--
	}
	return pos
}

// fwdRunes returns the byte offset n runes after pos, not crossing hi.
func fwdRunes(src []byte, pos, hi, n int) int {
	for pos < hi && n > 0 {
		pos++
		for pos < hi && src[pos]&0xC0 == 0x80 {
			pos++
		}
		n--
	}
	return pos
}

// LineCol converts a byte offset into 1-based line and column
// (column counts bytes; rune-aware columns arrive with the P7
// renderer). It builds a one-shot line index; callers rendering many
// diagnostics for the same source should build a LineMap once and reuse
// it (see PrintDiags) to avoid O(offset) per lookup.
func LineCol(src []byte, off int) (line, col int) {
	return NewLineMap(src).LineCol(off)
}

// LineMap is a precomputed index of line-start byte offsets for one
// source, so byte offset → (line, col) is an O(log lines) binary search
// instead of an O(offset) rescan. Rendering d diagnostics for an n-byte
// file drops from O(n·d) to O(n + d·log lines) by building it once.
type LineMap struct {
	// starts[k] is the byte offset at which line k+1 begins; starts[0]
	// is always 0. A '\n' at index j starts a new line at j+1.
	starts []int
	n      int // len(src), for clamping an offset past EOF
}

// NewLineMap builds the line index for src.
func NewLineMap(src []byte) *LineMap {
	starts := []int{0}
	for i := 0; i < len(src); i++ {
		if src[i] == '\n' {
			starts = append(starts, i+1)
		}
	}
	return &LineMap{starts: starts, n: len(src)}
}

// LineCol returns the 1-based line and (byte-)column of off. It is
// byte-identical to the previous linear implementation: an offset past
// EOF clamps to EOF, the column counts bytes since the last '\n', and a
// '\n' byte itself belongs to the line it terminates.
func (m *LineMap) LineCol(off int) (line, col int) {
	if off > m.n {
		off = m.n
	}
	if off < 0 {
		off = 0
	}
	idx := sort.Search(len(m.starts), func(i int) bool { return m.starts[i] > off }) - 1
	return idx + 1, off - m.starts[idx] + 1
}

// LineStartOffset returns the byte offset at which the 0-based line
// begins. A line index at or past the last line clamps to len(src), so
// a position past EOF resolves to EOF — matching the previous linear
// walk that returned len(src) when the requested line ran off the end.
func (m *LineMap) LineStartOffset(line0 int) int {
	if line0 < 0 {
		line0 = 0
	}
	if line0 >= len(m.starts) {
		return m.n
	}
	return m.starts[line0]
}
