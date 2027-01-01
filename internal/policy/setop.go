package policy

import (
	"github.com/moznion/go-sqletch/internal/dialect"
	"github.com/moznion/go-sqletch/internal/template"
)

// setOpKeywords separate the operands of a set operation. They are
// reserved words in every supported dialect, so a bare occurrence is
// always the operator (a dotted `t.union` is a column).
var setOpKeywords = map[string]bool{"UNION": true, "INTERSECT": true, "EXCEPT": true}

// coreTailKeywords open a SELECT core's post-WHERE clauses: a WHERE
// synthesized for a core that has none is inserted before the first of
// them (design 14 §13.3).
var coreTailKeywords = map[string]bool{
	"GROUP": true, "HAVING": true, "WINDOW": true, "ORDER": true,
	"LIMIT": true, "OFFSET": true, "FETCH": true, "FOR": true,
}

// branchScan is the lexical view of one set-operation branch — one
// leaf query core (design 14 §13).
type branchScan struct {
	// leadKw is the core's first keyword, uppercased (SELECT, VALUES,
	// TABLE); only a SELECT core can carry a WHERE clause.
	leadKw string
	// where is the core's WHERE clause (segments, OR flag, extent).
	where clauseScan
	// whereKwEnd is the template offset just past the core's WHERE
	// keyword, tailStart the offset of its first post-WHERE clause
	// keyword when it has no WHERE, end the offset just past its last
	// content — each -1 when absent. Like clauseScan offsets they are
	// meaningful only on scanned (pre-weave) templates.
	whereKwEnd, tailStart, end int
}

// setOpScan is the lexical split of a statement into its leaf cores —
// the independent counterpart of dialect.Tree.SetOpBranches and
// dialect.Tree.NestedCores that the weaver and the enforcement pass
// cross-check against it (design 14 §13.2, §14.3). The statement's own
// cores come first, in document order; the cores of parenthesized
// queries nested inside them (WITH bodies, FROM subqueries, sublinks)
// follow, outer before inner.
type setOpScan struct {
	// ok is false when the statement does not have the modeled shape
	// (then nothing may be woven into, or credited to, any branch).
	ok       bool
	branches []*branchScan
	// top is the number of the statement's own cores: branches[:top]
	// are they, branches[top:] the nested ones.
	top int
	// branchOf maps the template offset of every original (non-woven)
	// token inside a core to the index of the INNERMOST core holding it.
	// It is how an AST relation's location is attributed to a lexical
	// core.
	branchOf map[int]int
}

// nestedRegion is a parenthesized query met while scanning a core or a
// WITH list: i is the index of its first element (after the '('), d
// the paren depth of its content.
type nestedRegion struct{ i, d int }

// soElem is one significant element of a query's item stream: a token
// of a skeleton item, or a whole construct item.
type soElem struct {
	tok    dialect.Token
	up     string // uppercased text of an identifier token
	abs    int    // template offset of the token
	synth  bool   // the token belongs to woven (synthesized) text
	depth  int    // paren depth OUTSIDE the token ('(' and ')' included)
	dotted bool   // part of a qualified name (after a '.' or before one)
	paren  bool   // groupOpensParen of the token
	label  bool   // a name because it follows AS (dialect.NameAfterAS)
	item   template.Item
}

// keyword reports whether e is a bare identifier token that can be a
// clause keyword: no part of a qualified name and no label.
func (e soElem) keyword() bool {
	return e.item == nil && e.tok.Kind == dialect.KindIdent && !e.dotted && !e.label
}

func (e soElem) ident(up string) bool {
	return e.item == nil && e.tok.Kind == dialect.KindIdent && !e.dotted && e.up == up
}

// scanSetOp splits the query's token stream into its set-operation
// branches. The modeled grammar (PostgreSQL, MySQL, SQLite):
//
//	query   := [WITH cte {, cte}] operand {setop [ALL|DISTINCT] operand} tail
//	operand := '(' query ')' | core
//
// A core runs from its first token to the next set operator at its own
// paren depth, the ')' closing its enclosing paren, or the statement
// end; an unparenthesized last core lexically swallows the set-level
// ORDER BY/LIMIT, which is harmless (they follow its WHERE slot). The
// tail after a parenthesized last operand belongs to no core. Anything
// off this shape — a construct where an operand must start, an
// unbalanced paren, trailing junk — yields ok=false.
func scanSetOp(profile dialect.LexerProfile, q *template.QueryTemplate) setOpScan {
	elems, ok := setOpElems(profile, q)
	if !ok {
		return setOpScan{}
	}
	p := &setOpParser{profile: profile, elems: elems, out: setOpScan{ok: true, branchOf: map[int]int{}}}
	p.query(0)
	if p.failed {
		return setOpScan{}
	}
	// Only the statement terminator may follow.
	for ; p.i < len(p.elems); p.i++ {
		if e := p.elems[p.i]; e.item != nil || e.tok.Kind != dialect.KindSemicolon {
			return setOpScan{}
		}
	}
	p.out.top = len(p.out.branches)
	p.nested()
	return p.out
}

// nested parses the parenthesized queries recorded during the flat pass
// (design 14 §14.3), outer before inner: each becomes cores of its own,
// and its tokens are re-attributed to them in branchOf. The flat pass
// is untouched by this — the enclosing core's WHERE scan already saw
// every token of the region. A region that does not parse as a query
// is rolled back whole: its tokens stay with the enclosing core, so an
// AST core living there collides with the enclosing one and is refused,
// never woven into the enclosing core's WHERE.
func (p *setOpParser) nested() {
	for qi := 0; qi < len(p.regions); qi++ {
		r := p.regions[qi]
		nBranches, nRegions := len(p.out.branches), len(p.regions)
		p.saved = map[int]int{}
		p.i, p.failed = r.i, false
		p.query(r.d)
		if !p.failed {
			if e, ok := p.peek(); !ok || e.item != nil || e.depth != r.d-1 || e.tok.Kind != dialect.KindRParen {
				p.failed = true
			}
		}
		if p.failed {
			for off, prev := range p.saved {
				if prev < 0 {
					delete(p.out.branchOf, off)
				} else {
					p.out.branchOf[off] = prev
				}
			}
			p.out.branches = p.out.branches[:nBranches]
			p.regions = p.regions[:nRegions]
		}
		p.saved = nil
	}
	p.failed = false
}

// startsQuery reports whether the element at index i opens a query: a
// bare SELECT, WITH, TABLE or VALUES keyword, possibly behind further
// opening parentheses (`((SELECT …))`). A join group `(a JOIN b …)`
// does not qualify. Missing a query here is never a leak — the
// post-weave AST check (verifySetOpWeave) refuses a conjunct that did
// not land in its own core — but every shape recognized here is one
// that can be woven.
func (p *setOpParser) startsQuery(i int) bool {
	for ; i < len(p.elems); i++ {
		e := p.elems[i]
		if e.item == nil && e.tok.Kind == dialect.KindLParen {
			continue
		}
		return e.ident("SELECT") || e.ident("WITH") || e.ident("TABLE") || e.ident("VALUES")
	}
	return false
}

// attribute records the core holding the token at template offset off,
// remembering the previous owner while a nested region is being parsed
// so a failed region can be rolled back.
func (p *setOpParser) attribute(off, idx int) {
	if p.saved != nil {
		if _, seen := p.saved[off]; !seen {
			prev, had := p.out.branchOf[off]
			if !had {
				prev = -1
			}
			p.saved[off] = prev
		}
	}
	p.out.branchOf[off] = idx
}

// setOpElems flattens the item stream into significant elements.
func setOpElems(profile dialect.LexerProfile, q *template.QueryTemplate) ([]soElem, bool) {
	var out []soElem
	depth := 0
	prevDot := false
	var label dialect.NameAfterAS
	for _, it := range q.Items {
		s, isSkel := it.(*template.Skeleton)
		if !isSkel {
			prevDot = false
			label.Reset()
			out = append(out, soElem{item: it, depth: depth, abs: it.Raw().Start})
			continue
		}
		src := []byte(s.Text)
		pos := 0
		for {
			tok, err := profile.NextToken(src, pos)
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
			}
			e := soElem{tok: tok, abs: s.Span.Start + tok.Start, synth: s.Synth, dotted: prevDot, label: label.Next(tok)}
			prevDot = tok.Kind == dialect.KindOther && tok.Text == "."
			if tok.Kind == dialect.KindIdent {
				e.up = dialect.ASCIIUpper(tok.Text)
				e.dotted = e.dotted || qualifies(profile, src, tok.End)
				e.paren = groupOpensParen(profile, src, e.up, tok.End)
			}
			// Square brackets and braces nest like parentheses (nesting).
			n := nesting(tok)
			if n < 0 {
				if depth == 0 {
					return nil, false
				}
				depth--
			}
			e.depth = depth
			if n > 0 {
				depth++
			}
			out = append(out, e)
		}
	}
	return out, depth == 0
}

type setOpParser struct {
	profile dialect.LexerProfile
	elems   []soElem
	i       int
	out     setOpScan
	failed  bool
	// regions are the parenthesized queries found so far, parsed after
	// the flat pass; saved holds the pre-region branchOf owners while a
	// region is being parsed (nil otherwise).
	regions []nestedRegion
	saved   map[int]int
}

func (p *setOpParser) peek() (soElem, bool) {
	if p.i >= len(p.elems) {
		return soElem{}, false
	}
	return p.elems[p.i], true
}

// query parses `[WITH …] operand {setop operand} tail` at paren depth d
// and stops before the ')' closing depth d (or at the statement end).
func (p *setOpParser) query(d int) {
	if e, ok := p.peek(); ok && e.ident("WITH") {
		p.skipWith(d)
	}
	p.operand(d)
	for !p.failed {
		e, ok := p.peek()
		if !ok || e.item != nil || e.depth != d || e.tok.Kind != dialect.KindIdent || e.dotted || !setOpKeywords[e.up] {
			break
		}
		p.i++
		if q, ok := p.peek(); ok && (q.ident("ALL") || q.ident("DISTINCT")) {
			p.i++
		}
		p.operand(d)
	}
	// Set-level tail (only non-empty after a parenthesized operand):
	// everything up to the ')' closing depth d or a statement-level
	// semicolon belongs to no core.
	for ; !p.failed && p.i < len(p.elems); p.i++ {
		e := p.elems[p.i]
		if e.item == nil && (e.depth < d || (e.depth == d && e.tok.Kind == dialect.KindSemicolon)) {
			return
		}
	}
}

// skipWith consumes a WITH clause at depth d: `WITH [RECURSIVE] name
// [(cols)] AS [NOT] [MATERIALIZED] (body) {, …}`.
func (p *setOpParser) skipWith(d int) {
	p.i++ // WITH
	if e, ok := p.peek(); ok && e.ident("RECURSIVE") {
		p.i++
	}
	for {
		// name
		if e, ok := p.peek(); !ok || e.item != nil || (e.tok.Kind != dialect.KindIdent && e.tok.Kind != dialect.KindQuotedIdent) {
			p.failed = true
			return
		}
		p.i++
		// optional column list
		if e, ok := p.peek(); ok && e.item == nil && e.tok.Kind == dialect.KindLParen {
			p.skipParen(d)
		}
		if e, ok := p.peek(); !ok || !e.ident("AS") {
			p.failed = true
			return
		}
		p.i++
		if e, ok := p.peek(); ok && e.ident("NOT") {
			p.i++
		}
		if e, ok := p.peek(); ok && e.ident("MATERIALIZED") {
			p.i++
		}
		if e, ok := p.peek(); !ok || e.item != nil || e.tok.Kind != dialect.KindLParen {
			p.failed = true
			return
		}
		// A query body (not a data-modifying one) is a nested region; a
		// parenthesized body `((SELECT …) UNION …)` is one too.
		if p.startsQuery(p.i + 1) {
			p.regions = append(p.regions, nestedRegion{i: p.i + 1, d: d + 1})
		}
		p.skipParen(d)
		if p.failed {
			return
		}
		if e, ok := p.peek(); ok && e.item == nil && e.depth == d && e.tok.Kind == dialect.KindComma {
			p.i++
			continue
		}
		return
	}
}

// skipParen consumes a '(' at depth d through its matching ')'.
func (p *setOpParser) skipParen(d int) {
	p.i++ // '('
	for ; p.i < len(p.elems); p.i++ {
		e := p.elems[p.i]
		if e.item == nil && e.depth == d && e.tok.Kind == dialect.KindRParen {
			p.i++
			return
		}
	}
	p.failed = true
}

// operand parses one operand at depth d: a parenthesized query or a
// core.
func (p *setOpParser) operand(d int) {
	e, ok := p.peek()
	if !ok || e.item != nil || e.depth != d {
		p.failed = true
		return
	}
	if e.tok.Kind == dialect.KindLParen {
		p.i++
		p.query(d + 1)
		if p.failed {
			return
		}
		if c, ok := p.peek(); !ok || c.item != nil || c.depth != d || c.tok.Kind != dialect.KindRParen {
			p.failed = true
			return
		}
		p.i++
		return
	}
	p.core(d)
}

// core scans one leaf query core at depth d, recording its WHERE
// clause and insertion points.
func (p *setOpParser) core(d int) {
	idx := len(p.out.branches)
	b := &branchScan{whereKwEnd: -1, tailStart: -1, end: -1,
		where: clauseScan{lexOK: true, start: -1, end: -1}}
	p.out.branches = append(p.out.branches, b)
	if e := p.elems[p.i]; e.tok.Kind == dialect.KindIdent {
		b.leadKw = e.up
	}
	var ex *exprScan
	sawFrom := false
	for ; p.i < len(p.elems); p.i++ {
		e := p.elems[p.i]
		if e.item != nil {
			if ex != nil && ex.construct(e.item) {
				b.where = ex.result()
				ex = nil
			}
			if ex == nil && e.depth == d && sawFrom && b.whereKwEnd < 0 && b.tailStart < 0 && whereBoundary(e.item) {
				b.tailStart = e.item.Raw().Start
				ex = omissibleScan(p.profile, e.item)
			}
			b.end = e.item.Raw().End
			continue
		}
		if e.depth < d ||
			(e.depth == d && e.tok.Kind == dialect.KindSemicolon) ||
			(e.depth == d && e.keyword() && setOpKeywords[e.up]) {
			break
		}
		if !e.synth {
			p.attribute(e.abs, idx)
		}
		if e.tok.Kind == dialect.KindLParen && p.startsQuery(p.i+1) {
			p.regions = append(p.regions, nestedRegion{i: p.i + 1, d: e.depth + 1})
		}
		if ex != nil && ex.step(e.tok, e.up, e.abs, e.depth == d, e.dotted, e.paren) {
			b.where = ex.result()
			ex = nil
		}
		if ex == nil && e.depth == d && e.keyword() {
			switch {
			case e.up == "FROM":
				sawFrom = true
			case e.up == "WHERE" && b.whereKwEnd < 0:
				ex = newExprScan(p.profile)
				b.whereKwEnd = e.abs + (e.tok.End - e.tok.Start)
			case sawFrom && b.whereKwEnd < 0 && b.tailStart < 0 && coreTailKeywords[e.up]:
				b.tailStart = e.abs
			}
		}
		b.end = e.abs + (e.tok.End - e.tok.Start)
	}
	if ex != nil {
		b.where = ex.result()
	}
}
