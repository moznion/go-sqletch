package template

import (
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/moznion/go-sqletch/internal/diagnostics"
	"github.com/moznion/go-sqletch/internal/dialect"
)

// Scanner turns template source into QueryFiles. It is construct-
// generic; dialect lexical structure comes from the LexerProfile.
type Scanner struct {
	profile dialect.LexerProfile
}

func NewScanner(profile dialect.LexerProfile) *Scanner {
	return &Scanner{profile: profile}
}

var headerRe = regexp.MustCompile(`^--\s*name:\s*([A-Za-z][A-Za-z0-9_]*)\s+:(one|maybe-one|many|exec|execrows)\s*$`)
var (
	paramHintRe = regexp.MustCompile(`^--\s*@param\s+([a-z][a-z0-9_]*)\s*:\s*(.+?)\s*$`)
	colHintRe   = regexp.MustCompile(`^--\s*@column\s+([a-z][a-z0-9_]*)\s*:\s*(.+?)\s*$`)
	// optOutRe matches any @policy-optout-shaped comment; optOutFormRe
	// is the valid form — the split lets malformed annotations get a
	// diagnostic instead of silently staying skeleton text.
	optOutRe = regexp.MustCompile(`^--\s*@policy-optout\b`)
	// timeoutRe matches any @timeout-shaped comment (so a malformed one
	// is diagnosed rather than ignored); timeoutFormRe is the accepted
	// form, whose argument is then parsed by time.ParseDuration.
	timeoutRe     = regexp.MustCompile(`^--\s*@timeout\b`)
	timeoutFormRe = regexp.MustCompile(`^--\s*@timeout\s+(\S+)\s*$`)
	// nullableRe/nullableFormRe are the same split for `-- @nullable`
	// (design 25): one column per directive, a lowercase boolean value.
	nullableRe     = regexp.MustCompile(`^--\s*@nullable\b`)
	nullableFormRe = regexp.MustCompile(`^--\s*@nullable\s+([a-z][a-z0-9_]*)\s*:\s*(true|false)\s*$`)
	optOutFormRe   = regexp.MustCompile(`^--\s*@policy-optout:\s*([a-z][a-z0-9_]*)\s+\((.+)\)\s*$`)
	// applyRe/applyFormRe are the same split for @policy-apply, the
	// acknowledgment half of `require_annotation` (design 14 §12). The
	// trailing reason is OPTIONAL: an acknowledgment claims no
	// exemption, so there is nothing for it to justify.
	applyRe     = regexp.MustCompile(`^--\s*@policy-apply\b`)
	applyFormRe = regexp.MustCompile(`^--\s*@policy-apply:\s*([a-z][a-z0-9_]*)\s*(?:\((.+)\)\s*)?$`)
	// nolintRe/nolintFormRe split `-- @nolint` the same way: any
	// @nolint-shaped comment (`@nolint`, `@nolint:`, `@nolint(`,
	// `@nolint X`) is the directive (so a malformed one is an error
	// rather than an ignored comment), the form is a comma list of codes
	// with an optional trailing `(reason)` (design 24 §4).
	nolintRe     = regexp.MustCompile(`^--\s*@nolint(?:\s|:|\(|$)`)
	nolintBareRe = regexp.MustCompile(`^--\s*@nolint\s*(?:\(.*\)\s*)?$`)
	nolintFormRe = regexp.MustCompile(`^--\s*@nolint\s+(SQLETCHL?[0-9]{3}(?:\s*,\s*SQLETCHL?[0-9]{3})*)\s*(?:\((.*\S.*)\)\s*)?$`)
)
var snakeRe = regexp.MustCompile(`^[a-z][a-z0-9_]*$`)

// clause context, tracked at paren depth 0.
type clauseCtx int

const (
	ctxNone clauseCtx = iota
	ctxProjection
	ctxFrom
	ctxWhere
	ctxGroupBy
	ctxHaving
	ctxOrderBy
	ctxTail
	ctxUpdateTarget
	ctxSet
	ctxInsertTarget
	ctxInsertColumns  // inside the INSERT column-list parens (depth 1)
	ctxInsertAfterCol // after the column list, before VALUES
	ctxValues         // between VALUES rows (depth 0)
	ctxInsertValueRow // inside one VALUES row's parens (depth 1)
	ctxInsertTail     // after a closed VALUES list (ON CONFLICT, …): no more rows
	ctxReturning
)

func (c clauseCtx) String() string {
	switch c {
	case ctxProjection:
		return "SELECT list"
	case ctxFrom:
		return "FROM"
	case ctxWhere:
		return "WHERE"
	case ctxGroupBy:
		return "GROUP BY"
	case ctxHaving:
		return "HAVING"
	case ctxOrderBy:
		return "ORDER BY"
	case ctxTail:
		return "LIMIT/OFFSET/locking clause"
	case ctxSet:
		return "SET"
	case ctxInsertColumns:
		return "INSERT column list"
	case ctxInsertValueRow:
		return "VALUES row"
	default:
		return "statement"
	}
}

// Structural limits of the shape key's encoding (runtime.ShapeKey).
// They are compiler limits, not policy: past them the encoding decays
// silently — a truncated @choose ordinal selects a different case's
// SQL, a truncated @order-by element sorts by a different column — so
// the scanner refuses the template rather than let an unverified shape
// reach a database.
// They are exported so the encoding's other end can pin them: see
// TestShapeKeyLimitsAgree in internal/codegen.
const (
	// MaxGuards: one bit per guard atom in ShapeKey.Guards (uint64).
	MaxGuards = 64
	// MaxOrderKeys: elements pack as key<<1|desc into a uint8, and both
	// shape.orderOptions and runtime.OrderSeq track used keys in a
	// bitmask. 64 keeps the packing well inside uint8 and mirrors
	// MaxGuards.
	MaxOrderKeys = 64
	// MaxChooseOrdinals: ShapeKey.Choices holds one uint8 ordinal per
	// @choose block, counting the @default body.
	MaxChooseOrdinals = 255
	// MaxParams: a bind plan addresses the params struct with
	// runtime.Bind.Idx, an int16. This one bounds the bind plan rather
	// than the shape key, but it is the same kind of limit and the same
	// consequence — codegen would narrow the index silently and bind
	// the wrong value.
	MaxParams = 32767
)

type fileScan struct {
	path    string
	src     []byte
	profile dialect.LexerProfile
	diags   []diagnostics.Diagnostic

	qb            *queryBuilder
	names         map[string]diagnostics.Span
	strayReported bool

	// pendingDirectives buffers directive comments (`-- @param`,
	// `-- @column`, `-- @policy-optout`, `-- @nolint`, …) until their target query is
	// known. A directive attaches to a query only once a real SQL token
	// or construct of that query is seen (in-body directives) or, in the gap before
	// the next `-- name:` header, to the FOLLOWING query — never the
	// previous one, whose queryBuilder is still current at that point.
	pendingDirectives []dialect.Token

	// Per-code emission cap. A pathological input (e.g. a file that is
	// nothing but `$1$1$1…` positional params) would otherwise emit one
	// diagnostic per token — millions of structs, gigabytes of memory —
	// before anything renders. errorf stops appending past the cap and
	// records the overflow so ScanFile can emit one summary per code.
	emitted   map[diagnostics.Code]int
	overflow  map[diagnostics.Code]int
	firstOver map[diagnostics.Code]diagnostics.Span
}

// maxDiagsPerCode bounds how many diagnostics of a single code one file
// emits before the rest collapse into a summary. Chosen far above any
// realistic hand-written template so ordinary output is untouched.
const maxDiagsPerCode = 200

type queryBuilder struct {
	q              *QueryTemplate
	skelStart      int // -1 = no open skeleton chunk
	depth          int
	ctx            clauseCtx
	statementEnded bool
	extraReported  bool
	// R7 bookkeeping: guarded INSERT items must sit at the tail of
	// their clause (after every unconditional item).
	colGuardSeen bool
	rowGuardSeen bool
	// whenKinds is the literal kind of the first @when condition on each
	// parameter: a parameter has one Go type, so later ones must match.
	whenKinds map[string]ValueKind
	// label tells a name after AS (`SELECT o.id AS where`) from a clause
	// keyword, afterDot a part of a qualified name (`o.select`);
	// transition never sees the text of such a name.
	label    dialect.NameAfterAS
	afterDot bool
	// prevKw is the previous top-level keyword seen by transition, used
	// to recognize the two-token `ON CONFLICT` sequence. afterOnConflict
	// records that the INSERT conflict clause has begun: a WHERE inside
	// it (partial-index predicate or DO UPDATE row filter) is not the
	// statement's row filter and must not become WhereKwEnd.
	// isInsert gates the `ON CONFLICT` recognition on the statement
	// actually being an INSERT: `ON CONFLICT` is only meaningful there,
	// whereas `ON` is the ordinary JOIN keyword, so a bare column named
	// `conflict` in a SELECT/UPDATE/DELETE join condition would otherwise
	// spuriously trip afterOnConflict and suppress the real WHERE.
	//
	// isInsert alone is not enough inside a genuine INSERT ... SELECT: the
	// feeding SELECT may itself carry a `JOIN ... ON conflict = …` whose
	// `ON` is the JOIN keyword, forming the same depth-0 `ON` `CONFLICT`
	// pair while isInsert is legitimately true. joinPendingOn/onWasJoin
	// separate the two: a depth-0 JOIN arms joinPendingOn, and the next
	// depth-0 `ON` that consumes it is a JOIN's ON (onWasJoin), so the
	// `CONFLICT` following it is a column, not the conflict clause. The
	// real ON CONFLICT clause's `ON` sits past the completed value source
	// (no JOIN awaiting it), so it is honored.
	prevKw          string
	afterOnConflict bool
	isInsert        bool
	joinPendingOn   bool
	onWasJoin       bool
	// crossNaturalPending records that a depth-0 CROSS or NATURAL join
	// keyword has been seen and its JOIN not yet reached. CROSS/NATURAL
	// joins have NO `ON` clause, so their JOIN must NOT arm joinPendingOn:
	// otherwise a later real `ON CONFLICT`'s `ON` would be mistaken for
	// the join's predicate (onWasJoin=true), afterOnConflict would never
	// flip, and the DO-UPDATE/partial-index WHERE would be wrongly
	// recorded as the statement WhereKwEnd. A NATURAL join may interpose a
	// join-type keyword (NATURAL LEFT/RIGHT/INNER JOIN) between NATURAL and
	// JOIN, so the flag must survive those; it is consumed at the JOIN.
	// Any other intervening depth-0 token clears it (transition): a bare
	// column/alias literally named `cross`/`natural` is not a join keyword
	// and must not disarm the next real JOIN's pending ON.
	//
	// `cross`/`natural` (and STRAIGHT_JOIN, below) are NOT reserved words in
	// every dialect, so the arming is gated on FROM context (qb.ctx ==
	// ctxFrom): only in the FROM clause is such a token a join keyword. A
	// depth-0 projection column named `cross`/`natural`/`straight_join` then
	// never touches the join machine.
	//
	// One residual (LOW, best-effort-for-INSERT): `FROM cross JOIN b …` — a
	// relation/alias literally named `cross` immediately before a real JOIN —
	// IS at ctxFrom, so the gate cannot tell it from a genuine `CROSS JOIN`;
	// the ambiguity is only resolved by the trailing `ON`, past the point the
	// arm must be decided. It is shielded by (1) frontends that do not parse
	// such bare relation names and (2) the SQLETCH125 INSERT-read refusal
	// (internal/policy/insert_read_shield_test.go). Pinned by
	// TestScan_InsertSelectStrayCrossBeforeJoinResidualPinned.
	//
	// STRAIGHT_JOIN (MySQL) lexes as a SINGLE identifier token, so it never
	// matches the `JOIN` case and so never armed joinPendingOn on its own;
	// it is an ON-bearing forced inner join, so transition arms
	// joinPendingOn for it explicitly (in FROM context) — a bare `conflict`
	// column in its ON must not be mistaken for the conflict clause.
	crossNaturalPending bool
}

func (s *Scanner) ScanFile(path string, src []byte) (*QueryFile, []diagnostics.Diagnostic) {
	return s.ScanFileFrom(path, src, 0)
}

// ScanFileFrom is ScanFile that begins scanning at byte offset start,
// while still treating src as the whole offset-preserving buffer: every
// emitted span and offset indexes src exactly as ScanFile would, so for
// any start whose skipped prefix src[:start] is scan-inert trivia the
// result is byte-identical to ScanFile(path, src).
//
// It exists for gosrc's Go-source views (docs/design/13 §3): a marked
// const's view is the whole file with everything but that one literal
// blanked to spaces/newlines. Scanning such a view from 0 re-lexes the
// blank prefix — and copies it whole as a single whitespace token's
// Text — once per const, which is O(consts × file size) quadratic CPU
// (and hangs the LSP on file-open through cli.scanSource). Starting at
// the literal's own offset skips that inert prefix without moving any
// span. start is clamped to [0, len(src)].
func (s *Scanner) ScanFileFrom(path string, src []byte, start int) (*QueryFile, []diagnostics.Diagnostic) {
	fs := &fileScan{path: path, src: src, profile: s.profile, names: map[string]diagnostics.Span{}}
	file := &QueryFile{Path: path}

	if start < 0 {
		start = 0
	}
	if start > len(src) {
		start = len(src)
	}
	pos := start
	// A leading UTF-8 BOM (EF BB BF) is editor byte-order noise, not
	// template content. Skip it as leading trivia WITHOUT rewriting the
	// buffer, so every span/offset (and the LSP's UTF-16 mapping) still
	// indexes the original bytes. Otherwise the BOM lexes as an
	// identifier and trips SQLETCH003 "statement without a query header".
	// Only meaningful at the true file start; a windowed start (start>0)
	// begins inside a template literal, past any BOM.
	if start == 0 && len(src) >= 3 && src[0] == 0xEF && src[1] == 0xBB && src[2] == 0xBF {
		pos = 3
	}
	fs.checkLoneCR(pos)
	for pos <= len(src) {
		if pos < len(src) && src[pos] == '@' {
			if name, nameEnd := matchConstruct(s.profile, src, pos); name != "" {
				pos = fs.handleConstruct(name, pos, nameEnd)
				if fs.qb != nil && !fs.qb.statementEnded {
					fs.qb.q.StmtEnd = pos
				}
				continue
			}
		}
		tok, err := s.profile.NextToken(src, pos)
		if err != nil {
			le := err.(*dialect.LexError)
			fs.errorf(diagnostics.CodeConstructGrammar, fs.span(le.Pos, le.Pos+1), "%s", le.Msg)
			break
		}
		if tok.Kind == dialect.KindEOF {
			break
		}
		fs.handleToken(file, tok)
		pos = tok.End
	}
	// Trailing directives with no following query belong to the last one.
	if fs.qb != nil {
		fs.applyDirectives(fs.qb.q)
	}
	fs.finalize(file, len(src))
	fs.flushOverflow()
	diagnostics.Sort(fs.diags)
	return file, fs.diags
}

// checkLoneCR reports SQLETCH024 for every carriage return not
// followed by a line feed outside a string literal or quoted identifier,
// on every dialect (security audit F11/F12, owner decision 2026-10-21;
// docs/design/01 §1). Engines disagree on whether a lone CR ends a `--`
// comment — PostgreSQL ends it there, MySQL/TiDB and SQLite/rqlite do
// not — and sqletch's internal readers (weave idempotence, Enforce,
// clause offsets, line/column mapping, the LSP's line model) are not
// all the engine's lexer. A policy conjunct after `-- note<CR>` was live
// SQL to the weaver and Enforce but comment text to the engine: a silent
// cross-tenant leak. Rejecting the byte removes the disagreement rather
// than choosing a side; CRLF (CR then LF) is unaffected.
//
// It is a separate pass over the profile's token stream from pos, so
// string/identifier quoting is the profile's own; constructs lex as
// ordinary tokens here (an operator or a variable), which never changes
// where a quoted token starts. A lex error ends the pass — the main
// scan reports it.
func (fs *fileScan) checkLoneCR(pos int) {
	src := fs.src
	for pos < len(src) {
		tok, err := fs.profile.NextToken(src, pos)
		if err != nil || tok.Kind == dialect.KindEOF || tok.End <= pos {
			return
		}
		quoted := tok.Kind == dialect.KindString || tok.Kind == dialect.KindQuotedIdent ||
			tok.Kind == dialect.KindVariable // a CR can only stand in its quoted name
		if !quoted {
			for i := tok.Start; i < tok.End; i++ {
				if src[i] == '\r' && (i+1 >= len(src) || src[i+1] != '\n') {
					fs.emit(diagnostics.Errorf(diagnostics.CodeLoneCR, fs.span(i, i+1),
						"lone carriage return (CR not followed by LF) outside a string literal or quoted identifier: database engines disagree on whether it ends a `--` line comment (PostgreSQL ends it there, MySQL and SQLite do not), so the text after it could be live SQL to sqletch but comment text to the engine — a policy conjunct sqletch credits or weaves would then not be applied").
						WithHint("convert the file's line endings to LF (CRLF is also accepted); a CR inside a string literal is fine"))
				}
			}
		}
		pos = tok.End
	}
}

// span builds a file span, clamped to the source bounds. Several call
// sites point at "the character after X" (`fs.span(p, p+1)`) to mark an
// empty body; when X ends at EOF there is no such character and the
// naive span runs one past the end. Consumers index the source with
// these — the excerpt renderer, and the LSP's UTF-16 position
// conversion — so the clamp lives in the single constructor rather than
// at each call site, making the in-bounds invariant structural.
func (fs *fileScan) span(start, end int) diagnostics.Span {
	n := len(fs.src)
	if start > n {
		start = n
	}
	if start < 0 {
		start = 0
	}
	if end > n {
		end = n
	}
	if end < start {
		end = start
	}
	return diagnostics.Span{File: fs.path, Start: start, End: end}
}

func (fs *fileScan) errorf(code diagnostics.Code, span diagnostics.Span, format string, args ...any) {
	fs.emit(diagnostics.Errorf(code, span, format, args...))
}

// emit records a diagnostic, enforcing the per-code cap so that
// adversarial input producing O(input) same-code errors cannot build an
// unbounded slab of diagnostic structs. Every emission site — errorf
// and the direct-append callers that attach a hint — must go through
// here; the cap belongs to the code, not to a particular call shape.
func (fs *fileScan) emit(d diagnostics.Diagnostic) {
	if fs.emitted[d.Code] >= maxDiagsPerCode {
		if fs.overflow == nil {
			fs.overflow = map[diagnostics.Code]int{}
			fs.firstOver = map[diagnostics.Code]diagnostics.Span{}
		}
		if fs.overflow[d.Code] == 0 {
			fs.firstOver[d.Code] = d.Span
		}
		fs.overflow[d.Code]++
		return
	}
	if fs.emitted == nil {
		fs.emitted = map[diagnostics.Code]int{}
	}
	fs.emitted[d.Code]++
	fs.diags = append(fs.diags, d)
}

// flushOverflow appends one summary diagnostic per code whose emission
// hit maxDiagsPerCode, so a capped file still reports that the code
// occurred and how many times were suppressed. Codes are visited in
// sorted order for deterministic output.
func (fs *fileScan) flushOverflow() {
	if len(fs.overflow) == 0 {
		return
	}
	codes := make([]diagnostics.Code, 0, len(fs.overflow))
	for c := range fs.overflow {
		codes = append(codes, c)
	}
	slices.Sort(codes)
	for _, c := range codes {
		fs.diags = append(fs.diags, diagnostics.Errorf(c, fs.firstOver[c],
			"%d further %s diagnostics in this file were suppressed; fix the reported occurrences and re-run", fs.overflow[c], c))
	}
}

func (fs *fileScan) handleToken(file *QueryFile, tok dialect.Token) {
	if tok.Kind == dialect.KindLineComment {
		if m := headerRe.FindStringSubmatch(tok.Text); m != nil {
			fs.finalize(file, tok.Start)
			fs.startQuery(m[1], m[2], tok)
			// Directives seen in the gap since the previous query's last
			// real token belong to THIS new query, not the previous one.
			fs.applyDirectives(fs.qb.q)
			return
		}
		if isDirectiveComment(tok.Text) && fs.qb != nil {
			// Buffer, don't attach yet: the target query is settled once a
			// real SQL token or the next header arrives. (Directives before
			// the first header, fs.qb == nil, stay ignored as before.)
			fs.pendingDirectives = append(fs.pendingDirectives, tok)
			// fall through: the comment remains skeleton text.
		}
	}
	if fs.qb == nil {
		switch tok.Kind {
		case dialect.KindWhitespace, dialect.KindLineComment, dialect.KindBlockComment:
			return
		default:
			if !fs.strayReported {
				fs.errorf(diagnostics.CodeMissingHeader, fs.span(tok.Start, tok.End),
					"statement without a query header; every query starts with `-- name: QueryName :many` (or :one/:maybe-one/:exec/:execrows)")
				fs.strayReported = true
			}
			return
		}
	}
	// A real (non-trivia) SQL token of the current query claims any
	// buffered directives: they annotate THIS query, since its body
	// continues past them.
	switch tok.Kind {
	case dialect.KindWhitespace, dialect.KindLineComment, dialect.KindBlockComment:
	default:
		fs.applyDirectives(fs.qb.q)
	}
	fs.qb.feed(fs, tok)
}

// isDirectiveComment reports whether a line comment is one of the
// per-query directives (`-- @param`, `-- @column`, `-- @policy-optout`,
// `-- @policy-apply`, `-- @timeout`, `-- @nolint`, `-- @nullable`),
// including a malformed policy, @nolint or @nullable annotation (which still targets a query, so its
// diagnostic must attach there too).
func isDirectiveComment(text string) bool {
	return paramHintRe.MatchString(text) ||
		colHintRe.MatchString(text) ||
		optOutRe.MatchString(text) ||
		applyRe.MatchString(text) ||
		timeoutRe.MatchString(text) ||
		nolintRe.MatchString(text) ||
		nullableRe.MatchString(text)
}

// applyDirectives attaches every buffered directive to q (in source
// order) and clears the buffer.
func (fs *fileScan) applyDirectives(q *QueryTemplate) {
	for _, tok := range fs.pendingDirectives {
		fs.applyDirective(q, tok)
	}
	fs.pendingDirectives = nil
}

// applyDirective records one buffered directive comment against q. The
// comment stays in the skeleton verbatim (handled separately); this only
// populates the parsed directive fields.
func (fs *fileScan) applyDirective(q *QueryTemplate, tok dialect.Token) {
	if m := paramHintRe.FindStringSubmatch(tok.Text); m != nil {
		if q.TypeHints == nil {
			q.TypeHints = map[string]TypeHint{}
		}
		q.TypeHints[m[1]] = TypeHint{SQLType: m[2], Span: fs.span(tok.Start, tok.End)}
		return
	}
	if m := colHintRe.FindStringSubmatch(tok.Text); m != nil {
		if q.ColumnHints == nil {
			q.ColumnHints = map[string]TypeHint{}
		}
		q.ColumnHints[m[1]] = TypeHint{SQLType: m[2], Span: fs.span(tok.Start, tok.End)}
		return
	}
	if optOutRe.MatchString(tok.Text) {
		if m := optOutFormRe.FindStringSubmatch(tok.Text); m != nil {
			q.PolicyOptOuts = append(q.PolicyOptOuts, PolicyOptOut{
				Policy: m[1], Reason: strings.TrimSpace(m[2]), Span: fs.span(tok.Start, tok.End),
			})
		} else {
			fs.errorf(diagnostics.CodeConstructGrammar, fs.span(tok.Start, tok.End),
				"malformed @policy-optout; the reason is mandatory: `-- @policy-optout: policy_name (reason)`")
		}
		return
	}
	if timeoutRe.MatchString(tok.Text) {
		fs.applyTimeout(q, tok)
		return
	}
	if applyRe.MatchString(tok.Text) {
		if m := applyFormRe.FindStringSubmatch(tok.Text); m != nil {
			q.PolicyApplies = append(q.PolicyApplies, PolicyApply{
				Policy: m[1], Reason: strings.TrimSpace(m[2]), Span: fs.span(tok.Start, tok.End),
			})
		} else {
			fs.errorf(diagnostics.CodeConstructGrammar, fs.span(tok.Start, tok.End),
				"malformed @policy-apply; the form is `-- @policy-apply: policy_name` with an optional trailing `(reason)`")
		}
		return
	}
	if nolintRe.MatchString(tok.Text) {
		fs.applyNoLint(q, tok)
		return
	}
	if nullableRe.MatchString(tok.Text) {
		fs.applyNullable(q, tok)
	}
}

// applyNullable parses one `-- @nullable` directive. Every malformed
// form is an error that records nothing: silently keeping the
// analyzer's verdict would generate a type the author believes was
// overridden.
func (fs *fileScan) applyNullable(q *QueryTemplate, tok dialect.Token) {
	span := fs.span(tok.Start, tok.End)
	m := nullableFormRe.FindStringSubmatch(tok.Text)
	if m == nil {
		fs.errorf(diagnostics.CodeBadNullable, span,
			"malformed @nullable; the form is `-- @nullable column_name: true|false`, one result column per directive")
		return
	}
	if _, dup := q.NullOverrides[m[1]]; dup {
		fs.errorf(diagnostics.CodeBadNullable, span,
			"duplicate @nullable for column %q of query %s; a column has one declared nullability, and with two the effective one would depend on source order", m[1], q.Name)
		return
	}
	if q.NullOverrides == nil {
		q.NullOverrides = map[string]NullOverrideDirective{}
	}
	q.NullOverrides[m[1]] = NullOverrideDirective{Nullable: m[2] == "true", Span: span}
}

// applyNoLint records one `-- @nolint` directive. It is all-or-nothing:
// a directive naming any code outside the performance-lint vocabulary
// records none of its codes, so a typo can never leave a half-applied
// suppression behind the error.
func (fs *fileScan) applyNoLint(q *QueryTemplate, tok dialect.Token) {
	span := fs.span(tok.Start, tok.End)
	vocab := make([]string, len(diagnostics.PerfLintCodes))
	for i, c := range diagnostics.PerfLintCodes {
		vocab[i] = string(c)
	}
	hint := "@nolint suppresses performance lints only: " + strings.Join(vocab, ", ")
	m := nolintFormRe.FindStringSubmatch(tok.Text)
	if m == nil {
		msg := "malformed @nolint; the form is `-- @nolint SQLETCHnnn[, SQLETCHnnn…]` with an optional trailing `(reason)`"
		if nolintBareRe.MatchString(tok.Text) {
			// Unlike golangci-lint's bare //nolint, there is no
			// suppress-everything form: a blanket opt-out would also
			// hide every lint added later.
			msg = "@nolint must name the codes it suppresses (there is no suppress-all form); write `-- @nolint SQLETCHnnn[, SQLETCHnnn…] (reason)`"
		}
		fs.emit(diagnostics.Errorf(diagnostics.CodeBadNoLint, span, "%s", msg).WithHint("%s", hint))
		return
	}
	var codes []diagnostics.Code
	for _, raw := range strings.Split(m[1], ",") {
		c := diagnostics.Code(strings.TrimSpace(raw))
		if !diagnostics.IsPerfLint(c) {
			fs.emit(diagnostics.Errorf(diagnostics.CodeBadNoLint, span,
				"@nolint names %s, which is not a performance lint; soundness and rule diagnostics cannot be suppressed per query, and an unknown code would suppress nothing", c).
				WithHint("%s", hint))
			return
		}
		if !slices.Contains(codes, c) {
			// A repeat shares the directive's span, so it could only
			// duplicate every verdict about the code.
			codes = append(codes, c)
		}
	}
	reason := strings.TrimSpace(m[2])
	for _, c := range codes {
		q.NoLints = append(q.NoLints, NoLint{Code: c, Reason: reason, Span: span})
	}
}

// applyTimeout parses one `-- @timeout` directive. Every malformed
// form is an error that records nothing: silently falling back to "no
// timeout" (or to the config default) would leave unbounded a query
// its author believes is bounded.
func (fs *fileScan) applyTimeout(q *QueryTemplate, tok dialect.Token) {
	span := fs.span(tok.Start, tok.End)
	const form = "the form is `-- @timeout <duration>` with a positive Go duration such as `500ms` or `2s`, or `-- @timeout none` to opt out of query_timeout.default"
	if q.Timeout != nil {
		fs.errorf(diagnostics.CodeBadTimeout, span,
			"duplicate @timeout for query %s; a query has one deadline, and with two the effective one would depend on source order", q.Name)
		return
	}
	m := timeoutFormRe.FindStringSubmatch(tok.Text)
	if m == nil {
		fs.errorf(diagnostics.CodeBadTimeout, span, "malformed @timeout; %s", form)
		return
	}
	if m[1] == "none" {
		q.Timeout = &TimeoutDirective{None: true, Span: span}
		return
	}
	d, err := time.ParseDuration(m[1])
	if err != nil {
		fs.errorf(diagnostics.CodeBadTimeout, span, "malformed @timeout %q; %s", m[1], form)
		return
	}
	if d <= 0 {
		fs.errorf(diagnostics.CodeBadTimeout, span,
			"@timeout %q is not positive; a zero or negative deadline would fail every call before it reaches the database (%s)", m[1], form)
		return
	}
	q.Timeout = &TimeoutDirective{Duration: d, Span: span}
}

func (fs *fileScan) startQuery(name, ann string, headerTok dialect.Token) {
	if prev, dup := fs.names[name]; dup {
		fs.errorf(diagnostics.CodeDuplicateQueryName, fs.span(headerTok.Start, headerTok.End),
			"duplicate query name %q (previously defined at offset %d)", name, prev.Start)
	}
	fs.names[name] = fs.span(headerTok.Start, headerTok.End)
	annotation := map[string]Annotation{
		"one": AnnotationOne, "maybe-one": AnnotationMaybeOne, "many": AnnotationMany,
		"exec": AnnotationExec, "execrows": AnnotationExecRows,
	}[ann]
	fs.qb = &queryBuilder{
		q: &QueryTemplate{
			Name:       name,
			Annotation: annotation,
			HeaderSpan: fs.span(headerTok.Start, headerTok.End),
			Params:     map[string]*Param{},
			WhereKwEnd: -1,
			TailStart:  -1,
			StmtEnd:    -1,
		},
		skelStart: headerTok.End,
		ctx:       ctxNone,
	}
	fs.strayReported = false
}

func (qb *queryBuilder) feed(fs *fileScan, tok dialect.Token) {
	if qb.statementEnded {
		switch tok.Kind {
		case dialect.KindWhitespace, dialect.KindLineComment, dialect.KindBlockComment:
			return
		default:
			if !qb.extraReported {
				fs.errorf(diagnostics.CodeMultipleStatements, fs.span(tok.Start, tok.End),
					"only one statement per query header; start a new `-- name:` header for the next query")
				qb.extraReported = true
			}
			return
		}
	}
	switch tok.Kind {
	case dialect.KindWhitespace, dialect.KindLineComment, dialect.KindBlockComment, dialect.KindSemicolon:
	default:
		// The weaver's fallback insertion point: end of the last
		// statement token, semicolon excluded.
		qb.q.StmtEnd = tok.End
	}
	isName := qb.label.Next(tok)
	switch tok.Kind {
	case dialect.KindWhitespace, dialect.KindLineComment, dialect.KindBlockComment:
	default:
		isName = isName || qb.afterDot || fs.dotAt(tok.End)
		qb.afterDot = isDot(tok)
	}
	switch tok.Kind {
	case dialect.KindLParen:
		if qb.depth == 0 {
			switch qb.ctx {
			case ctxInsertTarget:
				qb.ctx = ctxInsertColumns
				qb.colGuardSeen = false
			case ctxValues:
				qb.ctx = ctxInsertValueRow
				qb.rowGuardSeen = false
				qb.q.InsertValGuards = append(qb.q.InsertValGuards, nil)
			}
		}
		qb.depth++
	case dialect.KindRParen:
		if qb.depth > 0 {
			qb.depth--
		}
		if qb.depth == 0 {
			switch qb.ctx {
			case ctxInsertColumns:
				qb.ctx = ctxInsertAfterCol
			case ctxInsertValueRow:
				qb.ctx = ctxValues
			}
		}
	case dialect.KindComma:
		// R7 tail rule: an unconditional item after a guarded one would
		// break positional alignment across shapes.
		if qb.depth == 1 &&
			((qb.ctx == ctxInsertColumns && qb.colGuardSeen) ||
				(qb.ctx == ctxInsertValueRow && qb.rowGuardSeen)) {
			fs.errorf(diagnostics.CodePairedGuards, fs.span(tok.Start, tok.End),
				"unconditional item after optional items in the %s; keep optional column/value pairs at the end (R7)", qb.ctx)
		}
	case dialect.KindSemicolon:
		if qb.depth == 0 {
			qb.statementEnded = true
		}
	case dialect.KindParamRef:
		fs.recordParam(qb.q, tok.Text[1:], fs.span(tok.Start, tok.End), nil, false, false)
	case dialect.KindPositionalParam:
		fs.errorf(diagnostics.CodePositionalParam, fs.span(tok.Start, tok.End),
			"positional parameter %q is not allowed; use a named parameter (:name)", tok.Text)
	case dialect.KindIdent:
		if qb.depth == 0 {
			kw := ""
			if !isName {
				kw = dialect.ASCIIUpper(tok.Text)
			}
			qb.transition(kw, tok)
		}
	}
}

// dotAt reports whether src[end] is the dot of a qualified name, so that
// the word ending there is its first part: `select.id` names a table on
// MySQL, which reads a reserved word as a keyword only when white space
// stands before the dot. The dot of a number (`OFFSET.5`) is part of the
// number's token.
func (fs *fileScan) dotAt(end int) bool {
	if end >= len(fs.src) || fs.src[end] != '.' {
		return false
	}
	tok, err := fs.profile.NextToken(fs.src, end)
	return err == nil && isDot(tok)
}

func isDot(tok dialect.Token) bool { return tok.Kind == dialect.KindOther && tok.Text == "." }

// transition moves the clause context on one top-level identifier. kw is
// its upper-cased text, or "" for a word that is a name whatever its
// spelling.
func (qb *queryBuilder) transition(kw string, tok dialect.Token) {
	prevKw := qb.prevKw
	qb.prevKw = kw
	// A closed VALUES list ends at the first top-level keyword after it
	// (ON CONFLICT, RETURNING, …). Leaving ctxValues here stops the
	// conflict-target / partial-index parens from being read as another
	// VALUES row, which appended a phantom InsertValGuards entry and then
	// false-rejected legitimate upserts under R7 (SQLETCH119). Rows are
	// separated by commas, never keywords, so no real row is lost.
	if qb.ctx == ctxValues && kw != "VALUES" {
		qb.ctx = ctxInsertTail
	}
	// `ON CONFLICT` opens the INSERT conflict clause: a WHERE within it
	// (a partial-index predicate or the DO UPDATE row filter) is not the
	// statement's row filter, so it must never be recorded as WhereKwEnd.
	// Only honor the pair inside an INSERT — outside one `ON` is the JOIN
	// keyword, so a bare column named `conflict` must not suppress the
	// real WHERE (which would splice the policy weaver's conjunct into the
	// wrong place, or double the WHERE via the tail fallback).
	//
	// Even inside an INSERT the `ON` must not be a JOIN's ON: a genuine
	// INSERT ... SELECT can feed from `JOIN … ON conflict = …`, and there
	// the pair is still a join predicate on a column named `conflict`, not
	// the conflict clause. onWasJoin (set when the preceding `ON` consumed
	// a pending JOIN) rules that case out; the real ON CONFLICT clause's
	// `ON` has no JOIN awaiting it.
	if qb.isInsert && prevKw == "ON" && kw == "CONFLICT" && !qb.onWasJoin {
		qb.afterOnConflict = true
	}
	// crossNaturalPending must only survive from a genuine CROSS/NATURAL
	// join keyword to ITS JOIN. Between them, valid SQL admits only the
	// join-type modifiers of a NATURAL join (NATURAL LEFT/RIGHT/INNER
	// [OUTER] JOIN). Any OTHER depth-0 keyword or identifier means the
	// earlier `cross`/`natural` was not a join keyword at all but a column
	// or alias literally named that — it must NOT disarm the next real
	// JOIN's pending ON, or a following bare `ON conflict` would be
	// mis-read as the conflict clause and suppress the statement's real
	// WHERE. Clear it here for non-modifiers; the CROSS/NATURAL and JOIN
	// cases below re-arm or consume it.
	if qb.crossNaturalPending {
		switch kw {
		case "JOIN", "CROSS", "NATURAL", "LEFT", "RIGHT", "INNER", "OUTER", "FULL":
			// keep pending across the modifiers of a CROSS/NATURAL join
		default:
			qb.crossNaturalPending = false
		}
	}
	switch kw {
	case "CROSS", "NATURAL":
		// A CROSS/NATURAL join has no `ON` clause; remember that so the
		// JOIN keyword below does not arm a pending join-ON that a later
		// real `ON CONFLICT` would then wrongly consume. NATURAL may be
		// followed by LEFT/RIGHT/INNER before JOIN, so the flag persists
		// until the JOIN keyword clears it.
		//
		// Gate on FROM context: `cross`/`natural` are NOT reserved words in
		// every dialect, so at depth 0 outside FROM (e.g. a projection column
		// literally named `cross`) the token is not a join keyword and must
		// not touch the join machine.
		if qb.ctx == ctxFrom {
			qb.crossNaturalPending = true
		}
	case "JOIN":
		// A depth-0 JOIN arms the next depth-0 `ON` as its join predicate,
		// UNLESS it is a CROSS/NATURAL join (no ON clause), which leaves the
		// pending arm clear so a following real `ON CONFLICT` is recognized.
		qb.joinPendingOn = !qb.crossNaturalPending
		qb.crossNaturalPending = false
	case "STRAIGHT_JOIN":
		// STRAIGHT_JOIN (MySQL) is a single-token forced INNER join that
		// DOES take an `ON` clause, so like JOIN it arms the next depth-0
		// `ON` as its predicate. It lexes as one identifier, never matching
		// the `JOIN` case, so it must be handled explicitly; it is never a
		// CROSS/NATURAL join (the pending arm was already cleared above).
		//
		// Gate on FROM context: STRAIGHT_JOIN is NOT a PostgreSQL keyword, so
		// `straight_join` is a legal bare column. In a projection it would
		// otherwise arm joinPendingOn (which FROM does not clear), and the arm
		// would survive to a genuine `ON CONFLICT`'s `ON` — mis-read as a join
		// predicate (onWasJoin=true), suppressing the statement's real WHERE.
		if qb.ctx == ctxFrom {
			qb.joinPendingOn = true
		}
	case "USING":
		// A USING/NATURAL-style join consumes the pending join without an
		// `ON`, so a later `ON` is free to be the conflict clause.
		qb.joinPendingOn = false
	case "ON":
		// This `ON` belongs to a JOIN iff one is awaiting it. Recording
		// that (and clearing the pending state) lets the CONFLICT check
		// above distinguish a join predicate on a column named `conflict`
		// from the real conflict clause. onWasJoin is only ever read on the
		// token right after an `ON` (the check is guarded by prevKw=="ON"),
		// and every `ON` re-sets it, so it never goes stale.
		qb.onWasJoin = qb.joinPendingOn
		qb.joinPendingOn = false
	case "SELECT":
		qb.ctx = ctxProjection
	case "FROM":
		qb.ctx = ctxFrom
	case "WHERE":
		qb.ctx = ctxWhere
		if qb.q.WhereKwEnd < 0 && !qb.afterOnConflict {
			qb.q.WhereKwEnd = tok.End
		}
	case "GROUP":
		qb.ctx = ctxGroupBy
		qb.markTail(tok.Start)
	case "HAVING":
		qb.ctx = ctxHaving
		qb.markTail(tok.Start)
	case "ORDER":
		qb.ctx = ctxOrderBy
		qb.markTail(tok.Start)
	case "LIMIT", "OFFSET", "FETCH", "FOR":
		qb.ctx = ctxTail
		qb.markTail(tok.Start)
	case "WINDOW":
		// The WINDOW clause starts the statement tail (it follows the
		// WHERE slot), so a synthesized WHERE must land before it — the
		// policy layer's tailKeywords already treat it that way. WINDOW
		// is not a reserved word in every dialect, so gate on the
		// contexts where the clause can legally start (after the FROM
		// items or a WHERE/GROUP BY/HAVING clause); a bare column named
		// `window` in the projection or a tail clause must not mark the
		// tail. The context is deliberately left unchanged: nothing
		// downstream keys on a WINDOW context, and ORDER BY etc. after
		// it transition as usual.
		if qb.ctx == ctxFrom || qb.ctx == ctxWhere || qb.ctx == ctxGroupBy || qb.ctx == ctxHaving {
			qb.markTail(tok.Start)
		}
	case "UPDATE":
		qb.ctx = ctxUpdateTarget
	case "SET":
		if qb.ctx == ctxUpdateTarget {
			qb.ctx = ctxSet
		}
	case "INSERT":
		qb.ctx = ctxInsertTarget
		qb.isInsert = true
	case "VALUES":
		qb.ctx = ctxValues
	case "RETURNING":
		qb.ctx = ctxReturning
		qb.markTail(tok.Start)
	}
}

// markTail records where a synthesized WHERE clause would be inserted:
// the start of the first post-WHERE clause of a statement that has no
// WHERE of its own.
func (qb *queryBuilder) markTail(start int) {
	if qb.q.WhereKwEnd < 0 && qb.q.TailStart < 0 {
		qb.q.TailStart = start
	}
}

func (fs *fileScan) recordParam(q *QueryTemplate, name string, span diagnostics.Span, guards []GuardAtom, inCase, inFT bool) {
	if !snakeRe.MatchString(name) {
		fs.errorf(diagnostics.CodeBadIdentifier, span,
			"parameter name %q must be snake_case ([a-z][a-z0-9_]*)", name)
		return
	}
	p := q.Params[name]
	if p == nil {
		p = &Param{Name: name, GuardBit: -1}
		q.Params[name] = p
		q.ParamOrder = append(q.ParamOrder, name)
	}
	p.Occurrences = append(p.Occurrences, Occurrence{Span: span, Guards: guards, InChooseCase: inCase, InFilterTree: inFT})
}

// ---- construct handling ----------------------------------------------------

var constructVocab = map[string]bool{
	"if-present": true, "endif": true,
	"choose": true, "case": true, "default": true, "end": true,
	"when": true, "order-by": true, "key": true,
	"filter-tree": true, "predicate": true,
	"in": true,
}

// matchConstruct reports whether src[pos:] starts a template construct.
// Returns the construct name and the offset just past it. Where the
// dialect has variables of the form @name, a construct's word that goes
// on as such a name (`@end_date`, `@in1`, `@end.x`) is none: it is a
// variable, which the lexer profile reads.
func matchConstruct(profile dialect.LexerProfile, src []byte, pos int) (string, int) {
	i := pos + 1
	for i < len(src) && ((src[i] >= 'a' && src[i] <= 'z') || src[i] == '-') {
		i++
	}
	name := string(src[pos+1 : i])
	if !constructVocab[name] || i < len(src) && dialect.ContinuesAtVariable(profile, src[i]) {
		return "", pos
	}
	return name, i
}

func (fs *fileScan) handleConstruct(name string, pos, nameEnd int) int {
	if fs.qb == nil {
		if !fs.strayReported {
			fs.errorf(diagnostics.CodeMissingHeader, fs.span(pos, nameEnd),
				"construct before any query header")
			fs.strayReported = true
		}
		return nameEnd
	}
	if fs.qb.statementEnded {
		if !fs.qb.extraReported {
			fs.errorf(diagnostics.CodeMultipleStatements, fs.span(pos, nameEnd),
				"construct after the statement terminator")
			fs.qb.extraReported = true
		}
		return nameEnd
	}
	// A construct is part of the current query's body exactly like a
	// real SQL token, so it claims any buffered directives: the body
	// continues past them. Otherwise a directive placed before a
	// trailing construct (no `;`) stays pending until the next header
	// and lands on the FOLLOWING query — an opt-out scoping the wrong
	// query.
	fs.applyDirectives(fs.qb.q)
	fs.qb.label.Reset()
	fs.qb.afterDot = false
	switch name {
	case "if-present":
		return fs.parseIfPresent(pos, nameEnd)
	case "when":
		return fs.parseWhen(pos, nameEnd)
	case "choose":
		return fs.parseChoose(pos, nameEnd)
	case "order-by":
		// The construct replaces the statement-level ORDER BY clause,
		// so it bounds the WHERE slot like the literal keyword would.
		fs.qb.markTail(pos)
		return fs.parseOrderBy(pos, nameEnd)
	case "filter-tree":
		return fs.parseFilterTree(pos, nameEnd)
	case "in":
		return fs.parseIn(pos, nameEnd)
	default:
		fs.errorf(diagnostics.CodeConstructGrammar, fs.span(pos, nameEnd),
			"unmatched @%s", name)
		return nameEnd
	}
}

// lexAt returns the token at pos, treating lex errors as EOF after
// reporting them.
func (fs *fileScan) lexAt(pos int) dialect.Token {
	tok, err := fs.profile.NextToken(fs.src, pos)
	if err != nil {
		le := err.(*dialect.LexError)
		fs.errorf(diagnostics.CodeConstructGrammar, fs.span(le.Pos, le.Pos+1), "%s", le.Msg)
		return dialect.Token{Kind: dialect.KindEOF, Start: len(fs.src), End: len(fs.src)}
	}
	return tok
}

// skipTrivia advances past whitespace and comments.
func (fs *fileScan) skipTrivia(pos int) int {
	for {
		tok := fs.lexAt(pos)
		switch tok.Kind {
		case dialect.KindWhitespace, dialect.KindLineComment, dialect.KindBlockComment:
			pos = tok.End
		default:
			return pos
		}
	}
}

// parseArgList parses "(ident, ident, …)" starting at pos (which must
// point at '('). Returns the idents, their span, and the offset past
// ')'. ok=false means unrecoverable grammar error (already reported).
func (fs *fileScan) parseArgList(constructName string, markerStart, pos int) ([]string, int, bool) {
	if pos >= len(fs.src) || fs.src[pos] != '(' {
		fs.errorf(diagnostics.CodeConstructGrammar, fs.span(markerStart, pos),
			"@%s arguments must follow immediately: @%s(...)", constructName, constructName)
		return nil, pos, false
	}
	pos++ // consume '('
	var idents []string
	for {
		pos = fs.skipTrivia(pos)
		tok := fs.lexAt(pos)
		if tok.Kind != dialect.KindIdent {
			fs.errorf(diagnostics.CodeConstructGrammar, fs.span(tok.Start, tok.End),
				"@%s: expected an identifier", constructName)
			return nil, tok.End, false
		}
		if !snakeRe.MatchString(tok.Text) {
			fs.errorf(diagnostics.CodeBadIdentifier, fs.span(tok.Start, tok.End),
				"%q must be snake_case ([a-z][a-z0-9_]*)", tok.Text)
		}
		idents = append(idents, tok.Text)
		pos = fs.skipTrivia(tok.End)
		next := fs.lexAt(pos)
		switch next.Kind {
		case dialect.KindComma:
			pos = next.End
		case dialect.KindRParen:
			return idents, next.End, true
		default:
			fs.errorf(diagnostics.CodeConstructGrammar, fs.span(next.Start, next.End),
				"@%s: expected ',' or ')'", constructName)
			return nil, next.End, false
		}
	}
}

// consumeBody advances from pos to the next construct marker belonging
// to the *current* nesting level, collecting params along the way.
// terminators lists the construct names that end this body (e.g.
// {"endif"} or {"case","default","end"}). Nested @if-present/@choose
// are reported as SQLETCH012 and skipped with a marker stack.
// Returns (bodyEnd, terminatorName, posAtTerminatorStart).
func (fs *fileScan) consumeBody(pos int, terminators map[string]bool,
	q *QueryTemplate, guards []GuardAtom, inCase, inFT bool) (int, string) {

	var stack []string // expected closers of nested constructs
	for {
		if pos < len(fs.src) && fs.src[pos] == '@' {
			if name, nameEnd := matchConstruct(fs.profile, fs.src, pos); name != "" {
				switch name {
				case "if-present", "choose", "when":
					fs.emit(diagnostics.Errorf(diagnostics.CodeConstructNesting,
						fs.span(pos, nameEnd), "constructs do not nest (R5)").
						WithHint("use a multi-parameter guard: @if-present(a, b)"))
					if name == "if-present" {
						stack = append(stack, "endif")
					} else {
						stack = append(stack, "end")
					}
					pos = nameEnd
					continue
				case "endif", "end":
					if len(stack) > 0 {
						if stack[len(stack)-1] == name {
							stack = stack[:len(stack)-1]
						}
						pos = nameEnd
						continue
					}
					if terminators[name] {
						return pos, name
					}
					fs.errorf(diagnostics.CodeConstructGrammar, fs.span(pos, nameEnd), "unmatched @%s", name)
					pos = nameEnd
					continue
				case "order-by", "filter-tree":
					fs.emit(diagnostics.Errorf(diagnostics.CodeConstructNesting,
						fs.span(pos, nameEnd), "constructs do not nest (R5)"))
					stack = append(stack, "end")
					pos = nameEnd
					continue
				case "in":
					if len(stack) == 0 {
						fs.errorf(diagnostics.CodeConstructBadSlot, fs.span(pos, nameEnd),
							"@in inside guarded fragments is not supported yet; write the membership test directly (PostgreSQL: `= ANY(:param)`)")
					}
					pos = nameEnd
					continue
				case "case", "default", "key", "predicate":
					if len(stack) == 0 && terminators[name] {
						return pos, name
					}
					// Not a marker of this block: SQL text, and the
					// profile decides what its `@` is. SQLite reads
					// `@key` as a bind variable.
				}
			}
		}
		tok := fs.lexAt(pos)
		if tok.Kind == dialect.KindEOF {
			return pos, ""
		}
		if len(stack) == 0 {
			switch tok.Kind {
			case dialect.KindParamRef:
				fs.recordParam(q, tok.Text[1:], fs.span(tok.Start, tok.End), guards, inCase, inFT)
			case dialect.KindPositionalParam:
				fs.errorf(diagnostics.CodePositionalParam, fs.span(tok.Start, tok.End),
					"positional parameter %q is not allowed; use a named parameter (:name)", tok.Text)
			}
		}
		pos = tok.End
	}
}

func (fs *fileScan) parseIfPresent(pos, nameEnd int) int {
	args, afterArgs, ok := fs.parseArgList("if-present", pos, nameEnd)
	if !ok {
		return afterArgs
	}
	guards := make([]GuardAtom, 0, len(args))
	seen := map[string]bool{}
	for _, a := range args {
		if seen[a] {
			fs.errorf(diagnostics.CodeConstructGrammar, fs.span(pos, afterArgs),
				"@if-present: duplicate guard parameter %q", a)
			continue
		}
		seen[a] = true
		guards = append(guards, GuardAtom{Param: a})
	}
	return fs.finishGuardBlock(pos, afterArgs, guards, "if-present", "endif")
}

// parseWhen parses `@when(param op literal) … @end` into an IfPresent
// item carrying a single value atom — everything downstream (render,
// frags, rules, shapes) treats value and presence atoms uniformly.
func (fs *fileScan) parseWhen(pos, nameEnd int) int {
	bad := func(span diagnostics.Span, format string, args ...any) int {
		fs.errorf(diagnostics.CodeConstructGrammar, span, format, args...)
		return span.End
	}
	p := nameEnd
	if p >= len(fs.src) || fs.src[p] != '(' {
		return bad(fs.span(pos, p), "@when arguments must follow immediately: @when(param = literal)")
	}
	p = fs.skipTrivia(p + 1)
	ident := fs.lexAt(p)
	if ident.Kind != dialect.KindIdent {
		return bad(fs.span(ident.Start, ident.End), "@when: expected a parameter name")
	}
	if !snakeRe.MatchString(ident.Text) {
		fs.errorf(diagnostics.CodeBadIdentifier, fs.span(ident.Start, ident.End),
			"%q must be snake_case ([a-z][a-z0-9_]*)", ident.Text)
	}
	p = fs.skipTrivia(ident.End)
	op := fs.lexAt(p)
	if op.Kind != dialect.KindOperator || (op.Text != "=" && op.Text != "!=" && op.Text != "<>") {
		return bad(fs.span(op.Start, op.End), "@when: expected `=` or `!=`")
	}
	opText := op.Text
	if opText == "<>" {
		opText = "!="
	}
	p = fs.skipTrivia(op.End)
	lit := fs.lexAt(p)
	atom := GuardAtom{Param: ident.Text, Op: opText, RawValue: lit.Text}
	switch {
	case lit.Kind == dialect.KindString:
		if msg, hint := whenStringError(lit.Text); msg != "" {
			fs.emit(diagnostics.Errorf(
				diagnostics.CodeWhenStringLiteral, fs.span(lit.Start, lit.End), "%s", msg).
				WithHint("%s", hint))
			return fs.span(lit.Start, lit.End).End
		}
		atom.Kind = ValueString
		atom.Value = unquoteSQLString(lit.Text)
	case lit.Kind == dialect.KindNumber && !strings.ContainsAny(lit.Text, ".eE"):
		if msg, hint := whenIntError(lit.Text); msg != "" {
			fs.emit(diagnostics.Errorf(
				diagnostics.CodeWhenIntLiteral, fs.span(lit.Start, lit.End), "%s", msg).
				WithHint("%s", hint))
			return fs.span(lit.Start, lit.End).End
		}
		atom.Kind = ValueInt
		atom.Value = lit.Text
	case lit.Kind == dialect.KindIdent &&
		(dialect.ASCIILower(lit.Text) == "true" || dialect.ASCIILower(lit.Text) == "false"):
		atom.Kind = ValueBool
		atom.Value = dialect.ASCIILower(lit.Text)
		atom.RawValue = atom.Value
	default:
		return bad(fs.span(lit.Start, lit.End),
			"@when: the literal must be a string, integer, or boolean")
	}
	p = fs.skipTrivia(lit.End)
	rp := fs.lexAt(p)
	if rp.Kind != dialect.KindRParen {
		return bad(fs.span(rp.Start, rp.End), "@when: expected ')'")
	}
	fs.checkWhenKind(atom, fs.span(pos, rp.End))
	return fs.finishGuardBlock(pos, rp.End, []GuardAtom{atom}, "when", "end")
}

// checkWhenKind reports a @when condition whose literal is of another
// kind than the first condition on the same parameter in this query. The
// generated struct field has one Go type, taken from the literal, and a
// comparison with a literal of another kind does not compile.
func (fs *fileScan) checkWhenKind(atom GuardAtom, cond diagnostics.Span) {
	qb := fs.qb
	first, seen := qb.whenKinds[atom.Param]
	if !seen {
		if qb.whenKinds == nil {
			qb.whenKinds = map[string]ValueKind{}
		}
		qb.whenKinds[atom.Param] = atom.Kind
		return
	}
	if first == atom.Kind {
		return
	}
	fs.emit(diagnostics.Errorf(diagnostics.CodeWhenLiteralKinds, cond,
		"@when compares %q with %s literal here and with %s literal earlier in this query; all @when literals compared with one parameter must be of one kind (string, integer, or boolean), because the parameter has one Go type, taken from the literal",
		atom.Param, whenKindName(atom.Kind), whenKindName(first)).
		WithHint("write every @when literal for %q as %s literal, or compare a separate parameter with the %s literal",
			atom.Param, whenKindName(first), strings.TrimPrefix(strings.TrimPrefix(whenKindName(atom.Kind), "an "), "a ")))
}

// whenKindName names a @when literal kind with its article.
func whenKindName(k ValueKind) string {
	switch k {
	case ValueString:
		return "a string"
	case ValueInt:
		return "an integer"
	default:
		return "a boolean"
	}
}

// whenIntError validates a lexed `@when` integer literal, returning a
// diagnostic message and compliant-rewrite hint (both empty when the
// literal is fine). @when integers are non-negative decimal digit runs:
// the lexer splits off signs, and dots/exponents route to the float
// rejection above. Two shapes must be refused because codegen emits the
// literal verbatim into a Go comparison (goLiteral):
//   - a leading zero would be read as a Go OCTAL literal (010 == 8), so
//     the generated guard would silently match a different value than
//     the template names;
//   - a run past int64 parses here but fails to compile in the consumer
//     module.
func whenIntError(text string) (msg, hint string) {
	for i := 0; i < len(text); i++ {
		if text[i] < '0' || text[i] > '9' {
			return fmt.Sprintf("@when integer literal %q must be a plain decimal integer", text),
				"use decimal digits only — hex/octal/binary prefixes (0x, 0o, 0b) are not allowed"
		}
	}
	if len(text) > 1 && text[0] == '0' {
		trimmed := strings.TrimLeft(text, "0")
		if trimmed == "" {
			trimmed = "0"
		}
		return fmt.Sprintf("@when integer literal %q is ambiguous: a leading zero is read as an octal literal in the generated guard, not the decimal value written here", text),
			fmt.Sprintf("drop the leading zero: write %s", trimmed)
	}
	if _, err := strconv.ParseInt(text, 10, 64); err != nil {
		return fmt.Sprintf("@when integer literal %q does not fit a 64-bit signed integer", text),
			"use a value in the range [-9223372036854775808, 9223372036854775807]"
	}
	return "", ""
}

// whenStringError validates a lexed `@when` string literal, returning a
// diagnostic message and compliant-rewrite hint (both empty when the
// literal is fine). @when is documented as a plain string / integer /
// boolean literal, and only a plain single-quoted SQL string is
// decodable by unquoteSQLString below. Every other form the dialect
// lexers classify as KindString — Postgres E-strings (E'…') and
// dollar-quoted strings ($$…$$, $tag$…$tag$), MySQL double-quoted
// strings ("…") and backslash escapes ('a\'b'), and SQLite blob
// literals (x'…') — keeps its delimiters/escapes in the stored guard
// value. Codegen emits that value verbatim into a Go comparison
// (goLiteral), so the guarded fragment would compare against a value
// the runtime never produces and become permanently dead, with no
// other signal. Refuse it here rather than widen the decoder: the
// author must spell the intended value as a plain literal.
//
// "Plain" = leading char `'`, trailing char `'`, and a doubled
// single-quote the only escape inside (no backslash escapes, which are
// dialect-dependent).
func whenStringError(text string) (msg, hint string) {
	if isPlainSQLString(text) {
		return "", ""
	}
	return fmt.Sprintf("@when string literal %s must be a plain single-quoted SQL string: E-strings, dollar-quoted strings, double-quoted strings, blob literals, and backslash escapes keep their delimiters in the guard value, so the generated comparison never matches the runtime value and the guarded fragment is silently dead", text),
		"write a plain single-quoted literal — e.g. 'abc' — and double an embedded quote to escape it ('it''s')"
}

// isPlainSQLString reports whether text is a plain single-quoted SQL
// string literal: it opens and closes with `'` and the only special
// sequence inside is a doubled single-quote. Backslash escapes are rejected
// because their meaning is dialect-dependent (MySQL treats `\` as an
// escape, standard SQL does not) and unquoteSQLString does not honor
// them.
func isPlainSQLString(text string) bool {
	if len(text) < 2 || text[0] != '\'' || text[len(text)-1] != '\'' {
		return false
	}
	inner := text[1 : len(text)-1]
	for i := 0; i < len(inner); i++ {
		switch inner[i] {
		case '\\':
			return false
		case '\'':
			if i+1 >= len(inner) || inner[i+1] != '\'' {
				return false
			}
			i++ // consume the second quote of a doubled ''
		}
	}
	return true
}

// unquoteSQLString converts a lexed plain single-quoted SQL string
// literal ('a”b') to its Go value (a'b). The caller (parseWhen) has
// already rejected every non-plain KindString form via whenStringError,
// so this only ever sees a leading `'` and doubled-single-quote escaping.
func unquoteSQLString(text string) string {
	inner := text
	if len(inner) >= 2 && inner[0] == '\'' {
		inner = inner[1 : len(inner)-1]
	}
	return strings.ReplaceAll(inner, "''", "'")
}

// finishGuardBlock consumes the body and closing marker of a guarded
// block and classifies its slot — shared by @if-present and @when.
func (fs *fileScan) finishGuardBlock(pos, afterArgs int, guards []GuardAtom, markerName, terminator string) int {
	qb := fs.qb
	allowedDepth := 0
	if qb.ctx == ctxInsertColumns || qb.ctx == ctxInsertValueRow {
		allowedDepth = 1 // the INSERT list parens are sanctioned slots
	}
	if qb.depth != allowedDepth {
		fs.errorf(diagnostics.CodeConstructNested, fs.span(pos, afterArgs),
			"constructs may not appear inside parentheses, subqueries, or CTEs (R1); they belong at the statement's top level")
	}
	ctx := qb.ctx

	qb.flushSkeleton(fs, pos)

	bodyStart := afterArgs
	bodyEnd, term := fs.consumeBody(bodyStart, map[string]bool{terminator: true}, qb.q, guards, false, false)
	endPos := bodyEnd
	if term == "" {
		fs.errorf(diagnostics.CodeConstructGrammar, fs.span(pos, afterArgs),
			"unterminated @%s: missing @%s", markerName, terminator)
	} else {
		_, e := matchConstruct(fs.profile, fs.src, bodyEnd)
		endPos = e
	}

	body, bodyOff := trimEdges(fs.src, bodyStart, bodyEnd)
	item := &IfPresent{
		Guards:   guards,
		Body:     body,
		Span:     fs.span(pos, endPos),
		BodySpan: fs.span(bodyOff, bodyOff+len(body)),
	}

	switch ctx {
	case ctxWhere, ctxHaving:
		item.Slot = SlotWhereConjunct
		if ctx == ctxHaving {
			item.Slot = SlotHavingConjunct
		}
		stripped, off, hadAnd := fs.stripLeadingToken(body, bodyOff, isAndToken)
		if !hadAnd {
			fs.emit(diagnostics.Errorf(diagnostics.CodeConjunctNeedsAnd, item.BodySpan,
				"an optional conjunct must be written as `AND <predicate>`; sqletch owns the separator"))
		} else {
			item.Sep = SepAnd
			item.Body = stripped
			item.BodySpan = fs.span(off, off+len(stripped))
		}
	case ctxSet:
		item.Slot = SlotSetItem
		stripped, off, hadComma := fs.stripLeadingToken(body, bodyOff, isCommaToken)
		if !hadComma {
			fs.emit(diagnostics.Errorf(diagnostics.CodeConjunctNeedsAnd, item.BodySpan,
				"an optional SET item must be written as `, column = <expr>`; sqletch owns the separator"))
		} else {
			item.Sep = SepComma
			item.Body = stripped
			item.BodySpan = fs.span(off, off+len(stripped))
		}
	case ctxInsertColumns:
		item.Slot = SlotInsertColumn
		stripped, off, hadComma := fs.stripLeadingToken(body, bodyOff, isCommaToken)
		if !hadComma {
			fs.emit(diagnostics.Errorf(diagnostics.CodeConjunctNeedsAnd, item.BodySpan,
				"an optional INSERT column must be written as `, column_name`; sqletch owns the separator"))
		} else {
			item.Sep = SepComma
			item.Body = stripped
			item.BodySpan = fs.span(off, off+len(stripped))
		}
		if !fs.isSingleIdent(item.Body) {
			fs.errorf(diagnostics.CodeBadIdentifier, item.BodySpan,
				"an optional INSERT column item must be exactly one column name (got %q)", item.Body)
		}
		qb.q.InsertColGuards = append(qb.q.InsertColGuards,
			GuardedItem{Name: item.Body, Guards: guards, Span: item.BodySpan})
		qb.colGuardSeen = true
	case ctxInsertValueRow:
		item.Slot = SlotInsertValue
		stripped, off, hadComma := fs.stripLeadingToken(body, bodyOff, isCommaToken)
		if !hadComma {
			fs.emit(diagnostics.Errorf(diagnostics.CodeConjunctNeedsAnd, item.BodySpan,
				"an optional VALUES item must be written as `, <expr>`; sqletch owns the separator"))
		} else {
			item.Sep = SepComma
			item.Body = stripped
			item.BodySpan = fs.span(off, off+len(stripped))
		}
		row := len(qb.q.InsertValGuards) - 1
		if row >= 0 {
			qb.q.InsertValGuards[row] = append(qb.q.InsertValGuards[row],
				GuardedItem{Guards: guards, Span: item.BodySpan})
		}
		qb.rowGuardSeen = true
	case ctxFrom:
		item.Slot = SlotJoinItem
		item.Sep = SepNone
	default:
		fs.errorf(diagnostics.CodeConstructBadSlot, fs.span(pos, endPos),
			"@%s is not allowed in the %s position; allowed slots: WHERE/HAVING conjunct, SET item, INSERT column/value pair, FROM join item", markerName, ctx)
	}

	item.Body = fs.closeLineComment(item.Body)
	qb.q.Items = append(qb.q.Items, item)
	qb.skelStart = endPos
	return endPos
}

func (fs *fileScan) parseChoose(pos, nameEnd int) int {
	qb := fs.qb
	args, afterArgs, ok := fs.parseArgList("choose", pos, nameEnd)
	if !ok || len(args) != 1 {
		if ok {
			fs.errorf(diagnostics.CodeConstructGrammar, fs.span(pos, afterArgs),
				"@choose takes exactly one parameter")
		}
		return afterArgs
	}
	if qb.depth > 0 {
		fs.errorf(diagnostics.CodeConstructNested, fs.span(pos, afterArgs),
			"constructs may not appear inside parentheses, subqueries, or CTEs (R1); they belong at the statement's top level")
	}
	if qb.ctx == ctxNone {
		fs.errorf(diagnostics.CodeConstructBadSlot, fs.span(pos, afterArgs),
			"@choose is not allowed before the statement begins")
	}
	inProjection := qb.ctx == ctxProjection

	qb.flushSkeleton(fs, pos)

	item := &Choose{Param: args[0]}
	caseNames := map[string]bool{}
	p := afterArgs
	terminators := map[string]bool{"case": true, "default": true, "end": true}

	// leading trivia before the first @case
	lead := fs.skipTrivia(p)
	if lead < len(fs.src) && fs.src[lead] != '@' {
		fs.errorf(diagnostics.CodeChooseStructure, fs.span(lead, lead+1),
			"@choose: expected @case before any content")
	}

	endPos := p
	sawDefault := false
	for {
		bodyEnd, term := fs.consumeBody(p, terminators, qb.q, nil, true, false)
		if term == "" {
			fs.errorf(diagnostics.CodeConstructGrammar, fs.span(pos, nameEnd),
				"unterminated @choose: missing @end")
			endPos = bodyEnd
			break
		}
		_, markerEnd := matchConstruct(fs.profile, fs.src, bodyEnd)
		switch term {
		case "end":
			endPos = markerEnd
		case "case":
			if sawDefault {
				fs.errorf(diagnostics.CodeChooseStructure, fs.span(bodyEnd, markerEnd),
					"@default must be the last case of a @choose")
			}
			names, afterCase, ok := fs.parseArgList("case", bodyEnd, markerEnd)
			if !ok || len(names) != 1 {
				if ok {
					fs.errorf(diagnostics.CodeConstructGrammar, fs.span(bodyEnd, afterCase),
						"@case takes exactly one name")
				}
				p = afterCase
				continue
			}
			if caseNames[names[0]] {
				fs.errorf(diagnostics.CodeChooseStructure, fs.span(bodyEnd, afterCase),
					"@choose: duplicate case %q", names[0])
			}
			caseNames[names[0]] = true
			caseBodyEnd, _ := fs.peekBodyEnd(afterCase, terminators)
			body, bodyOff := trimEdges(fs.src, afterCase, caseBodyEnd)
			cs := ChooseCase{Name: names[0], Body: fs.closeLineComment(body), Span: fs.span(bodyOff, bodyOff+len(body))}
			item.Cases = append(item.Cases, cs)
			p = afterCase
			continue
		case "default":
			if sawDefault {
				fs.errorf(diagnostics.CodeChooseStructure, fs.span(bodyEnd, markerEnd),
					"@choose: duplicate @default")
			}
			sawDefault = true
			caseBodyEnd, _ := fs.peekBodyEnd(markerEnd, terminators)
			body, bodyOff := trimEdges(fs.src, markerEnd, caseBodyEnd)
			cs := ChooseCase{Body: fs.closeLineComment(body), Span: fs.span(bodyOff, bodyOff+len(body))}
			item.Default = &cs
			p = markerEnd
			continue
		}
		break
	}

	if len(item.Cases) == 0 {
		fs.errorf(diagnostics.CodeChooseStructure, fs.span(pos, endPos),
			"@choose needs at least one @case")
	}

	item.Span = fs.span(pos, endPos)
	fs.classifyChoose(item, inProjection)
	qb.q.Items = append(qb.q.Items, item)
	switch item.Slot {
	case SlotOrderBy:
		qb.ctx = ctxOrderBy
	case SlotGroupBy:
		qb.ctx = ctxGroupBy
	}
	if item.Slot == SlotOrderBy || item.Slot == SlotGroupBy {
		// The construct replaces the statement-level ORDER BY/GROUP BY
		// clause, so it bounds the WHERE slot like the literal keyword
		// would (same rule as @order-by): a synthesized WHERE must land
		// before the construct, not after it. Safe to mark after the
		// body is parsed — construct bodies never reach transition(),
		// so nothing inside them touches WhereKwEnd/TailStart.
		qb.markTail(pos)
	}
	qb.skelStart = endPos
	return endPos
}

// parseOrderBy parses `@order-by(param) @key(name) expr … [@default
// clause] @end`.
func (fs *fileScan) parseOrderBy(pos, nameEnd int) int {
	qb := fs.qb
	args, afterArgs, ok := fs.parseArgList("order-by", pos, nameEnd)
	if !ok || len(args) != 1 {
		if ok {
			fs.errorf(diagnostics.CodeConstructGrammar, fs.span(pos, afterArgs),
				"@order-by takes exactly one parameter")
		}
		return afterArgs
	}
	if qb.depth > 0 {
		fs.errorf(diagnostics.CodeConstructNested, fs.span(pos, afterArgs),
			"constructs may not appear inside parentheses, subqueries, or CTEs (R1); they belong at the statement's top level")
	}
	if qb.ctx == ctxProjection || qb.ctx == ctxNone {
		fs.errorf(diagnostics.CodeConstructBadSlot, fs.span(pos, afterArgs),
			"@order-by is not allowed in the %s position; it replaces the statement-level ORDER BY clause", qb.ctx)
	}

	qb.flushSkeleton(fs, pos)

	item := &OrderBy{Param: args[0]}
	keyNames := map[string]bool{}
	terminators := map[string]bool{"key": true, "default": true, "end": true}
	p := afterArgs

	lead := fs.skipTrivia(p)
	if lead < len(fs.src) && fs.src[lead] != '@' {
		fs.errorf(diagnostics.CodeChooseStructure, fs.span(lead, lead+1),
			"@order-by: expected @key before any content")
	}

	endPos := p
	sawDefault := false
	for {
		bodyEnd, term := fs.consumeBody(p, terminators, qb.q, nil, true, false)
		if term == "" {
			fs.errorf(diagnostics.CodeConstructGrammar, fs.span(pos, nameEnd),
				"unterminated @order-by: missing @end")
			endPos = bodyEnd
			break
		}
		_, markerEnd := matchConstruct(fs.profile, fs.src, bodyEnd)
		switch term {
		case "end":
			endPos = markerEnd
		case "key":
			if sawDefault {
				fs.errorf(diagnostics.CodeChooseStructure, fs.span(bodyEnd, markerEnd),
					"@default must be the last entry of an @order-by")
			}
			names, afterKey, ok := fs.parseArgList("key", bodyEnd, markerEnd)
			if !ok || len(names) != 1 {
				if ok {
					fs.errorf(diagnostics.CodeConstructGrammar, fs.span(bodyEnd, afterKey),
						"@key takes exactly one name")
				}
				p = afterKey
				continue
			}
			if keyNames[names[0]] {
				fs.errorf(diagnostics.CodeChooseStructure, fs.span(bodyEnd, afterKey),
					"@order-by: duplicate key %q", names[0])
			}
			keyNames[names[0]] = true
			keyBodyEnd, _ := fs.peekBodyEnd(afterKey, terminators)
			body, bodyOff := trimEdges(fs.src, afterKey, keyBodyEnd)
			if body == "" {
				fs.errorf(diagnostics.CodeChooseStructure, fs.span(afterKey, afterKey+1),
					"@key body must be a non-empty sort expression")
			}
			item.Keys = append(item.Keys, OrderKey{Name: names[0], Body: fs.closeLineComment(body),
				Span: fs.span(bodyOff, bodyOff+len(body))})
			p = afterKey
			continue
		case "default":
			if sawDefault {
				fs.errorf(diagnostics.CodeChooseStructure, fs.span(bodyEnd, markerEnd),
					"@order-by: duplicate @default")
			}
			sawDefault = true
			caseBodyEnd, _ := fs.peekBodyEnd(markerEnd, terminators)
			body, bodyOff := trimEdges(fs.src, markerEnd, caseBodyEnd)
			if body != "" && fs.clauseKeywordOf(body) != "ORDER" {
				fs.errorf(diagnostics.CodeChooseStructure, fs.span(bodyOff, bodyOff+len(body)),
					"the @order-by @default body must be a whole `ORDER BY …` clause (or empty)")
			}
			item.Default = &ChooseCase{Body: fs.closeLineComment(body), Span: fs.span(bodyOff, bodyOff+len(body))}
			p = markerEnd
			continue
		}
		break
	}

	if len(item.Keys) == 0 {
		fs.errorf(diagnostics.CodeChooseStructure, fs.span(pos, endPos),
			"@order-by needs at least one @key")
	}

	item.Span = fs.span(pos, endPos)
	qb.q.Items = append(qb.q.Items, item)
	qb.ctx = ctxOrderBy
	qb.skelStart = endPos
	return endPos
}

// parseFilterTree parses `@filter-tree[!](param) @predicate(name)
// expr … @end`. Restrictions: at most one block per query (v0.3), and
// a WHERE/HAVING conjunct position written directly after an
// unconditional `AND` (the tail side is checked in finalize).
func (fs *fileScan) parseFilterTree(pos, nameEnd int) int {
	qb := fs.qb
	required := false
	p := nameEnd
	if p < len(fs.src) && fs.src[p] == '!' {
		required = true
		p++
	}
	args, afterArgs, ok := fs.parseArgList("filter-tree", pos, p)
	if !ok || len(args) != 1 {
		if ok {
			fs.errorf(diagnostics.CodeConstructGrammar, fs.span(pos, afterArgs),
				"@filter-tree takes exactly one parameter")
		}
		return afterArgs
	}
	if qb.depth > 0 {
		fs.errorf(diagnostics.CodeConstructNested, fs.span(pos, afterArgs),
			"constructs may not appear inside parentheses, subqueries, or CTEs (R1); they belong at the statement's top level")
	}
	if qb.ctx != ctxWhere && qb.ctx != ctxHaving {
		fs.errorf(diagnostics.CodeConstructBadSlot, fs.span(pos, afterArgs),
			"@filter-tree is only allowed as a WHERE or HAVING conjunct (write it after `AND`)")
	} else if fs.lastSignificantToken(qb.skelStart, pos) != "AND" {
		// The empty tree renders TRUE, which is only sound when it
		// substitutes one whole AND-conjunct: under OR or NOT the
		// filter would silently vanish or change meaning.
		fs.emit(diagnostics.Errorf(diagnostics.CodeConjunctNeedsAnd,
			fs.span(pos, afterArgs),
			"@filter-tree must directly follow an unconditional `AND`; its empty tree renders TRUE, which must substitute one whole conjunct").
			WithHint("anchor the clause and give the construct its own conjunct: `WHERE TRUE` then `AND @filter-tree(...)`"))
	}
	for _, it := range qb.q.Items {
		if _, dup := it.(*FilterTree); dup {
			fs.errorf(diagnostics.CodeChooseStructure, fs.span(pos, afterArgs),
				"at most one @filter-tree per query (v0.3)")
			break
		}
	}

	qb.flushSkeleton(fs, pos)

	item := &FilterTree{Param: args[0], Required: required, Slot: SlotWhereConjunct}
	if qb.ctx == ctxHaving {
		item.Slot = SlotHavingConjunct
	}
	predNames := map[string]bool{}
	terminators := map[string]bool{"predicate": true, "end": true}
	p = afterArgs

	lead := fs.skipTrivia(p)
	if lead < len(fs.src) && fs.src[lead] != '@' {
		fs.errorf(diagnostics.CodeChooseStructure, fs.span(lead, lead+1),
			"@filter-tree: expected @predicate before any content")
	}

	endPos := p
	for {
		bodyEnd, term := fs.consumeBody(p, terminators, qb.q, nil, false, true)
		if term == "" {
			fs.errorf(diagnostics.CodeConstructGrammar, fs.span(pos, nameEnd),
				"unterminated @filter-tree: missing @end")
			endPos = bodyEnd
			break
		}
		_, markerEnd := matchConstruct(fs.profile, fs.src, bodyEnd)
		switch term {
		case "end":
			endPos = markerEnd
		case "predicate":
			names, afterPred, ok := fs.parseArgList("predicate", bodyEnd, markerEnd)
			if !ok || len(names) != 1 {
				if ok {
					fs.errorf(diagnostics.CodeConstructGrammar, fs.span(bodyEnd, afterPred),
						"@predicate takes exactly one name")
				}
				p = afterPred
				continue
			}
			if predNames[names[0]] {
				fs.errorf(diagnostics.CodeChooseStructure, fs.span(bodyEnd, afterPred),
					"@filter-tree: duplicate predicate %q", names[0])
			}
			predNames[names[0]] = true
			predBodyEnd, _ := fs.peekBodyEnd(afterPred, terminators)
			body, bodyOff := trimEdges(fs.src, afterPred, predBodyEnd)
			if body == "" {
				fs.errorf(diagnostics.CodeChooseStructure, fs.span(afterPred, afterPred+1),
					"@predicate body must be a non-empty boolean expression")
			}
			item.Predicates = append(item.Predicates, Predicate{
				Name: names[0], Body: fs.closeLineComment(body),
				Params: fs.distinctParams(body),
				Span:   fs.span(bodyOff, bodyOff+len(body)),
			})
			p = afterPred
			continue
		}
		break
	}

	if len(item.Predicates) == 0 {
		fs.errorf(diagnostics.CodeChooseStructure, fs.span(pos, endPos),
			"@filter-tree needs at least one @predicate")
	}

	item.Span = fs.span(pos, endPos)
	qb.q.Items = append(qb.q.Items, item)
	qb.skelStart = endPos
	return endPos
}

// parseIn parses the inline membership construct `@in(:param)`. On
// PostgreSQL it renders as a single static `= ANY($n)`; expanding
// dialects render per-arity IN lists.
func (fs *fileScan) parseIn(pos, nameEnd int) int {
	qb := fs.qb
	p := nameEnd
	if p >= len(fs.src) || fs.src[p] != '(' {
		fs.errorf(diagnostics.CodeConstructGrammar, fs.span(pos, p),
			"@in arguments must follow immediately: @in(:param)")
		return p
	}
	p = fs.skipTrivia(p + 1)
	tok := fs.lexAt(p)
	if tok.Kind != dialect.KindParamRef {
		fs.errorf(diagnostics.CodeConstructGrammar, fs.span(tok.Start, tok.End),
			"@in: expected a named parameter (:name)")
		return tok.End
	}
	name := tok.Text[1:]
	p = fs.skipTrivia(tok.End)
	rp := fs.lexAt(p)
	if rp.Kind != dialect.KindRParen {
		fs.errorf(diagnostics.CodeConstructGrammar, fs.span(rp.Start, rp.End),
			"@in: expected ')'")
		return rp.End
	}
	if qb.depth != 0 {
		fs.errorf(diagnostics.CodeConstructNested, fs.span(pos, rp.End),
			"@in may not appear inside parentheses or subqueries (v0.4)")
	}
	if qb.ctx != ctxWhere && qb.ctx != ctxHaving {
		fs.errorf(diagnostics.CodeConstructBadSlot, fs.span(pos, rp.End),
			"@in is allowed in WHERE/HAVING expressions (e.g. `u.status @in(:statuses)`)")
	}
	fs.recordParam(qb.q, name, fs.span(tok.Start, tok.End), nil, false, false)
	// Mark this occurrence as an @in list bind so R9 can forbid the same
	// parameter also appearing as a plain scalar (SQLETCH120).
	if p := qb.q.Params[name]; p != nil && len(p.Occurrences) > 0 {
		p.Occurrences[len(p.Occurrences)-1].InIn = true
	}

	qb.flushSkeleton(fs, pos)
	qb.q.Items = append(qb.q.Items, &InExpr{Param: name, Span: fs.span(pos, rp.End)})
	qb.skelStart = rp.End
	return rp.End
}

// distinctParams lists a body's :params in first-occurrence order —
// the predicate constructor's argument order.
func (fs *fileScan) distinctParams(body string) []string {
	src := []byte(body)
	var out []string
	seen := map[string]bool{}
	pos := 0
	for {
		tok, err := fs.profile.NextToken(src, pos)
		if err != nil || tok.Kind == dialect.KindEOF {
			return out
		}
		if tok.Kind == dialect.KindParamRef && !seen[tok.Text[1:]] {
			seen[tok.Text[1:]] = true
			out = append(out, tok.Text[1:])
		}
		pos = tok.End
	}
}

// classifyChoose determines the block's slot from its position and
// case bodies, and validates the cases against that slot:
//   - projection position: every body (incl. @default) is a non-empty
//     expression — an empty body would change the result shape (R2)
//   - clause position: bodies are whole ORDER BY / GROUP BY clauses,
//     all agreeing on the same clause keyword; only @default may be
//     empty (the clause is omissible, R6)
func (fs *fileScan) classifyChoose(item *Choose, inProjection bool) {
	if inProjection {
		item.Slot = SlotProjExpr
		check := func(body string, span diagnostics.Span) {
			if body == "" {
				fs.errorf(diagnostics.CodeChooseStructure, span,
					"in a projection slot every case (including @default) must be a non-empty expression; an empty case would change the result shape (R2)")
			}
		}
		for _, cs := range item.Cases {
			check(cs.Body, cs.Span)
		}
		if item.Default != nil {
			check(item.Default.Body, item.Default.Span)
		}
		return
	}

	kw := ""
	for _, cs := range item.Cases {
		k := fs.clauseKeywordOf(cs.Body)
		if k == "" {
			fs.errorf(diagnostics.CodeChooseStructure, cs.Span,
				"every @case body must start with `ORDER BY` or `GROUP BY` in this position")
			return
		}
		if kw == "" {
			kw = k
		} else if kw != k {
			fs.errorf(diagnostics.CodeChooseStructure, cs.Span,
				"all cases of one @choose must target the same clause (mixing %s and %s)", kw, k)
			return
		}
	}
	if item.Default != nil && item.Default.Body != "" {
		if k := fs.clauseKeywordOf(item.Default.Body); k != kw {
			fs.errorf(diagnostics.CodeChooseStructure, item.Default.Span,
				"the @default body must start with `%s BY` like the other cases", kw)
			return
		}
	}
	switch kw {
	case "ORDER":
		item.Slot = SlotOrderBy
	case "GROUP":
		item.Slot = SlotGroupBy
	}
}

// clauseKeywordOf returns "ORDER" or "GROUP" when the body starts with
// that clause ("" otherwise).
func (fs *fileScan) clauseKeywordOf(body string) string {
	b := []byte(body)
	t1 := fs.firstTokenOf(b)
	if t1 == nil || t1.Kind != dialect.KindIdent {
		return ""
	}
	kw := dialect.ASCIIUpper(t1.Text)
	if kw != "ORDER" && kw != "GROUP" {
		return ""
	}
	t2 := fs.firstTokenOf(b[t1.End:])
	if t2 == nil || t2.Kind != dialect.KindIdent || dialect.ASCIIUpper(t2.Text) != "BY" {
		return ""
	}
	return kw
}

// peekBodyEnd finds where the body starting at pos ends (next
// terminator at level 0) without recording params (consumeBody already
// recorded them when the enclosing loop passed over this region — the
// choose parser walks bodies twice: once to find structure, once here
// for the text span). To avoid double param recording, this variant
// records nothing.
func (fs *fileScan) peekBodyEnd(pos int, terminators map[string]bool) (int, string) {
	var stack []string
	for {
		if pos < len(fs.src) && fs.src[pos] == '@' {
			if name, nameEnd := matchConstruct(fs.profile, fs.src, pos); name != "" {
				switch name {
				case "if-present":
					stack = append(stack, "endif")
					pos = nameEnd
					continue
				case "choose", "when", "order-by", "filter-tree":
					stack = append(stack, "end")
					pos = nameEnd
					continue
				case "endif":
					if len(stack) > 0 && stack[len(stack)-1] == "endif" {
						stack = stack[:len(stack)-1]
					}
					pos = nameEnd
					continue
				case "end":
					if len(stack) > 0 {
						if stack[len(stack)-1] == "end" {
							stack = stack[:len(stack)-1]
						}
						pos = nameEnd
						continue
					}
					if terminators[name] {
						return pos, name
					}
					pos = nameEnd
					continue
				case "case", "default", "key", "predicate":
					if len(stack) == 0 && terminators[name] {
						return pos, name
					}
					// lexed as SQL, as in consumeBody
				case "in":
					pos = nameEnd
					continue
				}
			}
		}
		tok := fs.lexAt(pos)
		if tok.Kind == dialect.KindEOF {
			return pos, ""
		}
		pos = tok.End
	}
}

// firstTokenOf returns the first non-trivia token of b, or nil.
func (fs *fileScan) firstTokenOf(b []byte) *dialect.Token {
	pos := 0
	for {
		tok, err := fs.profile.NextToken(b, pos)
		if err != nil || tok.Kind == dialect.KindEOF {
			return nil
		}
		switch tok.Kind {
		case dialect.KindWhitespace, dialect.KindLineComment, dialect.KindBlockComment:
			pos = tok.End
		default:
			return &tok
		}
	}
}

// isSingleIdent reports whether body lexes to exactly one (possibly
// quoted) identifier.
func (fs *fileScan) isSingleIdent(body string) bool {
	b := []byte(body)
	t := fs.firstTokenOf(b)
	if t == nil || (t.Kind != dialect.KindIdent && t.Kind != dialect.KindQuotedIdent) {
		return false
	}
	return fs.firstTokenOf(b[t.End:]) == nil
}

func isAndToken(t *dialect.Token) bool {
	return t.Kind == dialect.KindIdent && dialect.ASCIIUpper(t.Text) == "AND"
}

func isCommaToken(t *dialect.Token) bool { return t.Kind == dialect.KindComma }

// stripLeadingToken removes the composer-owned separator token from a
// body (which starts at absolute offset bodyOff). Returns the stripped
// body, its new absolute offset, and whether the separator was present.
func (fs *fileScan) stripLeadingToken(body string, bodyOff int, match func(*dialect.Token) bool) (string, int, bool) {
	b := []byte(body)
	t := fs.firstTokenOf(b)
	if t == nil || !match(t) {
		return body, bodyOff, false
	}
	rest := body[t.End:]
	trimmed := strings.TrimLeft(rest, " \t\r\n")
	off := bodyOff + t.End + (len(rest) - len(trimmed))
	return strings.TrimRight(trimmed, " \t\r\n"), off, true
}

func (qb *queryBuilder) flushSkeleton(fs *fileScan, upTo int) {
	if qb.skelStart >= 0 && qb.skelStart < upTo {
		qb.q.Items = append(qb.q.Items, &Skeleton{
			Text: string(fs.src[qb.skelStart:upTo]),
			Span: fs.span(qb.skelStart, upTo),
		})
	}
	qb.skelStart = -1
}

// closeLineComment ends a line comment that closes body
// (dialect.CloseLineComment). Trimming a body removes the newline that
// ends such a comment, and the text composed directly after a body (a
// list separator, ` DESC`, a closing parenthesis, the skeleton text on
// the terminator's line) would then belong to the comment. BodySpan keeps
// naming the trimmed text; the newline stands at the offset just past it.
func (fs *fileScan) closeLineComment(body string) string {
	return dialect.CloseLineComment(fs.profile, body)
}

// trimEdges trims whitespace-only edges of src[start:end], returning
// the trimmed text and its absolute start offset.
func trimEdges(src []byte, start, end int) (string, int) {
	for start < end && isTrimByte(src[start]) {
		start++
	}
	for end > start && isTrimByte(src[end-1]) {
		end--
	}
	return string(src[start:end]), start
}

func isTrimByte(c byte) bool { return c == ' ' || c == '\t' || c == '\n' || c == '\r' }

func (fs *fileScan) finalize(file *QueryFile, upTo int) {
	qb := fs.qb
	if qb == nil {
		return
	}
	qb.flushSkeleton(fs, upTo)
	fs.checkFilterTreeTail(qb.q)
	fs.checkJoinFront(qb.q)
	fs.checkGuardTail(qb.q)
	fs.checkParamBoundaries(qb.q)
	fs.checkCoupledChoose(qb.q)
	fs.checkSortTail(qb.q)
	encodable := fs.checkEncodingLimits(qb.q)
	if fs.assignGuardBits(qb.q) && encodable {
		// Its time grows faster than the numbers that the limits bound.
		fs.checkConstructBoundaries(qb.q)
	}
	file.Queries = append(file.Queries, qb.q)
	fs.qb = nil
}

// lastSignificantToken returns the last non-trivia token of the source
// range [from, to) — identifiers uppercased, other tokens verbatim —
// or "" when the range holds none.
func (fs *fileScan) lastSignificantToken(from, to int) string {
	if from < 0 || to > len(fs.src) || from >= to {
		return ""
	}
	src := fs.src[from:to]
	last := ""
	pos := 0
	for {
		tok, err := fs.profile.NextToken(src, pos)
		if err != nil || tok.Kind == dialect.KindEOF {
			return last
		}
		switch tok.Kind {
		case dialect.KindWhitespace, dialect.KindLineComment, dialect.KindBlockComment:
		case dialect.KindIdent:
			last = dialect.ASCIIUpper(tok.Text)
		default:
			last = tok.Text
		}
		pos = tok.End
	}
}

// conjunctTailTokens are the tokens allowed to follow a WHERE/HAVING
// conjunct construct (@filter-tree, or a guarded conjunct): the next
// conjunct's AND, a keyword that starts the next clause, or the end of
// the statement. None of them is an operator in any dialect, so after a
// complete conjunct none can continue its expression, reserved or not.
// Anything else would splice the construct into a larger expression: a
// guarded conjunct's last operand would regroup with the text after it,
// and the empty tree's TRUE rendering would no longer substitute one
// whole conjunct (R1).
var conjunctTailTokens = map[string]bool{
	"AND": true, "GROUP": true, "HAVING": true, "WINDOW": true,
	"ORDER": true, "LIMIT": true, "OFFSET": true, "FETCH": true,
	"FOR": true, "UNION": true, "INTERSECT": true, "EXCEPT": true,
	"RETURNING": true, ";": true,
	// INSERT … SELECT … WHERE … ON CONFLICT / ON DUPLICATE KEY, and
	// MySQL's LOCK IN SHARE MODE.
	"ON": true, "LOCK": true,
}

// joinTailJoinKeywords start the next join after a guarded join item.
// The value says the word can never be a bare table alias in any
// supported dialect; FULL (MySQL) and STRAIGHT_JOIN (PostgreSQL,
// SQLite) can.
var joinTailJoinKeywords = map[string]bool{
	"JOIN": true, "INNER": true, "LEFT": true, "RIGHT": true,
	"CROSS": true, "NATURAL": true,
	"FULL": false, "STRAIGHT_JOIN": false,
}

// joinTailClauseKeywords start the clause after the FROM items.
var joinTailClauseKeywords = map[string]bool{
	"WHERE": true, "GROUP": true, "HAVING": true, "WINDOW": true,
	"ORDER": true, "LIMIT": true, "OFFSET": true, "FETCH": true,
	"FOR": true, "UNION": true, "INTERSECT": true, "EXCEPT": true,
	"RETURNING": true,
}

// setTailTokens follow a guarded SET item: the next item's comma or the
// clause after the SET list.
var setTailTokens = map[string]bool{
	",": true, "WHERE": true, "FROM": true, "RETURNING": true,
	"ORDER": true, "LIMIT": true, ";": true,
}

// insertTailTokens follow a guarded INSERT column or VALUES item. The
// list's closing paren is the only legal one; a comma is accepted here
// because the unconditional item it introduces is R7's to report.
var insertTailTokens = map[string]bool{")": true, ",": true}

// tailAfter returns the first significant token that follows
// q.Items[i] in the rendered statement: a skeleton token (identifiers
// ASCII-uppercased), "@in" for an inline @in construct, or "" at the
// end of the statement and before a construct that emits a complete
// clause item of its own (a guarded fragment starts with its separator
// or join keyword, @choose/@order-by with a clause keyword).
//
// A @choose or @order-by that can emit nothing (an empty @default, an
// @order-by without one) is looked past: in the shapes where it is
// empty, the text behind it follows q.Items[i] directly. Guarded
// fragments and @filter-tree are not, as each has a tail check of its
// own that refuses the same text.
func (fs *fileScan) tailAfter(q *QueryTemplate, i int) string {
	for j := i + 1; j < len(q.Items); j++ {
		switch v := q.Items[j].(type) {
		case *Skeleton:
			if first := fs.firstSignificantToken(v.Text); first != "" {
				return first
			}
		case *InExpr:
			return "@in"
		case *Choose:
			if v.Default == nil || v.Default.Body != "" {
				return ""
			}
		case *OrderBy:
			if v.Default != nil && v.Default.Body != "" {
				return ""
			}
		default:
			return ""
		}
	}
	return ""
}

// checkFilterTreeTail enforces the closing half of the conjunct-anchor
// discipline (the opening half — the preceding unconditional `AND` —
// is checked at parse time in parseFilterTree).
func (fs *fileScan) checkFilterTreeTail(q *QueryTemplate) {
	for i, it := range q.Items {
		ft, ok := it.(*FilterTree)
		if !ok {
			continue
		}
		first := fs.tailAfter(q, i)
		if first == "" || conjunctTailTokens[first] {
			continue
		}
		fs.emit(diagnostics.Errorf(diagnostics.CodeConjunctNeedsAnd, ft.Span,
			"@filter-tree must end its conjunct but is followed by %q; its empty tree renders TRUE, which must substitute one whole conjunct", first).
			WithHint("continue with `AND`, a clause keyword, or `;` after @end"))
	}
}

// joinFrontWords are the words that leave a FROM item unfinished and
// still let a join keyword follow: a join type without its JOIN, and the
// AS in front of an alias (`AS left`). RIGHT and FULL joins are never
// optional (SQLETCH101), and FULL is an alias on MySQL.
var joinFrontWords = map[string]bool{
	"INNER": true, "LEFT": true, "RIGHT": true, "CROSS": true,
	"NATURAL": true, "OUTER": true, "AS": true,
}

// indexHintWords start an index hint (MySQL USE/FORCE/IGNORE INDEX,
// SQLite INDEXED BY/NOT INDEXED). Where the dialect reads the word as an
// alias instead, the join probe refuses the body.
var indexHintWords = map[string]bool{
	"USE": true, "FORCE": true, "IGNORE": true, "INDEXED": true, "NOT": true,
}

// checkJoinFront enforces the opening half of the anchoring of a guarded
// join, which has no separator to lift: the marker stands between two
// FROM items. The text in front of it must not end in a word that the
// next join completes (`a LEFT @if-present(x) JOIN b … @endif JOIN c …`
// makes c the nullable side when the guard is off), and the body must
// start with its own join keyword, because anything in front of that
// keyword (an alias, call arguments, TABLESAMPLE) belongs to the relation
// before the marker. An index hint does too, but it changes only the plan.
func (fs *fileScan) checkJoinFront(q *QueryTemplate) {
	for i, it := range q.Items {
		g, ok := it.(*IfPresent)
		if !ok || g.Slot != SlotJoinItem {
			continue
		}
		if word := fs.openJoinWord(q, i); word != "" {
			hint := fmt.Sprintf("move %s inside the block: `@if-present(…) LEFT JOIN … @endif`", word)
			if !joinFrontWords[dialect.ASCIIUpper(word)] {
				hint = fmt.Sprintf("complete the text behind %s before the block", word)
			}
			fs.emit(diagnostics.Errorf(diagnostics.CodeConjunctNeedsAnd, g.Span,
				"an optional join must start at its join keyword but is preceded by %q; that word would attach to the fragment when its guard is on and to the text behind it when the guard is off (R1)", word).
				WithHint("%s", hint))
			continue
		}
		first := fs.firstSignificantToken(g.Body)
		_, isJoin := joinTailJoinKeywords[first]
		if first == "" || first == "," || isJoin || indexHintWords[first] {
			continue
		}
		fs.emit(diagnostics.Errorf(diagnostics.CodeConjunctNeedsAnd, g.BodySpan,
			"an optional join must start with its join keyword but starts with %q; that text belongs to the relation before the block, which would be another one when the guard is off (R1)", first).
			WithHint("start the block with `JOIN`, `INNER JOIN` or `LEFT JOIN`, and move the text in front of it before the block"))
	}
}

// openJoinWord returns the text in which the skeleton directly in front of
// q.Items[i] ends and that waits for more, or "": a joinFrontWords entry
// that is no name, or a token that a name or an operand has to follow.
func (fs *fileScan) openJoinWord(q *QueryTemplate, i int) string {
	if i == 0 {
		return ""
	}
	front, ok := q.Items[i-1].(*Skeleton)
	if !ok {
		return "" // another block: the text in front of it is judged there
	}
	toks := fs.significantTokens(front.Text)
	last := len(toks) - 1
	if last < 0 {
		return ""
	}
	word := wordOf(toks[last])
	if joinFrontWords[word] && !nameAt(toks, last) {
		return word
	}
	if needsName(toks, last) || indexedBy(toks, last) {
		return toks[last].Text
	}
	return ""
}

// significantTokens returns the tokens of text without space and comments,
// up to the first one that does not lex.
func (fs *fileScan) significantTokens(text string) []dialect.Token {
	var out []dialect.Token
	src := []byte(text)
	for pos := 0; ; {
		tok, err := fs.profile.NextToken(src, pos)
		if err != nil || tok.Kind == dialect.KindEOF {
			return out
		}
		pos = tok.End
		switch tok.Kind {
		case dialect.KindWhitespace, dialect.KindLineComment, dialect.KindBlockComment:
		default:
			out = append(out, tok)
		}
	}
}

// wordOf returns an unquoted word in upper case, "" for any other token.
func wordOf(tok dialect.Token) string {
	if tok.Kind != dialect.KindIdent {
		return ""
	}
	return dialect.ASCIIUpper(tok.Text)
}

// nameAt reports whether toks[i] can only be a name, whatever keyword it
// is spelled like, because the token in front of it needs one: `public.as`,
// `AS left`, and on SQLite, whose join words are names, `INDEXED BY left`
// or `= left`.
func nameAt(toks []dialect.Token, i int) bool {
	return i > 0 && needsName(toks, i-1)
}

// needsName reports whether a name or an operand has to follow toks[i], so
// that no join can start there. The words are the ones every dialect
// reserves, which are names only behind a dot (`public.as`) or an `@`
// (MySQL: `@as`), and the operators of SQLite that it takes as names too
// (operatorAt). Another word can be a name itself, which ends an operand.
func needsName(toks []dialect.Token, i int) bool {
	switch word := wordOf(toks[i]); word {
	case "":
	case "AS", "FROM", "JOIN", "ON", "AND", "OR", "NOT", "IS", "IN", "COLLATE":
		return i == 0 || toks[i-1].Text != "." && toks[i-1].Text != "@"
	case "BY":
		// Behind ONLY it can be PostgreSQL's relation `indexed` with the
		// alias `by`, where no name has to follow.
		return indexedBy(toks, i) && !onlyKeyword(toks, i-2)
	case "LIKE", "GLOB", "REGEXP", "MATCH", "ESCAPE":
		return operatorAt(toks, i)
	default:
		return false
	}
	switch toks[i].Kind {
	case dialect.KindCast, dialect.KindLParen, dialect.KindComma:
		return true
	case dialect.KindOperator:
		return toks[i].Text != "*" || !behindRelation(toks[:i])
	}
	return toks[i].Text == "." || toks[i].Text == "@"
}

// indexedBy reports whether toks[i] is the BY of an INDEXED BY, which
// follows a relation (SQLite). Where a name is due, `indexed` is
// PostgreSQL's relation of that name, with the alias `by`.
func indexedBy(toks []dialect.Token, i int) bool {
	return i > 1 && wordOf(toks[i]) == "BY" && wordOf(toks[i-1]) == "INDEXED" && !nameAt(toks, i-1)
}

// onlyKeyword reports whether toks[i] can be PostgreSQL's ONLY, which
// starts a FROM item. Anywhere else `only` is a name (SQLite).
func onlyKeyword(toks []dialect.Token, i int) bool {
	if i == 0 || wordOf(toks[i]) != "ONLY" {
		return false
	}
	if toks[i-1].Kind == dialect.KindComma {
		return true
	}
	word := wordOf(toks[i-1])
	return word == "FROM" || word == "JOIN"
}

// operatorAt reports whether toks[i], a word that SQLite takes as an
// operator and as a name, is the operator: an operand ends in front of it
// or of its NOT. Behind a relation the word is an alias.
func operatorAt(toks []dialect.Token, i int) bool {
	end := i
	if i > 0 && wordOf(toks[i-1]) == "NOT" && (i == 1 || toks[i-2].Text != ".") {
		end--
	}
	return end > 0 && !needsName(toks, end-1) && !behindRelation(toks[:i])
}

// behindRelation reports whether toks ends in a relation name and not in
// an ON expression: a `*` there is PostgreSQL's `FROM t *`, no product.
func behindRelation(toks []dialect.Token) bool {
	depth := 0
	for i := len(toks) - 1; i >= 0; i-- {
		switch toks[i].Kind {
		case dialect.KindRParen:
			depth++
		case dialect.KindLParen:
			depth = max(0, depth-1)
		case dialect.KindComma:
			if depth == 0 {
				return true // an ON expression has none outside parentheses
			}
		}
		if depth > 0 {
			continue
		}
		switch wordOf(toks[i]) {
		case "ON":
			return false
		case "FROM", "JOIN":
			return i == 0 || wordOf(toks[i-1]) != "DISTINCT" // IS DISTINCT FROM
		}
	}
	return false
}

// checkGuardTail enforces the closing half of the separator discipline
// for guarded fragments (the opening half — the lifted `AND` / comma —
// is checked in finishGuardBlock). A fragment must be one complete node
// of its slot in EVERY shape (R1), so the skeleton token after its end
// marker must be one that cannot extend the fragment's last node:
// otherwise `AND b = :x @endif IS NOT TRUE` applies the tail to the
// fragment when the guard is on and to the conjunct before it when the
// guard is off, and both shapes are valid SQL.
func (fs *fileScan) checkGuardTail(q *QueryTemplate) {
	for i, it := range q.Items {
		g, ok := it.(*IfPresent)
		if !ok {
			continue
		}
		first := fs.tailAfter(q, i)
		if first == "" {
			continue
		}
		var what, hint string
		switch g.Slot {
		case SlotWhereConjunct, SlotHavingConjunct:
			if conjunctTailTokens[first] {
				continue
			}
			what = "an optional conjunct must end its conjunct"
			hint = "continue with `AND`, a clause keyword, or `;` after the end marker; move the rest of the expression into the conjunct it belongs to"
		case SlotJoinItem:
			if fs.joinTailOK(g, first) {
				continue
			}
			what = "an optional join must end its join item"
			hint = "continue with the next join, `,`, a clause keyword, or `;` after the end marker; an `ON` condition belongs inside the block, a filter on other relations in WHERE"
		case SlotSetItem:
			if setTailTokens[first] {
				continue
			}
			what = "an optional SET item must end its assignment"
			hint = "continue with `,`, a clause keyword, or `;` after the end marker"
		case SlotInsertColumn, SlotInsertValue:
			if insertTailTokens[first] {
				continue
			}
			what = "an optional INSERT item must end its list item"
			hint = "close the list with `)` after the end marker"
		default:
			continue // not in a slot: already SQLETCH007
		}
		fs.emit(diagnostics.Errorf(diagnostics.CodeConjunctNeedsAnd, g.Span,
			"%s but is followed by %q; the text after the end marker would attach to the fragment when its guard is on and to the item before it when the guard is off (R1)", what, first).
			WithHint("%s", hint))
	}
}

// checkCoupledChoose holds the @choose blocks of one parameter to the same
// cases in the same order, and to a @default in all of them or in none:
// one value selects the case of every block.
func (fs *fileScan) checkCoupledChoose(q *QueryTemplate) {
	// at names the i-th alternative of c, "nothing" past the last one.
	at := func(c *Choose, i int) string {
		switch {
		case i < len(c.Cases):
			return "@case(" + c.Cases[i].Name + ")"
		case i == len(c.Cases) && c.Default != nil:
			return "@default"
		}
		return "nothing"
	}
	first := map[string]*Choose{}
	for _, it := range q.Items {
		c, ok := it.(*Choose)
		if !ok {
			continue
		}
		f, known := first[c.Param]
		if !known {
			first[c.Param] = c
			continue
		}
		for i := 0; ; i++ {
			want, got := at(f, i), at(c, i)
			if want != got {
				fs.emit(diagnostics.Errorf(diagnostics.CodeChooseStructure, c.Span,
					"alternative %d of this @choose(%s) is %s, but %s in the first block; one parameter selects the same case in every block, so the blocks must declare the same cases in the same order",
					i+1, c.Param, got, want).
					WithHint("declare the same cases in both blocks, or use another parameter name if they are chosen independently"))
				break
			}
			if want == "nothing" {
				break
			}
		}
	}
}

// checkSortTail anchors the end of an @order-by, and of a whole-clause
// @choose whose @default is empty: both have a shape in which they emit
// nothing. The text behind one must start a clause of its own. Anything
// else continues the last sort key or group item in some shapes and the
// clause in front of the construct in the others (`WHERE p @order-by …
// @end OR q`). An @order-by with a @default is no exception: a key can
// carry its own DESC, which nothing may follow.
func (fs *fileScan) checkSortTail(q *QueryTemplate) {
	for i, it := range q.Items {
		var what string
		var span diagnostics.Span
		switch v := it.(type) {
		case *OrderBy:
			what, span = "@order-by", v.Span
		case *Choose:
			if v.Slot != SlotOrderBy && v.Slot != SlotGroupBy || v.Default == nil || v.Default.Body != "" {
				continue
			}
			what, span = "a @choose with an empty @default", v.Span
		default:
			continue
		}
		first := fs.tailAfter(q, i)
		if first == "" || first != "AND" && conjunctTailTokens[first] {
			continue
		}
		fs.emit(diagnostics.Errorf(diagnostics.CodeConjunctNeedsAnd, span,
			"%s must end its clause but is followed by %q; the text after @end would attach to the clause in front of the construct when it emits nothing (R1)", what, first).
			WithHint("continue with a clause keyword or `;` after @end, and move the rest into the sort key or clause it belongs to"))
	}
}

// joinTailOK reports whether first may follow the guarded join item g.
// A join item can end in a relation name (`CROSS JOIN v`), and a word
// the dialect does not reserve would then be read as that relation's
// alias — and as the previous relation's when the guard is off. Such a
// word is accepted only after a join qualification, which no
// identifier can follow. A comma ends the FROM item in every dialect
// (it binds looser than a join, or as a join of its own on SQLite), so
// it extends neither a qualification nor a relation name
// (checkJoinTailComma pins that on the engines).
func (fs *fileScan) joinTailOK(g *IfPresent, first string) bool {
	if first == ";" || first == "," {
		return true
	}
	neverAlias, isJoin := joinTailJoinKeywords[first]
	if !isJoin && !joinTailClauseKeywords[first] {
		return false
	}
	if neverAlias || first == "WHERE" || dialect.ClauseKeywordIsReserved(fs.profile, first) {
		return true
	}
	return fs.hasJoinQualification(g.Body)
}

// hasJoinQualification reports whether body holds an ON or USING at
// paren depth 0 (both are reserved in every supported dialect).
func (fs *fileScan) hasJoinQualification(body string) bool {
	src := []byte(body)
	depth := 0
	pos := 0
	for {
		tok, err := fs.profile.NextToken(src, pos)
		if err != nil || tok.Kind == dialect.KindEOF {
			return false
		}
		switch tok.Kind {
		case dialect.KindLParen:
			depth++
		case dialect.KindRParen:
			depth--
		case dialect.KindIdent:
			if up := dialect.ASCIIUpper(tok.Text); depth == 0 && (up == "ON" || up == "USING") {
				return true
			}
		}
		pos = tok.End
	}
}

// firstSignificantToken returns the first non-trivia token of text
// (identifiers uppercased), or "" when there is none.
func (fs *fileScan) firstSignificantToken(text string) string {
	src := []byte(text)
	pos := 0
	for {
		tok, err := fs.profile.NextToken(src, pos)
		if err != nil || tok.Kind == dialect.KindEOF {
			return ""
		}
		switch tok.Kind {
		case dialect.KindWhitespace, dialect.KindLineComment, dialect.KindBlockComment:
			pos = tok.End
			continue
		case dialect.KindIdent:
			return dialect.ASCIIUpper(tok.Text)
		default:
			return tok.Text
		}
	}
}

// checkEncodingLimits rejects a query the compiler's fixed-width
// encodings cannot represent: the shape key's selection space, and the
// bind plan's parameter index. Unlike the guard limit these cannot be
// folded into assignGuardBits — the construct dimensions are per block,
// and a query may carry several blocks, each of which should be
// reported. It reports whether q is within them.
func (fs *fileScan) checkEncodingLimits(q *QueryTemplate) bool {
	ok := true
	if n := len(q.ParamOrder); n > MaxParams {
		ok = false
		fs.errorf(diagnostics.CodeTooManyParams, q.HeaderSpan,
			"query %s declares %d parameters; at most %d are supported",
			q.Name, n, MaxParams)
	}
	for _, it := range q.Items {
		switch v := it.(type) {
		case *OrderBy:
			if n := len(v.Keys); n > MaxOrderKeys {
				ok = false
				fs.errorf(diagnostics.CodeTooManyGuards, v.Span,
					"@order-by(%s) declares %d sort keys; at most %d are supported",
					v.Param, n, MaxOrderKeys)
			}
		case *Choose:
			n := len(v.Cases)
			if v.Default != nil {
				n++
			}
			if n > MaxChooseOrdinals {
				ok = false
				fs.errorf(diagnostics.CodeTooManyGuards, v.Span,
					"@choose(%s) declares %d cases (counting @default); at most %d are supported",
					v.Param, n, MaxChooseOrdinals)
			}
		}
	}
	return ok
}

// assignGuardBits numbers the guard atoms of q. It reports false when
// there are more than MaxGuards.
func (fs *fileScan) assignGuardBits(q *QueryTemplate) bool {
	seen := map[GuardAtom]int{}
	for _, it := range q.Items {
		ip, ok := it.(*IfPresent)
		if !ok {
			continue
		}
		for _, g := range ip.Guards {
			if _, dup := seen[g]; dup {
				continue
			}
			bit := len(q.GuardAtoms)
			if bit >= MaxGuards {
				fs.errorf(diagnostics.CodeTooManyGuards, ip.Span,
					"a query may have at most %d guard conditions", MaxGuards)
				return false
			}
			seen[g] = bit
			q.GuardAtoms = append(q.GuardAtoms, g)
			p := q.Params[g.Param]
			if p == nil {
				p = &Param{Name: g.Param, GuardBit: -1}
				q.Params[g.Param] = p
				q.ParamOrder = append(q.ParamOrder, g.Param)
			}
			p.GuardBit = bit
		}
	}
	return true
}
