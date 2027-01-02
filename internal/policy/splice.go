package policy

import (
	"maps"
	"slices"
	"strings"

	"github.com/moznion/go-sqletch/internal/diagnostics"
	"github.com/moznion/go-sqletch/internal/dialect"
	"github.com/moznion/go-sqletch/internal/template"
)

// tailKeywords bound the WHERE clause at paren depth 0 — the same
// vocabulary the scanner's clause tracking uses, plus set operators.
var tailKeywords = map[string]bool{
	"GROUP": true, "HAVING": true, "ORDER": true, "LIMIT": true,
	"OFFSET": true, "FETCH": true, "FOR": true, "RETURNING": true,
	"WINDOW": true, "UNION": true, "INTERSECT": true, "EXCEPT": true,
}

// joinKeywords end a join item (and therefore an ON expression) at
// paren depth 0.
var joinKeywords = map[string]bool{
	"JOIN": true, "INNER": true, "LEFT": true, "RIGHT": true,
	"FULL": true, "CROSS": true, "NATURAL": true, "STRAIGHT_JOIN": true,
}

// endsClause reports whether an undotted depth-0 keyword from the tail
// vocabulary (or SET) ends a WHERE or ON expression. In operator
// position it does. In operand position it is a column if the dialect
// lets it be one (`name LIKE offset`); a reserved word cannot be, so it
// ends the clause there too: the word before it was a complete operand
// that reads like an operator (`ON o.k = mod ORDER BY …`).
//
// SET follows an ON in MySQL's multi-table UPDATE only, where it is
// reserved. PostgreSQL lets a column have the name, and the operand
// position is not proof against it there (`AT TIME ZONE set`).
func endsClause(profile dialect.LexerProfile, up string, expectOperand bool) bool {
	reserved := dialect.ClauseKeywordIsReserved(profile, up)
	return up == "SET" && reserved || tailKeywords[up] && (!expectOperand || reserved)
}

// startsJoin reports whether the join keyword up, which ends at
// src[end], introduces a join: it is JOIN or STRAIGHT_JOIN itself, or
// another word of the introduction follows (`LEFT JOIN`, `FULL OUTER
// JOIN`, `NATURAL LEFT JOIN`). PostgreSQL accepts every other join
// keyword as a function name (`left(o.s, 1)`), and the operand position
// does not tell the two apart after an operator that the reader does not
// know (`AT TIME ZONE`, `BETWEEN SYMMETRIC`, `OPERATOR(s.=)`).
func startsJoin(profile dialect.LexerProfile, up string, src []byte, end int) bool {
	if !joinKeywords[up] || up == "JOIN" || up == "STRAIGHT_JOIN" {
		return joinKeywords[up]
	}
	next := nextSignificant(profile, src, end)
	if next.Kind != dialect.KindIdent {
		return false
	}
	nu := dialect.ASCIIUpper(next.Text)
	return joinKeywords[nu] || nu == "OUTER"
}

// nextSignificant returns the first token from src[pos] on that is no
// white space and no comment; KindEOF when there is none or the text
// does not lex.
func nextSignificant(profile dialect.LexerProfile, src []byte, pos int) dialect.Token {
	for {
		tok, err := profile.NextToken(src, pos)
		if err != nil {
			return dialect.Token{Kind: dialect.KindEOF}
		}
		switch tok.Kind {
		case dialect.KindWhitespace, dialect.KindLineComment, dialect.KindBlockComment:
			pos = tok.End
			continue
		}
		return tok
	}
}

// infixOperandKeywords are word-form binary/prefix operators after which
// an OPERAND (not a clause keyword) is expected. They keep the
// operand-position tracker correct across `col LIKE x`, `col IS NULL`,
// `col IN (…)`, `col BETWEEN a AND b`, a MySQL `x = BINARY y` cast or a
// `t + INTERVAL n DAY` term, etc., so a keyword-named column used as
// their right operand (`name LIKE offset`, `INTERVAL offset DAY`) is not
// mistaken for a clause terminator. The set need not be exhaustive: an
// omission only leaves the pre-existing behavior (the RHS ident is
// treated as operand-complete), never a new terminator misread —
// unmodeled operators simply keep the residual, not a regression.
var infixOperandKeywords = map[string]bool{
	"IS": true, "IN": true, "LIKE": true, "ILIKE": true, "GLOB": true,
	"MATCH": true, "REGEXP": true, "RLIKE": true, "BETWEEN": true,
	"SIMILAR": true, "ESCAPE": true, "COLLATE": true, "ANY": true,
	"ALL": true, "SOME": true, "OVERLAPS": true, "DIV": true,
	"MOD": true, "XOR": true,
	// Value-introducing prefix keywords lexed as identifiers (MySQL):
	// `INTERVAL <qty> <unit>` and the `BINARY <expr>` cast both take an
	// operand to their right (audit-18).
	"INTERVAL": true, "BINARY": true,
	// The second word of `IS [NOT] DISTINCT FROM <operand>` and PG
	// `SIMILAR TO <operand>`: without them a bare keyword-column there
	// (`end` on SQLite) would sit in operator position and could be read
	// as a CASE-closing END (F14) or a clause terminator.
	"FROM": true, "TO": true,
}

// qualifies reports whether the word that ends at src[end] is directly
// followed by a dot: it is then the first part of a qualified name
// (`group.status`), which MySQL accepts for a reserved word too, and
// never a keyword. White space between the two makes it a keyword there.
// The dot of a number (`OR.5` on PostgreSQL and SQLite) is part of the
// number's token and does not count.
func qualifies(profile dialect.LexerProfile, src []byte, end int) bool {
	if end >= len(src) || src[end] != '.' {
		return false
	}
	tok, err := profile.NextToken(src, end)
	return err == nil && tok.Kind == dialect.KindOther && tok.Text == "."
}

// withinGroup recognizes the GROUP of an ordered-set aggregate,
// `f(…) WITHIN GROUP (ORDER BY …)`, which ends no clause. PostgreSQL
// accepts one in the WHERE of a sublink in a HAVING, over the outer
// query's columns. A column named within stands in operand position; the
// scan does not see that behind every operator (`AT TIME ZONE within
// GROUP BY …`), so the parenthesis behind GROUP decides.
type withinGroup struct{ after bool }

// isGroup consumes one identifier and reports whether it is that GROUP;
// paren is groupOpensParen of the identifier.
func (w *withinGroup) isGroup(up string, expectOperand, dotted, paren bool) bool {
	was := w.after
	w.after = up == "WITHIN" && !expectOperand && !dotted
	return was && up == "GROUP" && paren
}

// groupOpensParen reports whether the word up, which ends at src[end],
// is GROUP directly before an opening parenthesis.
func groupOpensParen(profile dialect.LexerProfile, src []byte, up string, end int) bool {
	return up == "GROUP" && nextSignificant(profile, src, end).Kind == dialect.KindLParen
}

// caseNest tracks CASE … END nesting at a clause's own paren depth
// (security finding F14). A CASE expression is ONE operand, exactly like
// a parenthesized expression: an AND/OR inside its arms is not a
// top-level conjunct boundary or disjunction, and a keyword inside it
// never ends the clause. Without this, `WHERE CASE WHEN :mine THEN
// o.tenant_id = :t AND o.active ELSE o.is_public END` yielded a
// "top-level" segment `o.tenant_id = :t`, so the weaver skipped the
// splice and Enforce credited a conjunct that scopes only one arm.
//
// Keyword spelling: CASE, WHEN, THEN and ELSE are reserved on all three
// dialects (never a bare column); END is reserved on PostgreSQL but a
// legal bare column on MySQL (non-reserved) and SQLite (ID fallback).
// The END that closes a CASE always follows a complete value, i.e. it is
// in OPERATOR position; an END in OPERAND position is therefore a column.
// Callers feed only undotted identifiers (`o.end`/`o.case` are columns).
//
// Fail-closed: anything the counter cannot balance — an operator-position
// END with no open CASE, an arm keyword outside a CASE, a construct item
// inside a CASE, or a CASE still open when the clause ends — marks the
// clause unreadable (clauseScan.lexOK = false): the weaver refuses
// (SQLETCH125) and Enforce credits nothing (SQLETCH124). A mis-tracked
// operand position can only leave a CASE open (→ unreadable) or close it
// early, and an early close is caught by the real END / arm keywords that
// must then follow at depth 0.
type caseNest struct {
	depth int
	bad   bool
}

// ident consumes one undotted identifier at the clause's paren depth;
// expectOperand is the operand-position state BEFORE the token.
func (c *caseNest) ident(up string, expectOperand bool) {
	switch up {
	case "CASE":
		c.depth++
	case "END":
		if expectOperand {
			return // a bare column named `end` (MySQL/SQLite)
		}
		if c.depth == 0 {
			c.bad = true
			return
		}
		c.depth--
	case "WHEN", "THEN", "ELSE":
		if c.depth == 0 {
			c.bad = true
		}
	}
}

// inCase reports whether the scan is inside an open CASE expression.
func (c *caseNest) inCase() bool { return c.depth > 0 }

// balanced reports whether the clause's CASE nesting was read cleanly.
func (c *caseNest) balanced() bool { return !c.bad && c.depth == 0 }

// nesting reports +1 for a token that opens a bracketed expression, -1
// for the token that closes one, and 0 for every other token. Besides
// parentheses these are square brackets (PostgreSQL's ARRAY[…] and
// subscripts) and braces (MySQL's ODBC escape `{name expr}`): a comma,
// AND, OR or clause keyword inside them belongs to the bracketed
// expression, never to the clause around it. The profiles lex these as
// one-character KindOther tokens; SQLite's `[name]` is a quoted
// identifier and never reaches here as a bracket.
func nesting(tok dialect.Token) int {
	switch tok.Kind {
	case dialect.KindLParen:
		return 1
	case dialect.KindRParen:
		return -1
	case dialect.KindOther:
		switch tok.Text {
		case "[", "{":
			return 1
		case "]", "}":
			return -1
		}
	}
	return 0
}

// afterOperand reports the operand-position state produced by consuming
// tok, given the current state. It returns true when the NEXT depth-0
// identifier is in operand position (a column/function name, never a
// clause keyword), and false when it is in operator position (where a
// bona-fide clause keyword such as GROUP/ORDER/OFFSET or a boolean
// AND/OR appears). A word matching a keyword is only ever a clause
// boundary in operator position; in operand position it is a column even
// if it spells `offset`/`group`/`window` (a reserved word after `.`, or
// a non-reserved word bare, is a legal column) — misreading it ends the
// scan early and hides a following OR, leaking the tenant scope
// (audit-15/16). Callers pass the identifier's uppercased text for the
// KindIdent case.
func afterOperand(tok dialect.Token, up string, cur bool) bool {
	switch tok.Kind {
	case dialect.KindNumber, dialect.KindString, dialect.KindQuotedIdent,
		dialect.KindVariable, dialect.KindParamRef, dialect.KindPositionalParam, dialect.KindRParen:
		return false // an operand just completed
	case dialect.KindLParen, dialect.KindComma, dialect.KindOperator, dialect.KindCast:
		return true // an operand is expected next
	case dialect.KindOther:
		if tok.Text == "." {
			return true // a column name follows a qualifier dot
		}
		switch nesting(tok) {
		case 1:
			return true // an operand is expected next
		case -1:
			return false // an operand just completed
		}
		return cur
	case dialect.KindIdent:
		// AND/OR/NOT, the CASE arms (CASE/WHEN/THEN/ELSE — each introduces
		// a value at paren depth 0, the one unparenthesized operand slot in
		// a WHERE/ON expression), and the infix word-operators expect a
		// right operand; any other identifier (a column/function name, or
		// END which completes the CASE value) IS an operand.
		if up == "AND" || up == "OR" || up == "NOT" ||
			up == "CASE" || up == "WHEN" || up == "THEN" || up == "ELSE" ||
			infixOperandKeywords[up] {
			return true
		}
		return false
	}
	return cur
}

// looseOrOperator reports whether a depth-0 token is a boolean operator
// other than OR that binds at OR's level — LOOSER than AND — so an
// appended ` AND conj` would bind below it exactly as below an OR
// (security F2/F3: `WHERE a XOR b` woven unwrapped became
// `((tenant) AND a) XOR b`, a cross-tenant leak):
//
//   - XOR (an undotted identifier). Reserved in MySQL; no operator at all
//     on PostgreSQL/SQLite, where reading a column named `xor` as OR-class
//     only costs a redundant wrap. Like OR it is recognized regardless of
//     operand position (audit-19).
//   - `||` on a dialect that parses it as logical OR (dialect.PipesOr:
//     MySQL). The MySQL lexer munches operator runs greedily, so
//     `a = 1 ||-b` lexes `||-` as one token: any operator token
//     containing `||` counts. Elsewhere `||` is concatenation, binding
//     tighter than AND, and must not poison idempotence matching.
//   - `:=`, MySQL's assignment to a user variable. Its right side takes
//     every AND and OR behind it: `NOT @v := 0 AND p` is
//     `NOT (@v := (0 AND p))`. The MySQL lexer is the only one that
//     returns it as an operator.
//
// Unlike OR, such a token is NOT a segment separator and stays clause
// content: the clause extent (the wrap's open parenthesis) must cover it
// even where it is the first token (a SQLite column named `xor`), and
// segments are unused once hasOR is set.
func looseOrOperator(tok dialect.Token, up string, dotted, pipesOr bool) bool {
	switch tok.Kind {
	case dialect.KindIdent:
		return up == "XOR" && !dotted
	case dialect.KindOperator:
		return tok.Text == ":=" || pipesOr && strings.Contains(tok.Text, "||")
	}
	return false
}

// clauseScan is the shared result of lexically scanning a clause
// region (a WHERE clause or one join's ON expression) of a template's
// item stream: its depth-0 AND-separated conjunct segments in
// normalized token form, whether a depth-0 OR-class operator (OR, XOR,
// MySQL's `||` — see looseOrOperator — or an AND that an INTERVAL's
// quantity may own, see andSplits) is present (segment
// matching would mis-model precedence, and an appended conjunct would
// bind below the OR — the caller must wrap), and the clause's extent.
// "Depth 0" means outside every parenthesis AND every CASE … END
// (caseNest). lexOK is false when the clause could not be lexed or its
// CASE nesting could not be balanced; such a clause credits nothing.
type clauseScan struct {
	segs  [][]conjTok
	hasOR bool
	lexOK bool
	// unreadable says why lexOK is false; empty for a lexing or CASE
	// problem.
	unreadable string
	// start is the absolute offset of the clause's first token; end is
	// just past its last content token (constructs included). Offsets
	// are meaningful only on scanned (pre-weave) templates — woven
	// items carry zero-width spans.
	start, end int
}

// segCollector accumulates normalized conjunct segments.
type segCollector struct {
	cs  clauseScan
	cur []conjTok
	// between counts the BETWEENs whose own AND has not been read yet.
	between int
	// intervals counts the INTERVALs whose unit has not been read yet, on
	// a dialect with an interval profile (nil elsewhere).
	intervals int
	interval  dialect.IntervalQuantity
}

func newSegCollector(profile dialect.LexerProfile) *segCollector {
	c := &segCollector{cs: clauseScan{lexOK: true, start: -1, end: -1}}
	c.interval, _ = profile.(dialect.IntervalQuantity)
	return c
}

// operand records an undotted depth-0 identifier, outside every CASE,
// that changes what a following AND means. A unit in operand position is
// a column (`INTERVAL day DAY`).
func (c *segCollector) operand(up string, expectOperand bool) {
	switch {
	case up == "BETWEEN":
		c.between++
	case c.interval == nil:
	case up == "INTERVAL":
		c.intervals++
	case c.intervals > 0 && !expectOperand && c.interval.IntervalUnit(up):
		c.intervals--
	}
}

// andSplits reports whether a depth-0 AND separates two conjuncts. The
// one that belongs to a BETWEEN does not: MySQL and SQLite read
// `1 BETWEEN 1 AND o.t = :t` as `(1 BETWEEN 1 AND o.t) = :t`, so a
// segment split off there would be credited as a conjunct it is not. A
// count that is too high (a PostgreSQL column named between) only joins
// segments, which credits less.
//
// An AND before the unit of an INTERVAL can belong to the quantity:
// `t < n - INTERVAL 1 AND o.t = :t AND 1 DAY` is one comparison. It is
// then no boundary either, and since an interval that is thought open can
// be a closed one (MySQL's function INTERVAL(…)), the clause is treated
// like one with an OR: nothing in it is credited and it gets wrapped.
func (c *segCollector) andSplits() bool {
	if c.intervals > 0 {
		c.cs.hasOR = true
	}
	if c.between > 0 {
		c.between--
		return false
	}
	return true
}

func (c *segCollector) flush() {
	if len(c.cur) > 0 {
		c.cs.segs = append(c.cs.segs, c.cur)
		c.cur = nil
	}
}

func (c *segCollector) content(tok dialect.Token, abs int) {
	if c.cs.start < 0 {
		c.cs.start = abs
	}
	c.cs.end = abs + tok.End - tok.Start
	c.cur = appendConjTok(c.cur, tok)
}

// whereBoundary reports whether a construct item ends the WHERE
// clause (an ORDER BY/GROUP BY replacement does; conjunct-slot
// constructs are clause content).
func whereBoundary(it template.Item) bool {
	switch v := it.(type) {
	case *template.OrderBy:
		return true
	case *template.Choose:
		return v.Slot == template.SlotOrderBy || v.Slot == template.SlotGroupBy
	case *template.IfPresent:
		return v.Slot == template.SlotOrderBy || v.Slot == template.SlotGroupBy
	}
	return false
}

// canEmitNothing reports whether an ORDER BY/GROUP BY replacement has a
// shape without text: an @order-by with no key selected and no default
// clause, or a @choose with an empty @default.
func canEmitNothing(it template.Item) bool {
	switch v := it.(type) {
	case *template.OrderBy:
		return v.Default == nil || v.Default.Body == ""
	case *template.Choose:
		return v.Default != nil && v.Default.Body == ""
	}
	return false
}

// endsWhereText reports whether an undotted keyword directly behind a
// complete WHERE expression cannot continue it: the clause vocabulary,
// and MySQL's LOCK IN SHARE MODE.
func endsWhereText(up string) bool { return tailKeywords[up] || up == "LOCK" }

// exprScan is the depth-aware state machine that collects one WHERE
// expression into conjunct segments. It is shared by whereClause and the
// set-operation branch scan (setop.go), so a statement's WHERE and a
// branch's WHERE can never be read by different rules.
type exprScan struct {
	col *segCollector
	// A keyword-spelled identifier is a clause boundary only in OPERATOR
	// position; in OPERAND position it is a column/function name (a
	// reserved word after `.`, or a non-reserved word bare, is a legal
	// column). expectOperand tracks that position within the WHERE
	// expression — misreading a keyword-column as GROUP/ORDER/OFFSET/…
	// ends the scan early and hides a following depth-0 OR, so the weave
	// is not wrapped and the OR escapes the tenant scope (audit-15/16).
	expectOperand bool
	// pipesOr: the dialect parses `||` as logical OR (dialect.PipesOr).
	pipesOr bool
	profile dialect.LexerProfile
	// cases tracks CASE … END nesting: inside a CASE nothing splits,
	// flags OR, or ends the clause (F14).
	cases caseNest
	// omissible: an ORDER BY/GROUP BY replacement that can emit nothing
	// was read. In the shapes where it does, the text behind it follows
	// the WHERE expression.
	omissible bool
	// within tells an aggregate's WITHIN GROUP from a GROUP BY.
	within withinGroup
}

// newExprScan starts a WHERE expression (the WHERE keyword itself is
// not fed): an operand is expected first.
func newExprScan(profile dialect.LexerProfile) *exprScan {
	return &exprScan{
		col:           newSegCollector(profile),
		expectOperand: true,
		pipesOr:       dialect.PipesAreOr(profile),
		profile:       profile,
	}
}

// omissibleScan starts behind an omissible construct of a statement or
// core without a WHERE: the one that weaving adds goes in front of the
// construct, so the text behind it is judged the same way. nil when the
// item is no such construct.
func omissibleScan(profile dialect.LexerProfile, it template.Item) *exprScan {
	if !whereBoundary(it) || !canEmitNothing(it) {
		return nil
	}
	e := newExprScan(profile)
	e.construct(it)
	return e
}

// step consumes one significant token of the expression. depth0 reports
// whether the token sits at the clause's own paren depth, dotted whether
// it is part of a qualified name (it follows a `.` or stands before
// one), paren what groupOpensParen says of it. It returns true when the
// token ENDS the clause (a tail keyword in operator position); such a
// token is not collected.
func (e *exprScan) step(tok dialect.Token, up string, abs int, depth0, dotted, paren bool) bool {
	if e.omissible {
		if !depth0 || dotted || !endsWhereText(up) {
			e.goesOn()
		}
		return true
	}
	if depth0 && tok.Kind == dialect.KindIdent && !dotted {
		e.cases.ident(up, e.expectOperand)
	}
	if depth0 && tok.Kind == dialect.KindIdent && !dotted && !e.cases.inCase() {
		// AND/OR are reserved in every dialect and can never be a
		// bare column, so they are recognized regardless of the
		// operand-position state. This makes a keyword-column
		// mis-classification (a bare `binary`/`glob`/… wrongly
		// left in operand position) unable to hide a following
		// depth-0 OR — the wrap always fires (audit-19).
		if up == "AND" && e.col.andSplits() {
			e.col.flush()
			e.expectOperand = true
			return false
		}
		if up == "OR" {
			e.col.cs.hasOR = true
			e.col.flush()
			e.expectOperand = true
			return false
		}
		if e.within.isGroup(up, e.expectOperand, dotted, paren) {
			e.col.content(tok, abs)
			return false
		}
		if tailKeywords[up] && endsClause(e.profile, up, e.expectOperand) {
			e.col.flush()
			return true
		}
		e.col.operand(up, e.expectOperand)
	}
	if depth0 && !e.cases.inCase() && looseOrOperator(tok, up, dotted, e.pipesOr) {
		e.col.cs.hasOR = true
	}
	e.expectOperand = afterOperand(tok, up, e.expectOperand)
	e.col.content(tok, abs)
	return false
}

// goesOn records that the text behind an omissible construct continues
// the WHERE expression: an `OR TRUE` there belongs to the ORDER BY in one
// shape and to the WHERE in another, and no conjunct can scope both.
func (e *exprScan) goesOn() {
	e.col.cs.lexOK = false
	e.col.cs.unreadable = "it goes on after a @choose or @order-by that can emit nothing"
}

// construct consumes a construct item met inside the expression. It
// returns true when the item ends the clause: an ORDER BY/GROUP BY
// replacement does, but the text behind one that can emit nothing has to
// be looked at first. A conjunct-slot construct is clause content and
// brings its own AND, so the segment before it is complete. `@in` is neither:
// it is an infix operator, whose left operand is the text before it and
// whose expression the text after it continues. It joins the segment as
// a token without text, which no token of a policy conjunct equals.
func (e *exprScan) construct(it template.Item) bool {
	if e.omissible && !whereBoundary(it) {
		e.goesOn()
		return true
	}
	if e.cases.inCase() {
		// A construct inside a CASE arm: the arm's extent is no longer
		// lexically knowable — fail closed.
		e.cases.bad = true
	}
	if _, isIn := it.(*template.InExpr); isIn {
		e.col.cur = append(e.col.cur, conjTok{})
	} else {
		e.col.flush()
	}
	e.expectOperand = false
	if whereBoundary(it) {
		e.omissible = canEmitNothing(it)
		return !e.omissible
	}
	e.col.cs.end = it.Raw().End
	return false
}

// result flushes the pending segment and returns the scan.
func (e *exprScan) result() clauseScan {
	e.col.flush()
	cs := e.col.cs
	if !e.cases.balanced() {
		cs.lexOK = false
	}
	return cs
}

// whereClause scans the query's WHERE clause: segments for the
// idempotence/enforcement matchers, the OR flag for wrapping, and the
// clause end for the wrap's closing parenthesis. It works on the
// token stream alone (the first depth-0 WHERE keyword opens the
// clause), so scanned and woven templates read identically.
func whereClause(profile dialect.LexerProfile, q *template.QueryTemplate) clauseScan {
	var ex *exprScan
	depth := 0
	// prevDot handles the keyword-column hazard (see exprScan) for the
	// WHERE keyword itself (`t.where`) before the expression is entered.
	prevDot := false
	// A label (`SELECT o.id AS where`) does not open the clause either.
	var label dialect.NameAfterAS
	notFound := clauseScan{lexOK: true, start: -1, end: -1}
	result := func() clauseScan {
		if ex == nil {
			return notFound
		}
		return ex.result()
	}
	for _, it := range q.Items {
		s, isSkel := it.(*template.Skeleton)
		if !isSkel {
			prevDot = false
			label.Reset()
			if ex == nil {
				// Only where the woven WHERE lands: behind a GROUP BY or
				// HAVING the text joins that clause instead.
				if it.Raw().Start == q.TailStart {
					ex = omissibleScan(profile, it)
				}
			} else if ex.construct(it) {
				return ex.result()
			}
			continue
		}
		src := []byte(s.Text)
		pos := 0
		for {
			tok, err := profile.NextToken(src, pos)
			if err != nil {
				cs := result()
				cs.lexOK = false
				return cs
			}
			if tok.Kind == dialect.KindEOF {
				break
			}
			pos = tok.End
			abs := s.Span.Start + tok.Start
			switch tok.Kind {
			case dialect.KindWhitespace, dialect.KindLineComment, dialect.KindBlockComment:
				continue
			}
			switch nesting(tok) {
			case 1:
				depth++
			case -1:
				if depth > 0 {
					depth--
				}
			}
			dotted := prevDot
			prevDot = tok.Kind == dialect.KindOther && tok.Text == "."
			isLabel := label.Next(tok)
			var up string
			if tok.Kind == dialect.KindIdent {
				up = dialect.ASCIIUpper(tok.Text)
				dotted = dotted || qualifies(profile, src, tok.End)
			}
			if depth == 0 && tok.Kind == dialect.KindSemicolon {
				return result()
			}
			if ex == nil {
				if depth == 0 && tok.Kind == dialect.KindIdent && up == "WHERE" && !dotted && !isLabel {
					ex = newExprScan(profile)
				}
				continue
			}
			if ex.step(tok, up, abs, depth == 0, dotted, groupOpensParen(profile, src, up, tok.End)) {
				return ex.result()
			}
		}
	}
	return result()
}

// joinOnResult reports one join's ON expression, located from the
// designated relation's template offset (design 14 §D2(a)).
type joinOnResult struct {
	found     bool // ON expression located
	noOn      bool // USING/NATURAL/comma join, or no ON at all
	notInSkel bool // the relation reference is not in skeleton text
	// wrongJoin is set when an ON WAS located but it does not belong to
	// the join that null-extends this occurrence — gating it would not
	// remove the designated table's own rows (a FULL join preserves both
	// sides; a table on the preserved side of its own join is
	// null-extended farther out), or cannot be proved to belong to it
	// (unprovable says why). Weaving there leaks other tenants' rows or
	// drops null-extended ones, so the weaver refuses (SQLETCH125) and the
	// enforcer treats the conjunct as absent (SQLETCH124). The
	// proven-equivalent inner-join crossings (scoping the inner ON removes
	// the rows before the group is null-extended) do NOT set it.
	wrongJoin bool
	// unprovable names the join form that makes the located ON's owner
	// uncertain; empty when wrongJoin has the plain reason above.
	unprovable string
	// unreadable says why the ON expression's end could not be found
	// (cs.lexOK is then false); empty for a lexing or CASE problem.
	unreadable string
	cs         clauseScan
}

// joinOn scans forward from the relation reference at template offset
// relOff to the first ON expression at the reference's paren depth,
// and collects it exactly like whereClause collects the WHERE clause.
// ownJoin is the join type that directly binds the reference as its
// RIGHT operand (dialect.RelRef.Join); it is authoritative only when
// no join keyword is crossed before the ON (the reference is a right
// operand). When a join keyword IS crossed first the reference is a
// left operand and its introducing join is read from that first
// crossed keyword instead — ownJoin is unreliable there (the frontend
// inherits it from an enclosing level).
//
// For a LEFT JOIN's right operand that is the join's own ON; for a
// RIGHT JOIN's left operand the scan crosses the join keywords and the
// joined relation to the same clause; and for a relation nested in an
// inner join group under an outer join it finds the inner ON — scoping
// there filters the designated rows before the group is null-extended,
// which is equivalent. USING and NATURAL quals terminate the search
// (nothing to extend). The expression ends at a depth-0
// join/tail/WHERE keyword, a further ON or USING (stacked
// qualifications: in `a JOIN b LEFT JOIN c ON p ON q` the first ON is
// the inner join's and q belongs to the outer one), a depth-0 comma, a
// closing parenthesis beyond the reference's depth, a semicolon, any
// construct item, or the end of the statement. A construct is not ON
// text, but the text after it may be: with the guard off, the OR in
// `ON p @if-present(f) JOIN … @endif OR q` belongs to this ON. Unless
// something that ends an ON follows the construct, the ON is unreadable.
// An @in is part of the expression and makes it unreadable in any case.
//
// Soundness (D2a): weaving into the located ON has the policy's meaning
// ONLY when that ON belongs to the join the reference is a direct
// operand of, or to a later join that gates it just the same (the
// reference's own join is an inner or cross join without an ON, and the
// join over it is an INNER or a RIGHT one), and when that join does not
// preserve the reference's side. The scan records the introducing join
// so finish() can flag wrongJoin for everything else, and the weaver
// refuses rather than guess:
//
//   - the owning join preserves this side (onGates);
//   - a SECOND join was crossed before the ON: the ON is the later one's;
//   - the first join crossed is a CROSS JOIN. On PostgreSQL it owns no
//     ON, so the located one is an EARLIER join's
//     (`a FULL JOIN b CROSS JOIN c ON p` is `a FULL JOIN (b × c) ON p`);
//   - the reference is the right operand of a NATURAL join, which owns no
//     ON either: a following join takes the whole NATURAL join as its
//     left operand, and an ON reached directly is an earlier join's;
//   - the reference is the right operand of an outer join that is
//     complete without an ON (dialect.TrailingJoinQual) and another join
//     follows: same as NATURAL;
//   - the text introduces the reference with another kind of outer join
//     than the frontend reports: the two are not talking about the same
//     occurrence (TiDB rewrites a parenthesized RIGHT JOIN to a LEFT JOIN
//     with swapped operands, which can exchange the locations of two
//     occurrences of one table).
func joinOn(profile dialect.LexerProfile, q *template.QueryTemplate, relOff int, ownJoin dialect.JoinType) joinOnResult {
	col := newSegCollector(profile)
	res := joinOnResult{cs: col.cs}
	startItem := -1
	for i, it := range q.Items {
		if s, ok := it.(*template.Skeleton); ok &&
			s.Span.Start < s.Span.End && s.Span.Start <= relOff && relOff < s.Span.End {
			startItem = i
			break
		}
	}
	if startItem < 0 {
		res.notInSkel = true
		return res
	}

	depth := 0
	inOn := false
	// crossedJoin records the first join keyword crossed before the ON
	// (the reference is then a left operand and this is its introducing
	// join); crossedJoinKw distinguishes "not yet crossed" from a value.
	crossedJoinKw := false
	crossedJoin := dialect.JoinInner
	// firstJoinAnchored becomes true once the reference's own introducing
	// join is complete — its JOIN/STRAIGHT_JOIN anchor token has been
	// crossed (the modifier keywords LEFT/RIGHT/FULL/INNER/CROSS precede
	// that anchor). secondJoin then records that ANOTHER join-introducing
	// keyword was crossed before reaching the ON: the reference's own
	// join was therefore ON-less (a CROSS join, which has no ON) and the
	// located ON belongs to a later, enclosing join whose preserve/
	// null-extend relationship to the reference is not modeled. Weaving a
	// scoping conjunct into that mis-attributed ON gates nothing and
	// leaks the designated table's own rows, so it is a wrongJoin.
	firstJoinAnchored := false
	secondJoin := false
	// crossedCross: the first join crossed is a CROSS JOIN.
	crossedCross := false
	// intro holds the join keywords that introduce the reference as a
	// RIGHT operand. The frontends do not report NATURAL, and ownJoin is
	// unreliable once a join keyword was crossed.
	intro := introducingJoin(profile, q, relOff)
	// prevDot: was the previous non-trivia token a `.`? An identifier in
	// indirection position (the column of `table.column`) is never a
	// clause keyword — used before the ON is entered (a dotted `t.on`).
	// expectOperand: once inside the ON expression, a keyword-spelled
	// identifier is a boundary only in OPERATOR position — see whereClause
	// and afterOperand for why a keyword-column (`o.group`, bare `window`)
	// in operand position must not end the ON and hide a following OR.
	prevDot := false
	expectOperand := false
	pipesOr := dialect.PipesAreOr(profile)
	// prevModifier: the previous token of the ON expression is an undotted
	// join modifier (LEFT, OUTER, …) that was read as expression content.
	prevModifier := false
	// cases: CASE … END nesting inside the ON expression, as in exprScan
	// (F14) — inside a CASE nothing splits, flags OR, or ends the ON.
	var cases caseNest
	var within withinGroup
	finish := func() joinOnResult {
		col.flush()
		// A conjunct woven behind an ON that leaves an INTERVAL or BETWEEN
		// open (MySQL's function INTERVAL(…), a PostgreSQL column named
		// between) would read as a part of it. In parentheses the ON
		// leaves nothing open.
		if col.intervals > 0 || col.between > 0 {
			col.cs.hasOR = true
		}
		res.cs = col.cs
		if inOn && !cases.balanced() {
			res.cs.lexOK = false
		}
		res.found = inOn
		res.noOn = !inOn
		if inOn {
			switch {
			case intro.natural:
				res.unprovable = "it is the right operand of a NATURAL join, which has no ON expression of its own"
			case crossedCross:
				res.unprovable = "it is the left operand of a CROSS JOIN, and an ON expression after a CROSS JOIN can belong to another join"
			case crossedJoinKw && intro.outer() && dialect.JoinQualIsTrailing(profile):
				res.unprovable = "it is the right operand of an outer join that has no ON expression of its own"
			case !crossedJoinKw && !intro.agrees(ownJoin):
				res.unprovable = "the parser and the query text disagree about the join that introduces it"
			}
			res.wrongJoin = res.unprovable != "" || secondJoin ||
				!onGates(ownJoin, crossedJoinKw, crossedJoin)
		}
		return res
	}
	for i := startItem; i < len(q.Items); i++ {
		s, isSkel := q.Items[i].(*template.Skeleton)
		if !isSkel {
			// An open CASE is reported as such by balanced(). A
			// construct inside parentheses is refused by the scanner;
			// the depth check only keeps this scan from relying on it.
			if _, isIn := q.Items[i].(*template.InExpr); isIn && inOn {
				// @in is an infix operator: the text before it is its
				// left operand, not a complete conjunct, and a conjunct
				// woven in front of it would become that operand.
				res.unreadable = "it contains an @in"
				col.cs.lexOK = false
			} else if inOn && !cases.inCase() && (depth > 0 || !onEndsBefore(profile, q.Items[i+1:])) {
				res.unreadable = "it goes on after a conditional construct"
				col.cs.lexOK = false
			}
			return finish()
		}
		src := []byte(s.Text)
		pos := 0
		if i == startItem {
			pos = relOff - s.Span.Start
		}
		for {
			tok, err := profile.NextToken(src, pos)
			if err != nil {
				res.cs.lexOK = false
				col.cs.lexOK = false
				return finish()
			}
			if tok.Kind == dialect.KindEOF {
				break
			}
			pos = tok.End
			abs := s.Span.Start + tok.Start
			dotted := false
			if tok.Kind != dialect.KindWhitespace && tok.Kind != dialect.KindLineComment && tok.Kind != dialect.KindBlockComment {
				dotted = prevDot
				prevDot = tok.Kind == dialect.KindOther && tok.Text == "."
			}
			var up string
			if tok.Kind == dialect.KindIdent {
				up = dialect.ASCIIUpper(tok.Text)
				dotted = dotted || qualifies(profile, src, tok.End)
			}
			if tok.Kind == dialect.KindOther {
				// Square brackets and braces nest like parentheses.
				switch nesting(tok) {
				case 1:
					depth++
				case -1:
					if depth == 0 {
						// No bracket of this scan is open: the text is
						// not what the scan takes it for.
						if inOn {
							res.unreadable = "a closing bracket has no opening one"
							col.cs.lexOK = false
						}
						return finish()
					}
					depth--
				}
			}
			switch tok.Kind {
			case dialect.KindWhitespace, dialect.KindLineComment, dialect.KindBlockComment:
				continue
			case dialect.KindLParen:
				depth++
			case dialect.KindRParen:
				if depth == 0 {
					// A closing paren beyond the relation's depth ends
					// the enclosing parenthesized join item.
					return finish()
				}
				depth--
			case dialect.KindSemicolon:
				if depth == 0 {
					return finish()
				}
			case dialect.KindComma:
				if depth == 0 {
					return finish()
				}
			case dialect.KindIdent:
				if depth == 0 && !inOn && !dotted {
					switch {
					case up == "ON":
						inOn = true
						expectOperand = true
						continue
					case up == "USING" || up == "NATURAL":
						return finish()
					case tailKeywords[up] || up == "WHERE" || up == "SET":
						return finish()
					case joinKeywords[up]:
						// The reference is a left operand: its ON lies
						// past the join keywords and the joined
						// relation. The FIRST such keyword names its
						// introducing join (LEFT/RIGHT/FULL are outer;
						// everything else in joinKeywords is inner/cross).
						switch {
						case !crossedJoinKw:
							crossedJoinKw = true
							crossedJoin = joinKindOf(up)
							crossedCross = up == "CROSS"
							if up == "JOIN" || up == "STRAIGHT_JOIN" {
								firstJoinAnchored = true
							}
						case !firstJoinAnchored:
							// Still inside the first join's keyword group
							// (e.g. the JOIN of a `CROSS JOIN`, or a `LEFT
							// OUTER JOIN`): the anchor completes it. No
							// join has two modifiers, so another one means
							// the first was an alias (SQLite: `o AS inner
							// LEFT JOIN p`) and the introducing join is
							// unknown.
							if up == "JOIN" || up == "STRAIGHT_JOIN" {
								firstJoinAnchored = true
							} else {
								secondJoin = true
							}
						default:
							// The first join was already complete and its
							// relation crossed: this keyword introduces a
							// SECOND join whose ON we are about to locate. The
							// reference's own join was ON-less, so that ON
							// cannot scope the reference's rows.
							secondJoin = true
						}
						continue
					}
				}
				if depth == 0 && inOn && !dotted {
					// ON, USING, WHERE and JOIN are reserved in every
					// dialect, so they are recognized whatever the operand
					// position says (as AND/OR are). They end the ON; a CASE
					// still open there reads as unbalanced. A JOIN that ends
					// the ON stands in operator position with no modifier
					// before it (a modifier ends the ON itself, below). Any
					// other JOIN means that end was missed — a bare column
					// spelled like an operator, `ON o.x = match LEFT JOIN …`
					// — so the ON's extent is unknown.
					switch up {
					case "ON", "USING", "WHERE":
						return finish()
					case "JOIN", "STRAIGHT_JOIN":
						if expectOperand || prevModifier {
							res.unreadable = "its last column is spelled like an operator, which hides the join after it; qualify the column with its table name"
							col.cs.lexOK = false
						}
						return finish()
					}
					cases.ident(up, expectOperand)
				}
				if depth == 0 && inOn && !dotted && !cases.inCase() {
					// AND/OR are reserved in every dialect and never a bare
					// column, so recognize them regardless of operand
					// position — a keyword-column mis-classification can't
					// hide a depth-0 OR inside the ON (audit-19).
					if up == "AND" && col.andSplits() {
						col.flush()
						expectOperand = true
						continue
					}
					if up == "OR" {
						col.cs.hasOR = true
						col.flush()
						expectOperand = true
						continue
					}
					if within.isGroup(up, expectOperand, dotted, groupOpensParen(profile, src, up, tok.End)) {
						col.content(tok, abs)
						continue
					}
					// A join modifier ends the ON only in OPERATOR position;
					// in operand position it is a column (see afterOperand,
					// audit-15/16), and only where a join follows it. SET
					// ends a MySQL multi-table UPDATE's join list, the ON
					// being followed by SET not WHERE (audit-14).
					if !expectOperand && startsJoin(profile, up, src, tok.End) || endsClause(profile, up, expectOperand) {
						return finish()
					}
					col.operand(up, expectOperand)
				}
			}
			if inOn {
				if depth == 0 && !cases.inCase() && looseOrOperator(tok, up, dotted, pipesOr) {
					col.cs.hasOR = true // XOR / MySQL `||` (security F2/F3)
				}
				expectOperand = afterOperand(tok, up, expectOperand)
				if dotted && tok.Kind == dialect.KindIdent {
					expectOperand = false // a column, however it is spelled
				}
				prevModifier = !dotted && (joinKeywords[up] || up == "OUTER")
				col.content(tok, abs)
			}
		}
	}
	return finish()
}

// onEndsBefore reports whether an ON expression that a construct item
// interrupts has ended, given the items after that construct: the next
// significant token, constructs skipped, must be one that ends an ON.
func onEndsBefore(profile dialect.LexerProfile, rest []template.Item) bool {
	for _, it := range rest {
		s, isSkel := it.(*template.Skeleton)
		if !isSkel {
			continue
		}
		src := []byte(s.Text)
		for pos := 0; ; {
			tok, err := profile.NextToken(src, pos)
			if err != nil {
				return false
			}
			if tok.Kind == dialect.KindEOF {
				break
			}
			pos = tok.End
			switch tok.Kind {
			case dialect.KindWhitespace, dialect.KindLineComment, dialect.KindBlockComment:
				continue
			case dialect.KindComma, dialect.KindRParen, dialect.KindSemicolon:
				return true
			case dialect.KindIdent:
				up := dialect.ASCIIUpper(tok.Text)
				return startsJoin(profile, up, src, tok.End) || up == "ON" || up == "USING" || up == "WHERE" ||
					endsClause(profile, up, false)
			}
			return false
		}
	}
	return true
}

// joinKindOf maps a crossed join keyword to its dialect.JoinType. Only
// the outer keywords need to be distinguished; every other join keyword
// (JOIN/INNER/CROSS/STRAIGHT_JOIN) is an inner/cross crossing, which the
// gating decision treats as proven-equivalent. NATURAL never reaches
// here — it terminates the scan (no ON to extend).
func joinKindOf(up string) dialect.JoinType {
	switch up {
	case "LEFT":
		return dialect.JoinLeft
	case "RIGHT":
		return dialect.JoinRight
	case "FULL":
		return dialect.JoinFull
	default:
		return dialect.JoinInner
	}
}

// onGates reports whether weaving into the located ON removes the
// designated table's own rows — the D2a soundness condition. The
// located ON belongs to the occurrence's introducing join: when a join
// keyword was crossed the reference is that join's LEFT operand
// (introducing = crossedJoin), otherwise it is ownJoin's RIGHT operand.
//
//   - Inner/cross joins always gate: scoping the inner ON physically
//     removes the rows before any enclosing outer join null-extends the
//     group (proven-equivalent to a WHERE conjunct on the inner result).
//   - A LEFT join null-extends its RIGHT operand only; a RIGHT join its
//     LEFT operand only. Gating the ON there removes the unmatched
//     designated rows (they are never preserved on that side).
//   - A FULL join preserves BOTH sides, so its ON gates neither; a table
//     on the preserved side of any outer join is null-extended farther
//     out and its own ON does not gate it. Those are the leak cases.
//   - A CROSS join owns no ON, so for a RIGHT operand of one a located ON
//     always belongs to a later/enclosing join and cannot be proven to
//     gate the reference's rows — refuse (audit-12 H4). (A LEFT-operand
//     crossing of a CROSS keyword maps to JoinInner via joinKindOf, so
//     the crossedJoin path never actually sees JoinCross.)
func onGates(ownJoin dialect.JoinType, crossedJoinKw bool, crossedJoin dialect.JoinType) bool {
	if crossedJoinKw {
		// Left operand of crossedJoin.
		switch crossedJoin {
		case dialect.JoinInner, dialect.JoinCross:
			return true
		case dialect.JoinRight:
			return true
		default: // JoinLeft, JoinFull, and anything unexpected: refuse.
			return false
		}
	}
	// Right operand of ownJoin.
	switch ownJoin {
	case dialect.JoinInner:
		return true
	case dialect.JoinLeft:
		return true
	default: // JoinRight, JoinFull, JoinCross, and anything unexpected: refuse.
		return false
	}
}

// introJoin describes the join keywords that introduce a relation as the
// right operand of a join; the zero value means none do.
type introJoin struct {
	natural           bool
	left, right, full bool
}

// outer reports whether the join is an outer one.
func (j introJoin) outer() bool { return j.left || j.right || j.full }

// agrees reports whether the frontend's join type names the same kind of
// outer join as the text, or none where the text has none.
func (j introJoin) agrees(t dialect.JoinType) bool {
	return j.left == (t == dialect.JoinLeft) &&
		j.right == (t == dialect.JoinRight) &&
		j.full == (t == dialect.JoinFull)
}

// introducingJoin reads the run of join keywords that introduces the
// relation at template offset relOff at its own paren depth. NATURAL is
// visible only here: the frontends report a NATURAL join by its INNER or
// outer kind. The scan walks the item stream from the start. A comma, an
// opening parenthesis or FROM starts a new operand and discards the last
// run; any other token keeps it, because words may stand between the
// keywords and the relation's name (`NATURAL JOIN ONLY t`, `NATURAL JOIN
// s.t`). A run that is kept too long can only cause a refusal, never a
// wrong credit.
func introducingJoin(profile dialect.LexerProfile, q *template.QueryTemplate, relOff int) introJoin {
	var run introJoin
	inRun := false
	// prevDot: a dotted `a.natural` is a column, not a keyword.
	prevDot := false
	for _, it := range q.Items {
		s, isSkel := it.(*template.Skeleton)
		if !isSkel {
			prevDot, inRun = false, false
			continue
		}
		src := []byte(s.Text)
		pos := 0
		for {
			tok, err := profile.NextToken(src, pos)
			if err != nil {
				return run
			}
			if tok.Kind == dialect.KindEOF {
				break
			}
			pos = tok.End
			switch tok.Kind {
			case dialect.KindWhitespace, dialect.KindLineComment, dialect.KindBlockComment:
				continue
			}
			// Woven items have zero-width spans, so only a scanned item's
			// tokens have offsets of their own.
			if s.Span.Start < s.Span.End && s.Span.Start+tok.Start >= relOff {
				return run
			}
			dotted := prevDot
			prevDot = tok.Kind == dialect.KindOther && tok.Text == "."
			switch tok.Kind {
			case dialect.KindLParen, dialect.KindComma:
				run, inRun = introJoin{}, false
			case dialect.KindIdent:
				up := dialect.ASCIIUpper(tok.Text)
				switch {
				case dotted:
					inRun = false
				case up == "FROM":
					run, inRun = introJoin{}, false
				case joinKeywords[up]:
					if !inRun {
						run, inRun = introJoin{}, true
					}
					run.natural = run.natural || up == "NATURAL"
					run.left = run.left || up == "LEFT"
					run.right = run.right || up == "RIGHT"
					run.full = run.full || up == "FULL"
				case up == "OUTER":
					// `NATURAL LEFT OUTER JOIN`: still the same run.
				default:
					inRun = false
				}
			default:
				inRun = false
			}
		}
	}
	return run
}

// normalizedTokens lexes text into the same token form the clause
// scanners produce; nil when the text does not lex.
func normalizedTokens(profile dialect.LexerProfile, text string) []conjTok {
	src := []byte(text)
	var out []conjTok
	pos := 0
	for {
		tok, err := profile.NextToken(src, pos)
		if err != nil {
			return nil
		}
		if tok.Kind == dialect.KindEOF {
			return out
		}
		pos = tok.End
		switch tok.Kind {
		case dialect.KindWhitespace, dialect.KindLineComment, dialect.KindBlockComment:
			continue
		}
		out = appendConjTok(out, tok)
	}
}

// conjTok is one content token of a conjunct segment, kept with enough
// context for conjTokMatch to decide case-sensitivity per dialect.
type conjTok struct {
	text string
	// ident: an unquoted identifier or keyword (KindIdent). Every other
	// token — quoted identifiers included — compares verbatim.
	ident bool
	// afterDot: the token follows a `.`, i.e. it is a qualified-name
	// part — an identifier position even when keyword-spelled (MySQL
	// admits reserved words there unquoted).
	afterDot bool
}

func appendConjTok(seg []conjTok, tok dialect.Token) []conjTok {
	afterDot := len(seg) > 0 && !seg[len(seg)-1].ident && seg[len(seg)-1].text == "."
	return append(seg, conjTok{text: tok.Text, ident: tok.Kind == dialect.KindIdent, afterDot: afterDot})
}

// foldKeywords are the words compared case-insensitively on the
// case-insensitive-identifier dialects (MySQL, SQLite). Every one is
// RESERVED in MySQL, so outside a qualified name (afterDot) it can never
// be an unquoted alias, table, or column there — folding it cannot merge
// two distinct relations. A keyword missing from this list (END, ANY, …)
// just compares exactly: a case-variant copy is then woven again, which
// is the safe direction.
var foldKeywords = map[string]bool{
	"AND": true, "OR": true, "NOT": true, "XOR": true, "IS": true,
	"NULL": true, "TRUE": true, "FALSE": true, "IN": true, "EXISTS": true,
	"SELECT": true, "FROM": true, "WHERE": true, "AS": true, "ON": true,
	"JOIN": true, "INNER": true, "LEFT": true, "RIGHT": true, "CROSS": true,
	"OUTER": true, "NATURAL": true, "USING": true, "LIKE": true,
	"REGEXP": true, "RLIKE": true, "BETWEEN": true, "CASE": true,
	"WHEN": true, "THEN": true, "ELSE": true, "DISTINCT": true, "ALL": true,
	"LIMIT": true, "GROUP": true, "BY": true, "ORDER": true, "HAVING": true,
	"UNION": true, "INTERVAL": true, "BINARY": true, "DIV": true,
	"MOD": true, "COLLATE": true, "ASC": true, "DESC": true,
}

// conjTokMatch decides whether a hand-written segment token matches the
// policy conjunct's token (security F13, owner decision 2026-10-21:
// fail closed). Folding is ASCII-only on every dialect — no engine
// folds U+212A KELVIN SIGN to `k`, so Unicode folding would credit a
// conjunct written against a different relation.
//
//   - PostgreSQL folds unquoted identifiers to lower case (ASCII) at
//     parse time, so an ASCII case variant IS the same identifier.
//   - MySQL (lower_case_table_names=0) table names and aliases are
//     case-sensitive: `A` and `a` are different relations. SQLite
//     resolves case-insensitively, but exact comparison there only
//     costs a redundant (harmless) woven conjunct. So on the dialects
//     declaring dialect.CaseInsensitiveIdents only reserved keywords
//     (foldKeywords, outside a qualified name) fold; every other
//     identifier must match exactly, and a case-variant-only match is
//     ABSENT — the weaver weaves anyway (doubling is harmless, skipping
//     leaks). The weaver's own output carries the exact bound name, so
//     Enforce still credits it.
func conjTokMatch(caseInsensitiveDialect bool, a, b conjTok) bool {
	if a.text == b.text && a.ident == b.ident {
		return true
	}
	if !a.ident || !b.ident || !asciiEqualFold(a.text, b.text) {
		return false
	}
	if !caseInsensitiveDialect {
		return true
	}
	return !a.afterDot && !b.afterDot && foldKeywords[dialect.ASCIIUpper(a.text)]
}

func conjTokensEqual(profile dialect.LexerProfile, a, b []conjTok) bool {
	if len(a) != len(b) {
		return false
	}
	ci := caseInsensitiveIdents(profile)
	for i := range a {
		if !conjTokMatch(ci, a[i], b[i]) {
			return false
		}
	}
	return true
}

func caseInsensitiveIdents(profile dialect.LexerProfile) bool {
	p, ok := profile.(dialect.CaseInsensitiveIdents)
	return ok && p.CaseInsensitiveIdents()
}

func asciiLowerByte(c byte) byte {
	if 'A' <= c && c <= 'Z' {
		return c + ('a' - 'A')
	}
	return c
}

// asciiEqualFold is strings.EqualFold restricted to ASCII letters;
// every other byte compares exactly.
func asciiEqualFold(a, b string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := 0; i < len(a); i++ {
		if asciiLowerByte(a[i]) != asciiLowerByte(b[i]) {
			return false
		}
	}
	return true
}

// segsContain reports whether any segment equals the conjunct's
// token sequence under conjTokMatch — bare, or wrapped in one pair of
// parentheses. The weaver splices every occurrence parenthesized
// (design 14 §11.6), so the parenthesized form is what its own output
// carries; the bare form keeps a hand-written unparenthesized copy of
// a single-conjunct predicate matching. A bare hand-written copy of a
// predicate that itself carries a depth-0 AND/OR can never equal one
// AND-split segment — the weaver then weaves anyway (doubling is
// harmless, skipping leaks).
func segsContain(profile dialect.LexerProfile, segs [][]conjTok, conjunct string) bool {
	want := normalizedTokens(profile, conjunct)
	if want == nil {
		return false
	}
	wrapped := make([]conjTok, 0, len(want)+2)
	wrapped = append(wrapped, conjTok{text: "("})
	wrapped = append(wrapped, want...)
	wrapped = append(wrapped, conjTok{text: ")"})
	for _, seg := range segs {
		if conjTokensEqual(profile, seg, want) || conjTokensEqual(profile, seg, wrapped) {
			return true
		}
	}
	return false
}

// insertion is one text splice at a template byte offset. prio orders
// coincident inserts: wrap-opening/closing parentheses (0), then
// ON-clause text (1), then WHERE text (2), so that an ON conjunct
// precedes a WHERE clause synthesized at the same boundary. seq
// preserves creation order as the final tie-break.
type insertion struct {
	off  int
	prio int
	seq  int
	text string
}

// splice returns a copy of q with every insertion applied. Each woven
// Skeleton carries a zero-width span at its insertion point and is
// marked Synth, so the renderer maps its emission as synthesized text
// anchored at the insertion offset — diagnostics that land in woven
// text attribute to the target query at that point instead of the
// unrelated template bytes after it.
// An insertion whose offset lies in no skeleton item is dropped — the
// caller pre-validates positions (a designated relation inside a
// construct body is rejected before splicing).
func splice(q *template.QueryTemplate, ins []insertion) *template.QueryTemplate {
	if len(ins) == 0 {
		return q
	}
	slices.SortStableFunc(ins, func(a, b insertion) int {
		if a.off != b.off {
			return a.off - b.off
		}
		if a.prio != b.prio {
			return a.prio - b.prio
		}
		return a.seq - b.seq
	})

	// Assign each insertion to an item: the item the offset is
	// interior to, else the last item it ends.
	target := make([]int, len(ins))
	for k := range ins {
		target[k] = -1
		for i, it := range q.Items {
			if s, ok := it.(*template.Skeleton); ok && s.Span.Start <= ins[k].off && ins[k].off < s.Span.End {
				target[k] = i
				break
			}
		}
		if target[k] < 0 {
			for i, it := range q.Items {
				if s, ok := it.(*template.Skeleton); ok && ins[k].off == s.Span.End {
					target[k] = i
				}
			}
		}
	}

	clone := *q
	clone.Items = make([]template.Item, 0, len(q.Items)+2*len(ins))
	for i, it := range q.Items {
		s, isSkel := it.(*template.Skeleton)
		if !isSkel {
			clone.Items = append(clone.Items, it)
			continue
		}
		prev := s.Span.Start
		emitted := false
		for k := range ins {
			if target[k] != i {
				continue
			}
			off := ins[k].off
			if off > prev {
				clone.Items = append(clone.Items, &template.Skeleton{
					Text: s.Text[prev-s.Span.Start : off-s.Span.Start],
					Span: diagnostics.Span{File: s.Span.File, Start: prev, End: off},
				})
			}
			clone.Items = append(clone.Items, &template.Skeleton{
				Text:  ins[k].text,
				Span:  diagnostics.Span{File: s.Span.File, Start: off, End: off},
				Synth: true,
			})
			prev = off
			emitted = true
		}
		if !emitted {
			clone.Items = append(clone.Items, it)
			continue
		}
		if prev < s.Span.End {
			clone.Items = append(clone.Items, &template.Skeleton{
				Text: s.Text[prev-s.Span.Start:],
				Span: diagnostics.Span{File: s.Span.File, Start: prev, End: s.Span.End},
			})
		}
	}
	clone.Params = maps.Clone(q.Params)
	clone.ParamOrder = slices.Clone(q.ParamOrder)
	clone.TypeHints = maps.Clone(q.TypeHints)
	return &clone
}

// registerParams makes each woven policy's parameter an ordinary
// parameter of the woven template (D3(a)) and injects its declared
// type as a `-- @param`-equivalent hint when the query has none
// (design 14 §11.4). Conflicting hints were rejected before weaving. A
// name the author already declared stays the author's parameter and is
// marked PolicyBound.
func registerParams(woven *template.QueryTemplate, wps []WovenPolicy) {
	for _, wp := range wps {
		p := wp.Policy
		if p.ParamName == "" || wp.OptedOut {
			continue
		}
		if _, ok := woven.Params[p.ParamName]; !ok {
			// Policy records who injected this parameter. The query
			// author never wrote it, so codegen makes it a required
			// argument instead of a params-struct field: a caller that
			// omits it fails to compile rather than sending the zero
			// value and silently reading an unscoped row set.
			woven.Params[p.ParamName] = &template.Param{
				Name: p.ParamName, GuardBit: -1, Policy: p.Name,
			}
			woven.ParamOrder = append(woven.ParamOrder, p.ParamName)
		} else if existing := woven.Params[p.ParamName]; existing.Policy == "" && existing.PolicyBound == "" {
			// The author declared the name as a plain value parameter
			// (policyParamRoleConflict refused every other role) and the
			// woven conjunct binds it once more, without an Occurrence.
			// Record that on a copy: the map was cloned, the *Param is
			// still the unwoven template's, which scans memoize.
			bound := *existing
			bound.PolicyBound = p.Name
			woven.Params[p.ParamName] = &bound
		}
		if p.ParamType != "" {
			if _, ok := woven.TypeHints[p.ParamName]; !ok {
				if woven.TypeHints == nil {
					woven.TypeHints = map[string]template.TypeHint{}
				}
				woven.TypeHints[p.ParamName] = template.TypeHint{
					SQLType: p.ParamType,
					Span:    woven.HeaderSpan,
				}
			}
		}
	}
}
