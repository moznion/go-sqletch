package policy

import (
	"fmt"
	"sort"
	"strings"

	"github.com/moznion/go-sqletch/internal/ast"
	"github.com/moznion/go-sqletch/internal/diagnostics"
	"github.com/moznion/go-sqletch/internal/dialect"
	"github.com/moznion/go-sqletch/internal/template"
)

// WovenPolicy records one policy's effect on one query — the input of
// the enforcement pass and the `explain` coverage report.
type WovenPolicy struct {
	Policy *Policy
	// Conjuncts are the scoping conjunct texts (template-space,
	// params as `:name`), one per designated top-level occurrence in
	// document order — whether the weaver inserted them or an
	// identical hand-written conjunct was already present. Empty when
	// the query opted out.
	Conjuncts []string
	// OptedOut records an honored `-- @policy-optout` (the policy
	// would have applied); OptOutReason is its mandatory reason.
	OptedOut     bool
	OptOutReason string
}

// Result is the outcome of weaving one query.
type Result struct {
	// Query is the woven template; it is the input template itself
	// (not a copy) when no policy contributed a conjunct.
	Query *template.QueryTemplate
	Woven []WovenPolicy
	Diags []diagnostics.Diagnostic
}

// Weave applies the policies to one scanned query (design 14 §4):
// it renders the maximal rendering of the unwoven template, parses it
// to learn the statement's relations, and splices unconditional
// scoping conjuncts — into the WHERE clause for ordinary occurrences,
// and into the introducing join's ON clause for occurrences on the
// null-extended side of an outer join (§D2(a): a WHERE conjunct would
// silently turn the outer join into an inner join; the ON conjunct
// preserves the outer row set and scopes only the joined rows). A
// clause whose top level contains OR is wrapped in parentheses first,
// so the appended conjunct always binds above it.
//
// A statement-level set operation (UNION/INTERSECT/EXCEPT) is scoped
// branch by branch (§13): every leaf core is treated like a top-level
// statement — its own WHERE (synthesized when absent), or its own
// join's ON — so a designated read in any branch is scoped where it is
// read. The parser's branch list and the weaver's lexical branch split
// must agree on every designated occurrence, and the woven statement
// must re-parse to the same branch structure; any disagreement is
// SQLETCH125.
//
// On PostgreSQL the same holds for every nested core the parser lists
// (§14, §15) — a non-recursive CTE body, a FROM subquery, or, in a
// SELECT, a WHERE/HAVING subquery — matched to the lexical core scan by
// relation location and re-checked against the re-parsed woven
// statement.
//
// A designated table the weaver cannot scope — a subquery in another
// clause, a WITH RECURSIVE body, a nested position the dialect does not
// support,
// USING/NATURAL join on a null-extended side, guarded join, non-bare
// bound name, conflicting parameter hint — is SQLETCH125: loud and
// incomplete beats silent and incomplete.
//
// A template whose maximal rendering fails to render or parse is
// returned unchanged: the ordinary pipeline diagnostics (SQLETCH100
// and friends) own that failure.
func Weave(profile dialect.LexerProfile, fe dialect.Frontend, pols []Policy, q *template.QueryTemplate) Result {
	if len(pols) == 0 {
		return Result{Query: q}
	}
	maxR, err := ast.Render(profile, q, nil)
	if err != nil {
		return Result{Query: q}
	}
	tree, err := fe.Parse(maxR.SQL)
	if err != nil || tree.StmtCount() != 1 {
		return Result{Query: q}
	}

	rels, nBranches := topRelations(tree)
	may, _ := dialect.RelationFolds(profile)
	w := &weaver{
		profile: profile, may: may, q: q, maxR: maxR, kind: tree.Kind(),
		rels: rels, deep: tree.DeepTables(),
		conflict:  conflictArmOf(tree),
		onInfo:    map[int]*joinOnResult{},
		nBranches: nBranches,
	}
	var overNested []dialect.NestedDML
	w.overread, overNested, _ = overreadDeep(profile, fe, q, w.deep)
	w.nested = append(tree.NestedDML(), overNested...)
	if nBranches > 0 {
		so := scanSetOp(profile, q)
		w.setop = &so
		w.cores = matchCores(rels, so, maxR)
	} else {
		w.where = whereClause(profile, q)
	}

	res := Result{Query: q}
	var whereConjs []whereNeed
	type occAgg struct {
		res   *joinOnResult
		conjs []string
	}
	var onAggs []*occAgg
	onByStart := map[int]*occAgg{}
	for i := range pols {
		p := &pols[i]
		wp, wcs, needs, diags := w.apply(p)
		res.Diags = append(res.Diags, diags...)
		if wp != nil {
			res.Woven = append(res.Woven, *wp)
		}
		whereConjs = append(whereConjs, wcs...)
		for _, n := range needs {
			agg := onByStart[n.res.cs.start]
			if agg == nil {
				agg = &occAgg{res: n.res}
				onByStart[n.res.cs.start] = agg
				onAggs = append(onAggs, agg)
			}
			agg.conjs = append(agg.conjs, n.conj)
		}
	}

	// Assemble the insertions. prio: wrap parens (0) < ON text (1) <
	// WHERE text (2), so an ON conjunct precedes a WHERE clause
	// synthesized at the same statement-end boundary.
	//
	// Every spliced predicate occurrence is parenthesized (design 14
	// §11.6): the predicate text is trusted config but not
	// precedence-neutral — an unparenthesized `p OR q` would capture the
	// query's own conjuncts under the OR's right arm (leak-shaped), and
	// a predicate carrying a depth-0 AND of its own would
	// AND-split into several segments the enforcement matcher could
	// never re-assemble. `(p OR q)` and `(a AND b)` are each exactly one
	// depth-0 conjunct with fixed precedence.
	var ins []insertion
	seq := 0
	add := func(off, prio int, text string) {
		ins = append(ins, insertion{off: off, prio: prio, seq: seq, text: text})
		seq++
	}
	for _, agg := range onAggs {
		joined := joinParenthesized(profile, agg.conjs)
		if agg.res.cs.hasOR {
			add(agg.res.cs.start, 0, "(")
			add(agg.res.cs.end, 1, ") AND "+joined)
		} else {
			add(agg.res.cs.end, 1, " AND "+joined)
		}
	}
	// WHERE conjuncts, grouped by branch (-1 = the whole statement) in
	// first-need order; within a branch, policy declaration order.
	var branchOrder []int
	byBranch := map[int][]string{}
	for _, n := range whereConjs {
		if _, seen := byBranch[n.branch]; !seen {
			branchOrder = append(branchOrder, n.branch)
		}
		byBranch[n.branch] = append(byBranch[n.branch], n.conj)
	}
	for _, b := range branchOrder {
		joined := joinParenthesized(profile, byBranch[b])
		// The statement's own WHERE slot, or (inside a set operation) the
		// branch core's — the same four cases either way.
		whereKwEnd, tailStart, end, where := q.WhereKwEnd, q.TailStart, q.StmtEnd, w.where
		if b >= 0 {
			bs := w.setop.branches[w.cores.lexOf[b]]
			whereKwEnd, tailStart, end, where = bs.whereKwEnd, bs.tailStart, bs.end, bs.where
		}
		switch {
		case whereKwEnd >= 0 && where.hasOR:
			add(whereKwEnd, 2, " "+joined+" AND")
			add(where.start, 2, "(")
			add(where.end, 2, ")")
		case whereKwEnd >= 0:
			add(whereKwEnd, 2, " "+joined+" AND")
		case tailStart >= 0:
			lead := ""
			if joinsTextBefore(profile, q, tailStart) {
				lead = " "
			}
			add(tailStart, 2, lead+"WHERE "+joined+" ")
		case end >= 0:
			add(end, 2, " WHERE "+joined)
		}
	}
	if len(ins) == 0 {
		return res
	}

	woven := splice(q, ins)
	registerParams(woven, res.Woven)
	if nBranches > 0 {
		whereCores := map[int]bool{}
		for _, b := range branchOrder {
			whereCores[b] = true
		}
		if d, ok := w.verifySetOpWeave(fe, woven, res.Woven, whereCores); !ok {
			return Result{Query: q, Diags: append(res.Diags, d)}
		}
	}
	res.Query = woven
	return res
}

// joinsTextBefore reports whether a WHERE synthesized at off would join
// the last token in front of it. Only a clause construct can stand
// directly behind a name (`orders o@order-by(…)`): it composes a newline
// of its own, which then comes after the WHERE.
func joinsTextBefore(profile dialect.LexerProfile, q *template.QueryTemplate, off int) bool {
	for _, it := range q.Items {
		if s, ok := it.(*template.Skeleton); ok && !s.Synth && s.Span.End == off {
			return template.WordWouldJoin(profile, s.Text)
		}
	}
	return false
}

// whereNeed is one conjunct destined for a WHERE clause: the
// statement's (branch -1) or one set-operation branch core's.
type whereNeed struct {
	branch int
	conj   string
}

// topRel is one scoped relation occurrence: a FROM/target relation of
// the statement, of one set-operation branch core, or of one nested
// core (a CTE body, a FROM subquery or a WHERE/HAVING subquery, design
// 14 §14, §15). branch is the
// occurrence's core index (-1 for the statement itself when it has a
// single core and no nested cores); nested marks a nested core's.
type topRel struct {
	dialect.RelRef
	branch int
	nested bool
}

// topRelations returns the statement's scoped relation occurrences and
// its core count (0 when the statement is a single core with no nested
// cores — the pre-§13 whole-statement path). Otherwise the occurrences
// are tagged with their core: the statement's own cores first (itself,
// or its set-operation branches — the whole-statement Relations() is
// meaningless inside a set operation: PostgreSQL/MySQL report none,
// SQLite the first core's only), then Tree.NestedCores. Shared by
// Weave and Enforce so both read the same occurrences.
func topRelations(tree dialect.Tree) ([]topRel, int) {
	cores, nTop := coreTrees(tree)
	if cores == nil {
		rels := tree.Relations()
		out := make([]topRel, len(rels))
		for i, r := range rels {
			out[i] = topRel{RelRef: r, branch: -1}
		}
		return out, 0
	}
	var out []topRel
	for i, c := range cores {
		for _, r := range c.Relations() {
			out = append(out, topRel{RelRef: r, branch: i, nested: i >= nTop})
		}
	}
	return out, len(cores)
}

// coreTrees lists the statement's cores in topRelations' index order —
// its own cores (itself, or its set-operation branches; nTop of them),
// then Tree.NestedCores — or nil for a single-core statement with no
// nested cores.
func coreTrees(tree dialect.Tree) (cores []dialect.Tree, nTop int) {
	nested := tree.NestedCores()
	bs := tree.SetOpBranches()
	if bs == nil && nested == nil {
		return nil, 0
	}
	if bs == nil {
		bs = []dialect.Tree{tree}
	}
	return append(append([]dialect.Tree{}, bs...), nested...), len(bs)
}

// coreMatch is the agreement between the parser's cores and the lexical
// core scan (design 14 §14.3), established by relation location rather
// than by index — the lexical scan also finds sublink cores the parser
// does not list.
type coreMatch struct {
	// lexOf maps a parser core index to the lexical core holding every
	// one of its located relations; absent when they are not all in one
	// lexical core (or none could be located).
	lexOf map[int]int
	// owners counts, per lexical core, the distinct parser cores with a
	// located relation in it.
	owners map[int]int
}

// matchCores attributes every located relation to the innermost
// lexical core holding its name token. A relation whose token is not
// in any core (a guarded join's, inside a construct body) contributes
// nothing; the occurrence loop refuses a designated one on its own.
func matchCores(rels []topRel, so setOpScan, maxR ast.Rendering) coreMatch {
	m := coreMatch{lexOf: map[int]int{}, owners: map[int]int{}}
	if !so.ok {
		return m
	}
	seen := map[int]map[int]bool{} // parser core -> lexical cores
	for _, r := range rels {
		if r.Loc < 0 {
			continue
		}
		tOff, synth := maxR.Map.ToTemplate(r.Loc)
		if synth {
			continue
		}
		li, found := so.branchOf[tOff]
		if !found {
			continue
		}
		if seen[r.branch] == nil {
			seen[r.branch] = map[int]bool{}
		}
		seen[r.branch][li] = true
	}
	for core, lex := range seen {
		for li := range lex {
			m.owners[li]++
			if len(lex) == 1 {
				m.lexOf[core] = li
			}
		}
	}
	return m
}

// locate reports the lexical core a designated occurrence may be scoped
// in: the occurrence's own token lies in it, its parser core maps to it
// alone, and no other parser core has a relation there. Anything less
// is a disagreement between the two views.
func (m coreMatch) locate(r topRel, so setOpScan, maxR ast.Rendering) (int, bool) {
	if !so.ok || r.Loc < 0 {
		return 0, false
	}
	tOff, synth := maxR.Map.ToTemplate(r.Loc)
	if synth {
		return 0, false
	}
	li, found := so.branchOf[tOff]
	if !found {
		return 0, false
	}
	if mapped, ok := m.lexOf[r.branch]; !ok || mapped != li || m.owners[li] != 1 {
		return 0, false
	}
	return li, true
}

// verifySetOpWeave re-parses the woven maximal rendering of a
// multi-core statement and requires the same core structure: the same
// cores, each with the same relations. Every insertion lands inside one
// core's WHERE/ON slot, so this can only fail if the lexical split
// mis-placed one — which must surface as SQLETCH125, never as a woven
// statement of a different shape.
//
// It also asks the PARSER where the woven WHERE conjuncts landed
// (design 14 §14.3): exactly the cores in whereCores must have a
// top-level WHERE conjunct located in woven (synthesized) text. A
// conjunct the lexical split put into the wrong core — an enclosing
// core, because a nested query went unrecognized — shows up as a woven
// conjunct in a core that should have none and as none in the core
// that needed it; either is a refusal, whatever the lexical views
// agreed on.
func (w *weaver) verifySetOpWeave(fe dialect.Frontend, woven *template.QueryTemplate, wps []WovenPolicy, whereCores map[int]bool) (diagnostics.Diagnostic, bool) {
	name := ""
	for _, wp := range wps {
		if !wp.OptedOut && len(wp.Conjuncts) > 0 {
			name = wp.Policy.Name
			break
		}
	}
	bad := func() (diagnostics.Diagnostic, bool) {
		return diagnostics.Errorf(diagnostics.CodePolicyUnweavable, w.q.HeaderSpan,
			"policy %q applies to this query but cannot be woven: the set operation's branches could not be scoped without changing the statement's structure", name).
			WithHint("opt out explicitly with `-- @policy-optout: %s (reason)` or restructure the query", name), false
	}
	r, err := ast.Render(w.profile, woven, nil)
	if err != nil {
		return bad()
	}
	tree, err := fe.Parse(r.SQL)
	if err != nil || tree.StmtCount() != 1 {
		return bad()
	}
	got, n := topRelations(tree)
	if n != w.nBranches || len(got) != len(w.rels) {
		return bad()
	}
	for i := range got {
		if got[i].branch != w.rels[i].branch || got[i].Table != w.rels[i].Table || got[i].Alias != w.rels[i].Alias {
			return bad()
		}
	}
	cores, _ := coreTrees(tree)
	for i, c := range cores {
		wovenConj := false
		for _, loc := range c.TopConjunctLocs() {
			if loc < 0 {
				continue
			}
			if _, synth := r.Map.ToTemplate(loc); synth {
				wovenConj = true
				break
			}
		}
		if wovenConj != whereCores[i] {
			return bad()
		}
	}
	return diagnostics.Diagnostic{}, true
}

// joinParenthesized joins conjunct texts into splice-ready SQL, each
// occurrence wrapped in its own parentheses (see the assembly comment
// in Weave). A predicate that ends in a line comment gets a newline, or
// the comment would take in the closing parenthesis and the query text
// behind it.
func joinParenthesized(profile dialect.LexerProfile, conjs []string) string {
	wrapped := make([]string, len(conjs))
	for i, c := range conjs {
		wrapped[i] = "(" + dialect.CloseLineComment(profile, c) + ")"
	}
	return strings.Join(wrapped, " AND ")
}

// onNeed is one conjunct destined for one join's ON clause.
type onNeed struct {
	res  *joinOnResult
	conj string
}

type weaver struct {
	profile dialect.LexerProfile
	// may is the profile's "may" relation key; designation and every
	// per-table count key on it (Policy.designates).
	may  func(string) string
	q    *template.QueryTemplate
	maxR ast.Rendering
	kind dialect.StmtKind
	rels []topRel
	deep []dialect.TableRef
	// nBranches is the core count (0 for a single-core statement with no
	// nested cores, design 14 §14); setop is the lexical core split and
	// cores its agreement with the parser's, set exactly when
	// nBranches > 0.
	nBranches int
	setop     *setOpScan
	cores     coreMatch
	// conflict reports a statement whose conflict handling modifies
	// existing rows (ON CONFLICT DO UPDATE, MySQL ON DUPLICATE KEY
	// UPDATE / REPLACE, SQLite INSERT/UPDATE OR REPLACE) — refused on a
	// designated target (audit-12 M10, F10, F17).
	conflict conflictArm
	// nested is every data-modifying statement nested inside this one
	// (PostgreSQL wCTEs), in the maximal rendering or any non-maximal
	// verified rendering — refused on a designated target whose kind
	// the policy covers (finding F9, owner decision 2026-10-21).
	nested []dialect.NestedDML

	// overread is the set of base-table names, keyed by the profile's
	// "may" relation key, that some
	// non-maximal verified rendering reads more often than the maximal
	// rendering does — a designated read living only in a non-first
	// @choose alternative or an @order-by @default body, invisible to
	// the maximal rendering the weaver scopes from. Any policy
	// designating such a name is refused (SQLETCH125): it cannot be
	// woven and must not ship unscoped.
	overread map[string]bool

	where  clauseScan            // the statement's WHERE (outside a set operation)
	onInfo map[int]*joinOnResult // keyed by relation template offset
}

// applicability is the shared answer to "would this policy bite this
// query?" — computed identically by the weaver and the enforcement
// pass so they can never disagree.
type applicability struct {
	topOcc []topRel // designated top-level occurrences the policy governs, document order
	hidden bool     // designated occurrences beyond the top level
	active bool     // the policy applies to this query at all
	// nestedHit is the first nested data-modifying statement (a
	// PostgreSQL wCTE body) whose target the policy designates and
	// whose kind it covers — nil when there is none. Its presence makes
	// the policy active regardless of the outer kind, and it is never
	// weavable (SQLETCH125; Enforce: SQLETCH124).
	nestedHit *dialect.NestedDML
	// nestedRead is the first designated table that a nested UPDATE or
	// DELETE reads under a policy that governs that statement's reads but
	// not the outer one's (those are hidden); "" when there is none. It is
	// never weavable, like nestedHit, and nestedReader is the statement.
	nestedRead   string
	nestedReader *dialect.NestedDML
}

// coversNested reports whether the policy covers a nested DML's kind:
// a nested UPDATE/DELETE by its own kind, a nested upsert (ON CONFLICT
// DO UPDATE) as an update — the M10 rule — and a plain nested INSERT
// never (no rows are filtered).
func (p *Policy) coversNested(d dialect.NestedDML) bool {
	switch d.Kind {
	case dialect.StmtInsert:
		return d.Upsert && p.appliesTo(dialect.StmtUpdate)
	case dialect.StmtUpdate, dialect.StmtDelete:
		return p.appliesTo(d.Kind)
	}
	return false
}

// conflictArm describes how a statement's conflict handling touches an
// EXISTING row (audit-12 M10, security findings F10/F17): update = the
// row is rewritten (ON CONFLICT DO UPDATE, ON DUPLICATE KEY UPDATE,
// REPLACE); del = the row is deleted (MySQL REPLACE and SQLite's REPLACE
// algorithm delete the colliding row). DO NOTHING / INSERT IGNORE /
// OR IGNORE touch nothing.
type conflictArm struct {
	update bool
	del    bool
}

func conflictArmOf(tree dialect.Tree) conflictArm {
	c := conflictArm{update: tree.HasConflictUpdate()}
	if cd, ok := tree.(dialect.ConflictDeleter); ok {
		c.del = cd.HasConflictDelete()
	}
	return c
}

// governedBy reports whether policy p governs the row modification this
// conflict arm performs: a rewrite is an update-shaped modification, a
// deletion a delete-shaped one, so either covered kind makes it bite.
// Each arm answers only to its own kind — ON DUPLICATE KEY UPDATE / DO
// UPDATE never
// deletes, so a delete-only policy leaves it alone.
func (c conflictArm) governedBy(p *Policy) bool {
	return (c.update && p.appliesTo(dialect.StmtUpdate)) ||
		(c.del && p.appliesTo(dialect.StmtDelete))
}

// construct names the conflict statement form for diagnostics.
func (c conflictArm) construct() string {
	if c.del {
		return "REPLACE (which deletes the colliding row before inserting)"
	}
	return "INSERT … ON CONFLICT DO UPDATE (upsert)"
}

// updateConflictTarget returns the target of an UPDATE whose conflict
// handling deletes OTHER rows (SQLite UPDATE OR REPLACE, F17) when that
// target is designated and p governs the deletion. The woven WHERE
// scopes only the rows the UPDATE selects; the REPLACE deletes whichever
// row the new values collide with — any tenant's — so the statement
// cannot be woven. The target is the first top-level relation (an
// UPDATE … FROM source cannot be a REPLACE victim).
func updateConflictTarget(p *Policy, may func(string) string, kind dialect.StmtKind, rels []topRel, conflict conflictArm) (topRel, bool) {
	if kind != dialect.StmtUpdate || !conflict.del || len(rels) == 0 ||
		rels[0].Table == "" || !p.designates(may, rels[0].Table) || !conflict.governedBy(p) {
		return topRel{}, false
	}
	return rels[0], true
}

func analyzeApplicability(p *Policy, may func(string) string, kind dialect.StmtKind, rels []topRel, deep []dialect.TableRef, conflict conflictArm, nested []dialect.NestedDML) applicability {
	var a applicability
	// A data-modifying CTE modifies rows under its OWN kind, whatever
	// the outer statement is (finding F9, owner decision 2026-10-21):
	// keying only on the outer kind let `WITH d AS (DELETE FROM t …)
	// INSERT …` escape an `applies_to: [update, delete]` policy.
	for i := range nested {
		if d := nested[i]; d.Table != "" && p.designates(may, d.Table) && p.coversNested(d) {
			a.nestedHit = &nested[i]
			break
		}
	}
	// What it reads decides which rows it writes, so a read answers to
	// its kind like one in a top-level UPDATE/DELETE (design 14 §D6).
	if !p.governsReads(kind) {
		for i := range nested {
			if !p.governsReads(nested[i].Kind) {
				continue
			}
			for _, r := range nested[i].Reads {
				if a.nestedRead == "" && p.designates(may, r.Name) {
					a.nestedRead, a.nestedReader = r.Name, &nested[i]
				}
			}
		}
	}
	topCount := map[string]int{}
	for _, r := range rels {
		if r.Table != "" && p.designates(may, r.Table) {
			// An INSERT's only occurrence is its target, judged below.
			if kind == dialect.StmtInsert || p.appliesTo(kind) || !r.DMLTarget && p.governsReads(kind) {
				a.topOcc = append(a.topOcc, r)
			}
			topCount[may(r.Table)]++
		}
	}
	for _, tr := range deep {
		if p.designates(may, tr.Name) {
			topCount[may(tr.Name)]--
		}
	}
	for _, n := range topCount {
		if n < 0 {
			a.hidden = true
		}
	}
	if kind == dialect.StmtInsert {
		// The INSERT target is never a weave target (no rows are
		// filtered); only a read inside an INSERT … SELECT body bites,
		// and only when the policy covers reads (design 14 §D6). One
		// exception (owner decision 2026-08-21, audit-12 M10): an
		// INSERT … ON CONFLICT DO UPDATE on a designated target MODIFIES
		// rows like an UPDATE — the policy is active (to be REFUSED in
		// apply/Enforce) when it covers updates and the target is
		// designated. MySQL REPLACE (F10) and SQLite's REPLACE algorithm
		// (F17) delete the colliding row, so they are also governed by
		// delete coverage (conflictArm.governedBy).
		a.active = (a.hidden && p.governsReads(kind)) ||
			(len(a.topOcc) > 0 && conflict.governedBy(p))
	} else {
		// UPDATE OR REPLACE on a designated target is active (to be
		// REFUSED) under delete coverage alone, too (F17).
		_, conflictTarget := updateConflictTarget(p, may, kind, rels, conflict)
		a.active = len(a.topOcc) > 0 || (a.hidden && p.governsReads(kind)) || conflictTarget
	}
	if a.nestedHit != nil || a.nestedRead != "" {
		a.active = true
	}
	return a
}

// namedRelations is what one rendering names: its relations
// (Tree.DeepTables) and its data-modifying CTEs (Tree.NestedDML).
type namedRelations struct {
	deep   []dialect.TableRef
	nested []dialect.NestedDML
}

// overreadDeep returns the set of base-table names, keyed by the
// profile's "may" relation key, that some
// non-maximal verified rendering reads more often than the maximal
// rendering does. Only @choose alternatives and @order-by @default
// bodies can introduce such a read: an @in arity-0 rendering emits a
// table-free placeholder and an empty @filter-tree emits TRUE, so
// neither adds a base-table reference the maximal rendering lacks. The
// maximal rendering itself provides the baseline (maxDeep).
//
// Candidate renderings are materialised and discarded one at a time, so
// peak memory is a single rendering regardless of the (linear) rendering
// count — the SQLETCH302 shape cap guards the simultaneous Renderings
// set, which this scan never builds. A rendering that fails to render or
// parse is skipped: the ordinary pipeline diagnostics own that failure,
// and an unparseable alternative cannot ship valid unscoped SQL.
//
// The second result is every nested data-modifying statement those
// renderings carry (Tree.NestedDML, in rendering order): a wCTE living
// only in a non-first @choose alternative must be refused like one in
// the maximal rendering (finding F9).
//
// The third is what each of those renderings names: one can name another
// schema's relation under a name the maximal rendering also has.
func overreadDeep(profile dialect.LexerProfile, fe dialect.Frontend, q *template.QueryTemplate, maxDeep []dialect.TableRef) (map[string]bool, []dialect.NestedDML, []namedRelations) {
	may, _ := dialect.RelationFolds(profile)
	base := map[string]int{}
	for _, tr := range maxDeep {
		base[may(tr.Name)]++
	}
	over := map[string]bool{}
	var nested []dialect.NestedDML
	var refs []namedRelations
	note := func(r ast.Rendering, err error) {
		if err != nil {
			return
		}
		t, perr := fe.Parse(r.SQL)
		if perr != nil || t.StmtCount() != 1 {
			return
		}
		dml := t.NestedDML()
		nested = append(nested, dml...)
		cur := map[string]int{}
		deep := t.DeepTables()
		refs = append(refs, namedRelations{deep, dml})
		for _, tr := range deep {
			cur[may(tr.Name)]++
		}
		for name, cnt := range cur {
			if cnt > base[name] {
				over[name] = true
			}
		}
	}

	chooseIdx, orderCount := 0, 0
	for _, it := range q.Items {
		switch c := it.(type) {
		case *template.Choose:
			n := len(c.Cases)
			if c.Default != nil {
				n++
			}
			for ord := 1; ord < n; ord++ {
				r, err := ast.Render(profile, q, ast.CaseSelection{chooseIdx: ord})
				note(r, err)
			}
			chooseIdx++
		case *template.OrderBy:
			orderCount++
		}
	}
	if orderCount > 0 {
		orderIdx := 0
		for _, it := range q.Items {
			o, ok := it.(*template.OrderBy)
			if !ok {
				continue
			}
			if o.Default != nil {
				orders := make(ast.OrderSelection, orderCount)
				orders[orderIdx] = []uint8{} // empty non-nil = @default body
				r, err := ast.RenderShape(profile, q, ^uint64(0), nil, orders, nil)
				note(r, err)
			}
			orderIdx++
		}
	}
	if len(over) == 0 {
		return nil, nested, refs
	}
	return over, nested, refs
}

// designatedOverread returns, in sorted order, the overread table names
// a policy designates — the designated reads that live only in a
// non-maximal rendering. It is empty unless the policy governs the
// statement's reads (governsReads).
func designatedOverread(p *Policy, may func(string) string, over map[string]bool, kind dialect.StmtKind) []string {
	if len(over) == 0 {
		return nil
	}
	if !p.governsReads(kind) {
		return nil
	}
	var out []string
	for name := range over {
		if p.designates(may, name) {
			out = append(out, name)
		}
	}
	sort.Strings(out)
	return out
}

// optOutFor returns the query's first opt-out naming the policy.
func optOutFor(q *template.QueryTemplate, name string) (template.PolicyOptOut, bool) {
	for _, o := range q.PolicyOptOuts {
		if o.Policy == name {
			return o, true
		}
	}
	return template.PolicyOptOut{}, false
}

// applyFor returns the query's first `-- @policy-apply` naming the
// policy. It is the affirmative mirror of optOutFor; unlike an
// opt-out it changes nothing about weaving (design 14 §12.2).
func applyFor(q *template.QueryTemplate, name string) (template.PolicyApply, bool) {
	for _, a := range q.PolicyApplies {
		if a.Policy == name {
			return a, true
		}
	}
	return template.PolicyApply{}, false
}

// relTemplateOff maps a relation's rendered location to its template
// offset; ok is false when the dialect exposes no offset or the
// location maps into synthesized text.
func (w *weaver) relTemplateOff(r dialect.RelRef) (int, bool) {
	if r.Loc < 0 {
		return 0, false
	}
	tOff, synth := w.maxR.Map.ToTemplate(r.Loc)
	if synth {
		return 0, false
	}
	return tOff, true
}

// joinOnFor memoizes the ON-clause scan per relation occurrence.
func (w *weaver) joinOnFor(relOff int, ownJoin dialect.JoinType) *joinOnResult {
	if res, ok := w.onInfo[relOff]; ok {
		return res
	}
	res := joinOn(w.profile, w.q, relOff, ownJoin)
	w.onInfo[relOff] = &res
	return &res
}

// apply runs one policy against the query. It returns the coverage
// record (nil when the policy does not touch the query), the WHERE
// conjuncts to insert, the ON-clause needs, and diagnostics.
//
// The policy's `require_annotation` obligation (design 14 §12) is
// checked here, around the weave rather than inside it: an
// unannotated query is still woven, and SQLETCH127 is reported
// alongside whatever the weave itself produced. Emitting the
// diagnostic INSTEAD of the conjunct would make a query that fails
// the requirement fail UNSCOPED, putting the safe direction at the
// mercy of every caller honoring the error.
func (w *weaver) apply(p *Policy) (*WovenPolicy, []whereNeed, []onNeed, []diagnostics.Diagnostic) {
	a := analyzeApplicability(p, w.may, w.kind, w.rels, w.deep, w.conflict, w.nested)
	over := designatedOverread(p, w.may, w.overread, w.kind)
	if !a.active && len(over) == 0 {
		return nil, nil, nil, nil
	}
	wp, conjuncts, needs, diags := w.applyActive(p, a, over)
	// Appended last so the structural refusal (SQLETCH125) reads
	// first: restructuring or opting out is the author's next move,
	// and an opt-out discharges this obligation as a side effect.
	if d, ok := w.annotationObligation(p); ok {
		diags = append(diags, d)
	}
	return wp, conjuncts, needs, diags
}

// annotationObligation reports the policy's unmet `require_annotation`
// demand for this query. The caller has already established that the
// policy applies — §12.3: the obligation keys on exactly the
// applicability predicate SQLETCH126 uses, so a query can never be
// obliged to annotate and simultaneously forbidden from doing so.
func (w *weaver) annotationObligation(p *Policy) (diagnostics.Diagnostic, bool) {
	if !p.RequireAnnotation {
		return diagnostics.Diagnostic{}, false
	}
	if _, ok := applyFor(w.q, p.Name); ok {
		return diagnostics.Diagnostic{}, false
	}
	if _, ok := optOutFor(w.q, p.Name); ok {
		return diagnostics.Diagnostic{}, false
	}
	return diagnostics.Errorf(diagnostics.CodePolicyUnannotated, w.q.HeaderSpan,
		"policy %q applies to this query and is declared `require_annotation: true`, so the query must say so: it is scoped either way, but the template must record which",
		p.Name).
		WithHint("add `-- @policy-apply: %s` to acknowledge the scoping, or `-- @policy-optout: %s (reason)` to exempt this query", p.Name, p.Name), true
}

// applyActive is apply's body for a policy that does touch the query.
func (w *weaver) applyActive(p *Policy, a applicability, over []string) (*WovenPolicy, []whereNeed, []onNeed, []diagnostics.Diagnostic) {
	// An honored opt-out suppresses weaving and the unweavable
	// diagnostics alike; an opt-out on a query the policy does not
	// touch is SQLETCH126, owned by the enforcement pass.
	if o, ok := optOutFor(w.q, p.Name); ok {
		return &WovenPolicy{Policy: p, OptedOut: true, OptOutReason: o.Reason}, nil, nil, nil
	}
	fail := func(d diagnostics.Diagnostic) (*WovenPolicy, []whereNeed, []onNeed, []diagnostics.Diagnostic) {
		return nil, nil, nil, []diagnostics.Diagnostic{d}
	}
	// A designated table read only in a non-maximal rendering — a
	// non-first @choose alternative or an @order-by @default body — is
	// invisible to the maximal rendering the weaver scopes from, so no
	// spliced WHERE conjunct reaches it. Refuse rather than ship it
	// completely unscoped (a silent tenant-scoping leak); this holds
	// whether or not the policy also bites the maximal rendering.
	if len(over) > 0 {
		return fail(w.unweavable(p, w.q.HeaderSpan,
			fmt.Sprintf("designated table %q is read only inside a non-first @choose alternative or an @order-by @default body, a rendering the weaver cannot see or scope (it works from the maximal rendering)", over[0])))
	}
	if d := a.nestedHit; d != nil {
		// A data-modifying CTE body modifies rows of a designated table,
		// but sqletch weaves only top-level positions (D6): refuse it
		// whatever the outer kind (finding F9, owner decision 2026-10-21).
		return fail(w.unweavable(p, w.q.HeaderSpan,
			fmt.Sprintf("designated table %q is the target of a data-modifying CTE (%s inside WITH), which modifies rows sqletch cannot scope", d.Table, nestedDMLVerb(*d))))
	}
	if a.nestedRead != "" {
		return fail(w.unweavable(p, w.q.HeaderSpan,
			fmt.Sprintf("designated table %q is read by a data-modifying CTE (%s inside WITH); the rows it returns decide which rows are written, and sqletch cannot scope that read", a.nestedRead, nestedDMLVerb(*a.nestedReader))))
	}
	if w.kind == dialect.StmtInsert {
		if len(a.topOcc) > 0 && w.conflict.governedBy(p) {
			// An INSERT … ON CONFLICT DO UPDATE (MySQL: ON DUPLICATE KEY
			// UPDATE) on a designated target modifies rows on a conflict,
			// but the DO UPDATE arm cannot carry a woven WHERE that scopes
			// the conflict — a cross-tenant unique-key collision could
			// overwrite another tenant's row. Refuse (owner decision
			// 2026-08-21, audit-12 M10). MySQL REPLACE (F10) and SQLite's
			// REPLACE algorithm (F17) delete the colliding row — any
			// tenant's — the same way.
			return fail(w.unweavable(p, w.relSpan(a.topOcc[0].RelRef),
				fmt.Sprintf("table %q is the target of an %s; its conflict handling modifies an existing row but cannot carry a scoping conjunct, so the statement cannot be woven", a.topOcc[0].Table, w.conflict.construct())))
		}
		return fail(w.unweavable(p, w.q.HeaderSpan,
			"a designated table is read inside this INSERT's SELECT body, which sqletch cannot scope"))
	}
	if tgt, ok := updateConflictTarget(p, w.may, w.kind, w.rels, w.conflict); ok {
		// SQLite UPDATE OR REPLACE (F17): the woven WHERE would scope the
		// rows the UPDATE selects, but the REPLACE deletes whichever row
		// the new values collide with — another tenant's included.
		return fail(w.unweavable(p, w.relSpan(tgt.RelRef),
			fmt.Sprintf("table %q is the target of an UPDATE OR REPLACE; its conflict handling deletes whichever row the new values collide with, which no scoping conjunct reaches, so the statement cannot be woven", tgt.Table)))
	}
	if a.hidden {
		return fail(w.unweavable(p, w.q.HeaderSpan,
			"a designated table appears inside a subquery or CTE body sqletch cannot scope (a subquery outside a WHERE/HAVING clause, an ARRAY subquery, a WITH RECURSIVE body, or a nested position this dialect or statement kind does not support)"))
	}
	hasPlaceholder := p.hasPlaceholder(w.profile)
	if !hasPlaceholder {
		for _, occ := range a.topOcc {
			if occ.nested {
				// §14.1: with no relation reference, an unqualified column
				// inside a CTE body, (LATERAL) FROM subquery or sublink may resolve to
				// an outer or a different relation than the designated one.
				return fail(w.unweavable(p, w.relSpan(occ.RelRef),
					fmt.Sprintf("table %q is read inside a CTE body or subquery, where a predicate without a `{}` placeholder cannot be bound to it", occ.Table)))
			}
		}
	}
	if w.setop != nil {
		if d, ok := w.checkSetOpOccurrences(p, a); !ok {
			return fail(d)
		}
	}

	// Occurrence checks (design 14 §D1/D2/D5, §11.2, §11.3), and the
	// WHERE-vs-ON split: a null-extended outer-join occurrence is
	// scoped in its own join's ON clause (§D2(a)).
	var whereOcc []topRel
	var onOcc []struct {
		rel topRel
		res *joinOnResult
	}
	for _, occ := range a.topOcc {
		r := occ.RelRef
		switch {
		case w.guardedAt(r.Loc):
			return fail(w.unweavable(p, w.relSpan(r),
				fmt.Sprintf("table %q is introduced by a guarded (@if-present) join and cannot be unconditionally scoped", r.Table)))
		case !bareIdentRe.MatchString(boundName(r)):
			return fail(w.unweavable(p, w.relSpan(r),
				fmt.Sprintf("the name bound to the predicate placeholder (%q) is not a bare identifier", boundName(r))))
		case columnAliasWhy(r) != "":
			return fail(w.unweavable(p, w.relSpan(r), columnAliasWhy(r)).
				WithHint("%s, or opt out explicitly with `-- @policy-optout: %s (reason)`", columnAliasHint(r), p.Name))
		case hasPlaceholder && r.JoinAliasHidden:
			return fail(w.unweavable(p, w.relSpan(r), joinAliasWhy(r.Table, boundName(r))).
				WithHint("%s, or opt out explicitly with `-- @policy-optout: %s (reason)`", joinAliasHint, p.Name))
		case hasPlaceholder && unquotedFoldChanges(w.profile, boundName(r)):
			return fail(w.unweavable(p, w.relSpan(r), foldChangeWhy(boundName(r))).
				WithHint("%s, or opt out explicitly with `-- @policy-optout: %s (reason)`", foldChangeHint, p.Name))
		case r.NullableSide:
			relOff, ok := w.relTemplateOff(r)
			if !ok {
				return fail(w.unweavable(p, w.relSpan(r),
					fmt.Sprintf("table %q sits on the null-extended side of an outer join, and its reference cannot be located in the template", r.Table)))
			}
			res := w.joinOnFor(relOff, r.Join)
			if res.found && res.unreadable != "" {
				return fail(w.unweavable(p, w.relSpan(r),
					fmt.Sprintf("table %q sits on the null-extended side of an outer join, and the end of that join's ON expression cannot be determined: %s; a conjunct in the wrong place would leak other rows", r.Table, res.unreadable)))
			}
			if res.found && !res.cs.lexOK {
				return fail(w.unweavable(p, w.relSpan(r),
					fmt.Sprintf("table %q sits on the null-extended side of an outer join whose ON expression could not be read (an unbalanced CASE … END, a CASE arm keyword outside a CASE, or a construct inside a CASE arm), so its top-level conjuncts are unknown", r.Table)))
			}
			if !res.found || !res.cs.lexOK || res.cs.start < 0 {
				return fail(w.unweavable(p, w.relSpan(r),
					fmt.Sprintf("table %q sits on the null-extended side of a join with no ON expression to extend (USING/NATURAL/comma join); rewrite it with an explicit ON", r.Table)))
			}
			if res.unprovable != "" {
				return fail(w.unweavable(p, w.relSpan(r),
					fmt.Sprintf("table %q sits on the null-extended side of an outer join, but the ON expression that scopes it cannot be determined: %s; a conjunct in the wrong ON would leak other rows or drop null-extended ones", r.Table, res.unprovable)).
					WithHint("write every join with its own explicit ON (`JOIN … ON TRUE` in place of `CROSS JOIN`, `LEFT JOIN` in place of `RIGHT JOIN`), or opt out explicitly with `-- @policy-optout: %s (reason)`", p.Name))
			}
			if res.wrongJoin {
				// The located ON does not belong to the join that
				// null-extends this occurrence (a FULL join preserves both
				// sides, or the table is on the preserved side of its own
				// outer join and null-extended farther out). Weaving there
				// would silently leak the designated table's own rows;
				// refuse rather than ship a leak the SQLETCH124 pass would
				// (correctly) then also reject.
				return fail(w.unweavable(p, w.relSpan(r),
					fmt.Sprintf("table %q is null-extended by an outer join whose ON clause cannot scope its own rows (a FULL join preserves both sides, or the table is on the preserved side of its own join and null-extended by an enclosing join); a WHERE conjunct would turn the join inner and an ON conjunct on the wrong join would leak", r.Table)))
			}
			onOcc = append(onOcc, struct {
				rel topRel
				res *joinOnResult
			}{occ, res})
		default:
			whereOcc = append(whereOcc, occ)
		}
	}

	// Parameter-role agreement (design 14 §11.4): the policy's name is
	// free, or a plain value parameter of the query. Reject loudly
	// instead of weaving a bind the query's own use of the name gives
	// another type or makes optional (policyParamRoleConflict; Enforce
	// applies the same rule to a hand-written conjunct).
	if why := policyParamRoleConflict(w.q, p.ParamName); why != "" {
		return fail(w.unweavable(p, paramDeclSpan(w.q, p.ParamName), why).
			WithHint("%s", paramRoleHint(p)))
	}

	// Parameter-hint agreement (design 14 §11.4).
	if p.ParamName != "" && p.ParamType != "" {
		if h, ok := w.q.TypeHints[p.ParamName]; ok && !asciiEqualFold(dialect.ASCIITrimSpace(h.SQLType), p.ParamType) {
			return fail(w.unweavable(p, h.Span,
				fmt.Sprintf("the query hints parameter %q as %q, but the policy declares %q", p.ParamName, h.SQLType, p.ParamType)))
		}
	}

	// The WHERE clause(s) this policy splices into must have been read
	// cleanly (F14): an unbalanced CASE … END (or a construct inside a
	// CASE arm) leaves conjunct boundaries and the top-level OR unknown,
	// so neither the idempotence match nor the wrap decision is sound.
	whereTargets := whereOcc
	if !hasPlaceholder {
		whereTargets = a.topOcc
	}
	for _, r := range whereTargets {
		where := w.whereScan(r.branch)
		if where.unreadable != "" {
			return fail(w.unweavable(p, w.relSpan(r.RelRef),
				fmt.Sprintf("the end of the WHERE clause cannot be determined: %s, so the text there can undo the policy's conjunct", where.unreadable)))
		}
		if !where.lexOK {
			return fail(w.unweavable(p, w.relSpan(r.RelRef),
				"the WHERE clause's CASE … END nesting could not be read (an unbalanced CASE, a CASE arm keyword outside a CASE, or a construct inside a CASE arm), so its top-level conjuncts are unknown"))
		}
	}

	wp := &WovenPolicy{Policy: p}
	var whereConjs []whereNeed
	var needs []onNeed
	if hasPlaceholder {
		for _, r := range whereOcc {
			c, _ := p.bind(w.profile, boundName(r.RelRef))
			wp.Conjuncts = append(wp.Conjuncts, c)
			if !w.wherePresent(r.branch, c) {
				whereConjs = append(whereConjs, whereNeed{branch: r.branch, conj: c})
			}
		}
		for _, o := range onOcc {
			c, _ := p.bind(w.profile, boundName(o.rel.RelRef))
			wp.Conjuncts = append(wp.Conjuncts, c)
			if !onPresent(w.profile, o.res, c) {
				needs = append(needs, onNeed{res: o.res, conj: c})
			}
		}
	} else {
		// No relation reference: one WHERE conjunct scopes every
		// occurrence of the statement — or of one set-operation branch
		// (it references no joined columns, so it cannot null-filter an
		// outer join).
		seen := map[int]bool{}
		for _, occ := range a.topOcc {
			if seen[occ.branch] {
				continue
			}
			seen[occ.branch] = true
			wp.Conjuncts = append(wp.Conjuncts, p.Predicate)
			if !w.wherePresent(occ.branch, p.Predicate) {
				whereConjs = append(whereConjs, whereNeed{branch: occ.branch, conj: p.Predicate})
			}
		}
	}
	return wp, whereConjs, needs, nil
}

// checkSetOpOccurrences cross-checks every designated occurrence of a
// multi-core statement against the lexical core scan: the occurrence's
// core must map, by the locations of its relations, to one lexical core
// that no other parser core shares (coreMatch.locate, §14.3), and that
// core must be a SELECT (a TABLE or VALUES operand has no WHERE slot).
// A conjunct is only ever woven into the core both sides agree on.
func (w *weaver) checkSetOpOccurrences(p *Policy, a applicability) (diagnostics.Diagnostic, bool) {
	if !w.setop.ok {
		return w.unweavable(p, w.q.HeaderSpan,
			"the cores of this statement (set-operation branches, CTE bodies, FROM subqueries) could not be located in the template (a set operator inside a construct body, or a shape sqletch does not model)"), false
	}
	for _, occ := range a.topOcc {
		if occ.nested && w.constructAt(occ.Loc) {
			// A nested query (typically a sublink) inside a construct
			// body: the lexical split does not see into the body, and a
			// conjunct woven there would have to inherit the construct's
			// guards (design 14 §15.5, phase 2).
			return w.unweavable(p, w.relSpan(occ.RelRef),
				fmt.Sprintf("table %q is read by a subquery inside a template construct body (@if-present, @when, @choose, …), which sqletch cannot scope yet; move the subquery out of the construct, or opt out and scope it by hand", occ.Table)), false
		}
		if w.guardedAt(occ.Loc) {
			// Inside a construct body (not lexed by the split); refused
			// with the guarded-join diagnostic by the occurrence loop.
			continue
		}
		bi, ok := w.cores.locate(occ, *w.setop, w.maxR)
		if !ok {
			return w.unweavable(p, w.relSpan(occ.RelRef),
				fmt.Sprintf("table %q in a set-operation branch, CTE body, or FROM subquery cannot be located in the template", occ.Table)), false
		}
		if kw := w.setop.branches[bi].leadKw; kw != "SELECT" {
			return w.unweavable(p, w.relSpan(occ.RelRef),
				fmt.Sprintf("table %q is read by a %s operand of a set operation, which has no WHERE clause to scope it; write that operand as SELECT … FROM", occ.Table, kw)), false
		}
	}
	return diagnostics.Diagnostic{}, true
}

// policyParamRoleConflict reports why a policy cannot bind the
// parameter name as its scoping value in q, or "" when it can (design
// 14 §11.4). A policy binds one plain scalar value, unconditionally,
// that the caller is required to supply (D3a). The name is free, or the
// query already uses it as a plain value parameter; every other role
// gives the name another Go type or another binding, and R9 is checked
// on the unwoven template, so nothing later sees the woven bind:
//
//   - the control parameter of a @choose, @order-by or @filter-tree
//     (an enum or a tree, never a SQL value);
//   - a @filter-tree @predicate argument (a constructor argument);
//   - an @in list (a slice: the woven scalar placeholder would receive
//     the whole list);
//   - an @if-present guard (optional: NULL in every shape the caller
//     omits it) or a @when value (typed by its literal).
//
// Weave refuses on it (SQLETCH125) and Enforce never credits a conjunct
// in such a query (SQLETCH124): both pass the template they have, and
// the answer is the same for the unwoven and the woven one, because it
// reads scanner-populated fields only (the items, GuardBit and
// GuardAtoms, the per-occurrence flags) and weaving changes none of
// them. It does not depend on the R9 classification (Optional) having
// run; Optional is honoured only as belt-and-braces.
func policyParamRoleConflict(q *template.QueryTemplate, name string) string {
	if name == "" {
		return ""
	}
	for _, it := range q.Items {
		construct := ""
		switch c := it.(type) {
		case *template.Choose:
			if c.Param == name {
				construct = "@choose"
			}
		case *template.OrderBy:
			if c.Param == name {
				construct = "@order-by"
			}
		case *template.FilterTree:
			if c.Param == name {
				construct = "@filter-tree"
			}
		}
		if construct != "" {
			return fmt.Sprintf("the query already uses %q as the control parameter of a %s; a control parameter selects fragments and cannot be bound as a policy scoping value (R9)", name, construct)
		}
	}
	guard := false
	for _, g := range q.GuardAtoms {
		guard = guard || g.Param == name
	}
	existing, ok := q.Params[name]
	if ok {
		for _, occ := range existing.Occurrences {
			if occ.InFilterTree {
				return fmt.Sprintf("the query already binds parameter %q inside a @filter-tree @predicate (a constructor argument); it cannot also be bound as a policy scoping value (R9)", name)
			}
			if occ.InIn {
				return fmt.Sprintf("the query already binds parameter %q as an @in list; the policy's scalar conjunct would receive the whole list (R9)", name)
			}
		}
		guard = guard || existing.GuardBit >= 0 || existing.Optional
	}
	if guard {
		return fmt.Sprintf("the query already uses parameter %q as a control parameter (an @if-present guard or @when value); an optional guard sends NULL in every shape the caller omits it, and a control parameter cannot be bound as a policy scoping value (R9)", name)
	}
	return ""
}

// paramRoleHint is the rewrite for a policyParamRoleConflict refusal.
func paramRoleHint(p *Policy) string {
	return fmt.Sprintf("rename the query's own parameter so that only the policy uses %q, or opt out explicitly with `-- @policy-optout: %s (reason)`", p.ParamName, p.Name)
}

// paramDeclSpan points at the author's declaration of name (its first
// bind occurrence), falling back to the query header.
func paramDeclSpan(q *template.QueryTemplate, name string) diagnostics.Span {
	if p, ok := q.Params[name]; ok && len(p.Occurrences) > 0 {
		return p.Occurrences[0].Span
	}
	return q.HeaderSpan
}

func (w *weaver) unweavable(p *Policy, span diagnostics.Span, why string) diagnostics.Diagnostic {
	return diagnostics.Errorf(diagnostics.CodePolicyUnweavable, span,
		"policy %q applies to this query but cannot be woven: %s", p.Name, why).
		WithHint("opt out explicitly with `-- @policy-optout: %s (reason)` or restructure the query", p.Name)
}

// relSpan maps a relation's rendered location back to a template span
// (the query header when the dialect exposes no offset).
func (w *weaver) relSpan(r dialect.RelRef) diagnostics.Span {
	if r.Loc < 0 {
		return w.q.HeaderSpan
	}
	tOff, synth := w.maxR.Map.ToTemplate(r.Loc)
	if synth {
		return w.q.HeaderSpan
	}
	n := len(r.Table)
	return diagnostics.Span{File: w.q.HeaderSpan.File, Start: tOff, End: tOff + n}
}

// guardedAt reports whether a rendered offset lies inside an
// @if-present fragment's emission (the D5 rejection input; mirrors
// rules.resolver.fragAt).
func (w *weaver) guardedAt(loc int) bool {
	if loc < 0 {
		return false
	}
	for _, fr := range w.maxR.Frags {
		if loc >= fr.Start && loc < fr.End {
			ip, ok := fr.Item.(*template.IfPresent)
			return ok && len(ip.Guards) > 0
		}
	}
	return false
}

// constructAt reports whether a rendered offset lies inside any
// construct's emission (@if-present, @when, @choose, @in, …).
func (w *weaver) constructAt(loc int) bool {
	if loc < 0 {
		return false
	}
	for _, fr := range w.maxR.Frags {
		if loc >= fr.Start && loc < fr.End {
			return true
		}
	}
	return false
}

// wherePresent reports whether an identical conjunct is already an
// unconditional skeleton conjunct of the WHERE clause (of the
// statement, or of one set-operation branch core) — the
// idempotence rule: hand-scoped queries are not double-woven. Guarded
// copies deliberately do not count (they vanish in guard-off shapes),
// and a top-level OR poisons matching (the weaver then weaves and
// wraps: doubling is harmless, skipping leaks).
func (w *weaver) wherePresent(branch int, conjunct string) bool {
	where := w.whereScan(branch)
	if !where.lexOK || where.hasOR {
		return false
	}
	return segsContain(w.profile, where.segs, conjunct)
}

// whereScan returns the WHERE scan of the statement (branch -1) or of
// one set-operation branch core.
func (w *weaver) whereScan(branch int) clauseScan {
	if branch >= 0 {
		li, ok := w.cores.lexOf[branch]
		if !ok {
			// Unreachable after checkSetOpOccurrences; read as unknown
			// (credits nothing) rather than as some other core's WHERE.
			return clauseScan{start: -1, end: -1}
		}
		return w.setop.branches[li].where
	}
	return w.where
}

// onPresent is wherePresent for one join's ON clause.
func onPresent(profile dialect.LexerProfile, res *joinOnResult, conjunct string) bool {
	if !res.found || !res.cs.lexOK || res.cs.hasOR {
		return false
	}
	return segsContain(profile, res.cs.segs, conjunct)
}

func boundName(r dialect.RelRef) string {
	if r.Alias != "" {
		return r.Alias
	}
	return r.Table
}

// nestedDMLVerb spells a nested DML for diagnostics.
func nestedDMLVerb(d dialect.NestedDML) string {
	switch {
	case d.Merge && d.Kind == dialect.StmtUpdate:
		return "MERGE … THEN UPDATE"
	case d.Merge && d.Kind == dialect.StmtDelete:
		return "MERGE … THEN DELETE"
	case d.Kind == dialect.StmtUpdate:
		return "UPDATE"
	case d.Kind == dialect.StmtDelete:
		return "DELETE"
	case d.Upsert:
		return "INSERT … ON CONFLICT DO UPDATE"
	}
	return "INSERT"
}
