package policy

import (
	"cmp"
	"fmt"
	"reflect"
	"slices"
	"sync"
	"sync/atomic"

	"github.com/moznion/go-sqletch/internal/ast"
	"github.com/moznion/go-sqletch/internal/cache"
	"github.com/moznion/go-sqletch/internal/diagnostics"
	"github.com/moznion/go-sqletch/internal/dialect"
	"github.com/moznion/go-sqletch/internal/template"
)

// Enforce proves the codebase-level invariant on the WOVEN template
// (spec §"Cross-Query Policies"): for every top-level relation whose
// table a policy designates (and whose statement kind the policy
// covers), a conjunct token-identical to the policy's bound predicate
// is unconditional skeleton text — of the WHERE clause, or of the
// relation's own join's ON clause for a null-extended outer-join
// occurrence (§D2(a)) — hence present in every reachable shape. It
// re-derives presence from the template itself, independently of what
// the weaver decided, so a weaver regression surfaces as SQLETCH124
// instead of a silent leak.
//
// Inside a statement-level set operation the same holds per branch
// (§13), and for a CTE body, FROM subquery or WHERE/HAVING subquery per
// nested core (§14, §15):
// each designated occurrence needs the conjunct in its OWN core's WHERE
// (or its own join's ON), and the lexical core holding the occurrence
// must be the one the parser's core maps to alone — a conjunct in one
// core never vouches for another core's read.
//
// It also owns SQLETCH126: a `-- @policy-optout` or `-- @policy-apply`
// naming an unknown policy, or one that does not apply to the query —
// renaming a policy must never silently disarm its opt-outs.
//
// tree and maxR are the parsed maximal rendering of the woven
// template and that rendering itself (the caller has both in hand;
// design 14 §6.1: this pass lives in cli.resolvedChecks). A designated
// read hidden in a position the weaver cannot scope is not re-checked
// here: it is SQLETCH125 at weave time, which already stops the
// pipeline before this pass.
func Enforce(profile dialect.LexerProfile, fe dialect.Frontend, pols []Policy, q *template.QueryTemplate,
	tree dialect.Tree, maxR ast.Rendering) []diagnostics.Diagnostic {

	return EnforceWithCatalog(profile, fe, pols, q, tree, maxR, nil)
}

// EnforceWithCatalog is Enforce plus the checks that need the schema
// (design 14 §16): a policy designates tables by the name a
// query writes, so a view over a designated table would be read
// unscoped. Such a read is SQLETCH134 unless the policy designates the
// view itself or the query opts out; it also makes the policy apply to
// the query, so that opt-out is not SQLETCH126. A view whose reads the
// catalog does not know (cache.Table.ReadsUnknown, or a catalog that
// predates the record) is refused whatever it reads. The same check
// refuses a table that shares rows with a designated one (§17:
// inheritance, partitions, MERGE tables; §11.28: virtual tables), a name
// the snapshot does not hold (§20), and every undesignated table of a
// catalog whose relations record is missing or of a lower version than
// the dialect's (dialect.RelationsVersion). A write that a constraint
// with ON CONFLICT REPLACE can turn into a deletion is SQLETCH125
// (§11.29). A nil catalog skips these checks.
func EnforceWithCatalog(profile dialect.LexerProfile, fe dialect.Frontend, pols []Policy, q *template.QueryTemplate,
	tree dialect.Tree, maxR ast.Rendering, cat *cache.Catalog) []diagnostics.Diagnostic {

	return EnforceWithRelations(profile, fe, pols, q, tree, maxR, NewCatalogRelations(profile, cat))
}

// EnforceWithRelations is EnforceWithCatalog for a caller that checks
// many queries against one snapshot: rel is built once
// (NewCatalogRelations) and shared by all of them. A nil rel skips the
// catalog check. rel's keys are one dialect's name comparison: built for
// another profile than this check's, it is read again, never used (a
// key made by the wrong comparison misses a relation, which accepts the
// read).
func EnforceWithRelations(profile dialect.LexerProfile, fe dialect.Frontend, pols []Policy, q *template.QueryTemplate,
	tree dialect.Tree, maxR ast.Rendering, rel *CatalogRelations) []diagnostics.Diagnostic {

	if rel != nil && !reflect.DeepEqual(rel.profile, profile) {
		rel = NewCatalogRelations(profile, rel.cat)
	}
	var diags []diagnostics.Diagnostic

	kind := tree.Kind()
	rels, nBranches := topRelations(tree)
	deep := tree.DeepTables()
	conflict := conflictArmOf(tree)
	// Independently re-derive the non-maximal overread set (a designated
	// read living only in a non-first @choose alternative or @order-by
	// @default). A correct weaver refuses these at weave time (SQLETCH125,
	// which stops the pipeline before this pass), so this fires only if
	// the weaver regressed and let one through — the same
	// catch-the-weaver role the conjunct re-derivation below plays.
	may, _ := dialect.RelationFolds(profile)
	relationsVersion := dialect.RelationsVersion(profile)
	readsVersion := dialect.ViewReadsVersion(profile)
	over, overNested, overNamed := overreadDeep(profile, fe, q, deep)
	named := append([]namedRelations{{deep, tree.NestedDML()}}, overNamed...)
	nested := append(tree.NestedDML(), overNested...)
	joined := func(t *cache.Table) bool { return contentJoined(profile, tree, maxR, rels, deep, over, t) }
	applies := func(p *Policy) bool {
		if _, ok := viewReadFor(p, may, relationsVersion, readsVersion, rel, kind, rels, deep, over, named, conflict, nested, joined); ok {
			return true
		}
		if _, _, ok := constraintReplaces(p, may, relationsVersion, rel, tree, rels); ok {
			return true
		}
		return analyzeApplicability(p, may, kind, rels, deep, conflict, nested).active || len(designatedOverread(p, may, over, kind)) > 0
	}

	byName := map[string]*Policy{}
	for i := range pols {
		byName[pols[i].Name] = &pols[i]
	}

	// Opt-out sanity first, in declaration order.
	for _, o := range q.PolicyOptOuts {
		p, ok := byName[o.Policy]
		if !ok {
			diags = append(diags, diagnostics.Errorf(diagnostics.CodePolicyBadOptOut, o.Span,
				"@policy-optout names unknown policy %q", o.Policy).
				WithHint("declared policies come from sqletch.yaml `policies:`; remove the opt-out or fix the name"))
			continue
		}
		if !applies(p) {
			diags = append(diags, diagnostics.Errorf(diagnostics.CodePolicyBadOptOut, o.Span,
				"@policy-optout: policy %q does not apply to this query", o.Policy).
				WithHint("the query touches no table designated by %q (in a kind it covers); remove the opt-out", o.Policy))
		}
	}

	// The same sanity for the affirmative annotation (design 14 §12.4),
	// under the same code: a stale `-- @policy-apply` left behind by a
	// rename tells a reviewer the query is scoped by a policy that no
	// longer exists, which is exactly as misleading as a stale opt-out.
	// It holds whether or not the policy sets require_annotation — the
	// annotation is legal (and meaningful to a reader) either way.
	for _, a := range q.PolicyApplies {
		p, ok := byName[a.Policy]
		if !ok {
			diags = append(diags, diagnostics.Errorf(diagnostics.CodePolicyBadOptOut, a.Span,
				"@policy-apply names unknown policy %q", a.Policy).
				WithHint("declared policies come from sqletch.yaml `policies:`; remove the annotation or fix the name"))
			continue
		}
		if _, exempt := optOutFor(q, a.Policy); exempt {
			diags = append(diags, diagnostics.Errorf(diagnostics.CodePolicyBadOptOut, a.Span,
				"policy %q is both acknowledged (@policy-apply) and exempted (@policy-optout) by this query", a.Policy).
				WithHint("a query is scoped or exempt, never both; keep the one you mean"))
			continue
		}
		if !applies(p) {
			diags = append(diags, diagnostics.Errorf(diagnostics.CodePolicyBadOptOut, a.Span,
				"@policy-apply: policy %q does not apply to this query", a.Policy).
				WithHint("the query touches no table designated by %q (in a kind it covers), so nothing is woven; remove the annotation", a.Policy))
		}
	}

	// The WHERE clause(s) conjuncts are credited from: the statement's,
	// or — for a set operation — each branch core's, attributed through
	// the lexical split that must agree with the parser's branches.
	var where clauseScan
	var so setOpScan
	var cores coreMatch
	if nBranches > 0 {
		so = scanSetOp(profile, q)
		cores = matchCores(rels, so, maxR)
	} else {
		where = whereClause(profile, q)
	}
	wherePresent := func(r topRel, conjunct string) bool {
		cs := where
		if r.branch >= 0 {
			li, ok := cores.locate(r, so, maxR)
			if !ok {
				return false
			}
			cs = so.branches[li].where
		}
		return cs.lexOK && !cs.hasOR && segsContain(profile, cs.segs, conjunct)
	}
	onScans := map[int]*joinOnResult{}
	for i := range pols {
		p := &pols[i]
		a := analyzeApplicability(p, may, kind, rels, deep, conflict, nested)
		if _, ok := optOutFor(q, p.Name); ok {
			continue
		}
		if vr, ok := viewReadFor(p, may, relationsVersion, readsVersion, rel, kind, rels, deep, over, named, conflict, nested, joined); ok {
			d := diagnostics.Errorf(diagnostics.CodePolicyViewRead, q.HeaderSpan,
				"query reads view %q, which reads policy-designated table %q: policy %q cannot scope a read through a view",
				vr.view, vr.table, p.Name)
			// name is the table that returns the designated table's rows:
			// the one the query reads, or the one a view it reads reads.
			name, what := vr.view, fmt.Sprintf("table %q", vr.view)
			if vr.throughView {
				name, what = vr.dep, fmt.Sprintf("view %q, which reads table %q", vr.view, vr.dep)
			}
			if vr.columns != "" {
				diags = append(diags, mergeColumnsDiag(q, vr, name, what, p.Name))
				continue
			}
			switch {
			case vr.child:
				d = diagnostics.Errorf(diagnostics.CodePolicyViewRead, q.HeaderSpan,
					"query reads %s, a child (inheritance or partition) of policy-designated table %q: policy %q scopes those rows only where the query names a designated table",
					what, vr.table, p.Name).
					WithHint("read %q instead, add %q to the policy's `tables:`, or opt out with `-- @policy-optout: %s (reason)`", vr.table, vr.view, p.Name)
			case vr.parent:
				d = diagnostics.Errorf(diagnostics.CodePolicyViewRead, q.HeaderSpan,
					"query reads %s, and policy-designated table %q inherits from %q: reading %[3]q returns the rows of %[2]q, which policy %[4]q cannot scope there",
					what, vr.table, name, p.Name).
					WithHint("add %q to the policy's `tables:`, or opt out with `-- @policy-optout: %s (reason)`", vr.view, p.Name)
			case vr.shared:
				d = diagnostics.Errorf(diagnostics.CodePolicyViewRead, q.HeaderSpan,
					"query reads %s, and table %q inherits from both %q and policy-designated table %q: reading %[3]q returns rows of %[4]q, which policy %[5]q cannot scope there",
					what, vr.via, name, vr.table, p.Name).
					WithHint("add %q to the policy's `tables:`, or opt out with `-- @policy-optout: %s (reason)`", vr.view, p.Name)
			case vr.unrecorded && vr.designated:
				d = diagnostics.Errorf(diagnostics.CodePolicyViewRead, q.HeaderSpan,
					"query reads %s, and the schema snapshot was taken by an older sqletch, which did not record MERGE tables: a condition of policy %q on a MERGE table can select other rows of its members",
					what, p.Name).
					WithHint("run `sqletch generate` against the dev database to take the snapshot again; or opt out with `-- @policy-optout: %s (reason)`", p.Name)
			case vr.unrecorded:
				d = diagnostics.Errorf(diagnostics.CodePolicyViewRead, q.HeaderSpan,
					"query reads %s, and the schema snapshot was taken by an older sqletch, which did not record every relation that returns rows of another: %q may return rows of a table policy %q designates",
					what, name, p.Name).
					WithHint("run `sqletch generate` against the dev database to take the snapshot again; or opt out with `-- @policy-optout: %s (reason)`", p.Name)
			}
			if vr.outside {
				what := fmt.Sprintf("%q, which the schema snapshot does not hold", vr.view)
				if vr.throughView {
					what = fmt.Sprintf("view %q, which reads %q, which the schema snapshot does not hold", vr.view, vr.dep)
				}
				diags = append(diags, diagnostics.Errorf(diagnostics.CodePolicyViewRead, q.HeaderSpan,
					"query reads %s: policy %q cannot rule out a designated table behind it", what, p.Name).
					WithHint("add %q to the policy's `tables:` (it must expose the columns the predicate names), or opt out with `-- @policy-optout: %s (reason)`", vr.name, p.Name))
				continue
			}
			if vr.inheritance() {
				if dialect.HasMergeTables(profile) && !vr.unrecorded {
					d = mergeRead(d, vr, name, what, p.Name)
				}
				diags = append(diags, d)
				continue
			}
			if vr.virtual {
				diags = append(diags, virtualRead(q, vr, p.Name))
				continue
			}
			if vr.unknown {
				d = diagnostics.Errorf(diagnostics.CodePolicyViewRead, q.HeaderSpan,
					"query reads view %q, and the schema snapshot does not say which tables it reads: policy %q cannot rule out a designated table behind it",
					vr.view, p.Name).
					WithHint("run `sqletch generate` against the dev database to record what the view reads; or opt out with `-- @policy-optout: %s (reason)`", p.Name)
				if !vr.outdated {
					// The snapshot asked and got no answer: generate keeps a
					// current catalog, so only a deleted one is taken again.
					d.Hint = fmt.Sprintf("delete `catalog.json` in the cache directory and run `sqletch generate` with a dev database account that may see the view's definition (MySQL: SHOW VIEW on the view and a right on the tables behind it); if the reads stay unknown, add %q to the policy's `tables:` or opt out with `-- @policy-optout: %s (reason)`", vr.view, p.Name)
				}
			} else {
				d = d.WithHint("add %q to the policy's `tables:` (the view must expose the columns the predicate names), read %q directly, or opt out with `-- @policy-optout: %s (reason)`", vr.view, vr.table, p.Name)
			}
			diags = append(diags, d)
			continue
		}
		// Weaver-regression backstop: a designated read confined to a
		// non-maximal rendering should have been refused at weave time.
		// If it reached here, the woven output ships it unscoped — report
		// it rather than let it leak.
		if names := designatedOverread(p, may, over, kind); len(names) > 0 {
			diags = append(diags, diagnostics.Errorf(diagnostics.CodePolicyUnscoped, q.HeaderSpan,
				"query reads policy-designated table %q inside a non-maximal rendering (a @choose alternative or @order-by @default) that policy %q cannot scope",
				names[0], p.Name).
				WithHint("that rendering is invisible to the weaver; restructure so the designated read appears in every shape, or opt out with `-- @policy-optout: %s (reason)`", p.Name))
			continue
		}
		// Weaver-regression backstop for a data-modifying CTE on a
		// designated table (finding F9): the weaver refuses it
		// (SQLETCH125) whatever the outer kind; if it reached here the
		// nested modification ships unscoped, so it is never credited.
		if d := a.nestedHit; d != nil {
			diags = append(diags, diagnostics.Errorf(diagnostics.CodePolicyUnscoped, q.HeaderSpan,
				"query modifies policy-designated table %q in a data-modifying CTE (%s inside WITH), which policy %q cannot scope",
				d.Table, nestedDMLVerb(*d), p.Name).
				WithHint("a WITH-body DML cannot carry a woven conjunct; move the modification to its own top-level statement or opt out with `-- @policy-optout: %s (reason)`", p.Name))
			continue
		}
		if a.nestedRead != "" {
			diags = append(diags, diagnostics.Errorf(diagnostics.CodePolicyUnscoped, q.HeaderSpan,
				"query reads policy-designated table %q in a data-modifying CTE (%s inside WITH), which policy %q cannot scope",
				a.nestedRead, nestedDMLVerb(*a.nestedReader), p.Name).
				WithHint("a WITH-body DML cannot carry a woven conjunct; move it to its own top-level statement or opt out with `-- @policy-optout: %s (reason)`", p.Name))
			continue
		}
		if table, why, ok := constraintReplaces(p, may, relationsVersion, rel, tree, rels); ok {
			diags = append(diags, constraintRefusal(q, p, kind, table, why))
			continue
		}
		if kind == dialect.StmtInsert {
			// Weaver-regression backstop for the upsert case (audit-12 M10):
			// an INSERT … ON CONFLICT DO UPDATE on a designated target
			// should have been REFUSED at weave time (SQLETCH125). If it
			// reached here it ships an unscoped row-modifying arm, so report
			// it (SQLETCH124) rather than silently pass. MySQL REPLACE (F10)
			// and SQLite REPLACE (F17) follow the same rule via
			// conflictArm.governedBy.
			if len(a.topOcc) > 0 && conflict.governedBy(p) {
				diags = append(diags, diagnostics.Errorf(diagnostics.CodePolicyUnscoped, q.HeaderSpan,
					"query writes policy-designated table %q via an %s, which policy %q cannot scope",
					a.topOcc[0].Table, conflict.construct(), p.Name).
					WithHint("a conflict arm that modifies an existing row cannot carry a scoping conjunct; restructure or opt out with `-- @policy-optout: %s (reason)`", p.Name))
			}
			continue
		}
		if tgt, ok := updateConflictTarget(p, may, kind, rels, conflict); ok {
			// Weaver-regression backstop for SQLite UPDATE OR REPLACE
			// (F17): even a present scoping conjunct scopes only the rows
			// the UPDATE selects, never the colliding row the REPLACE
			// deletes, so conjunct presence must not credit it.
			diags = append(diags, diagnostics.Errorf(diagnostics.CodePolicyUnscoped, q.HeaderSpan,
				"query updates policy-designated table %q via UPDATE OR REPLACE, whose conflict handling deletes rows policy %q cannot scope",
				tgt.Table, p.Name).
				WithHint("UPDATE OR REPLACE deletes whichever row the new values collide with; use a plain UPDATE (or OR ABORT/FAIL/IGNORE/ROLLBACK), or opt out with `-- @policy-optout: %s (reason)`", p.Name))
			continue
		}
		if !a.active || a.hidden {
			continue
		}
		// A predicate with no `{}` placeholder references no joined
		// columns, so the weaver emits it as a single WHERE conjunct for
		// ALL occurrences — including null-extended outer-join sides,
		// where an ordinary conjunct would go into the join's ON clause
		// (it cannot null-filter the join, so WHERE is the correct and
		// stronger placement). Mirror that emission rule here: check
		// WHERE presence for every occurrence of such a predicate.
		hasPlaceholder := p.hasPlaceholder(profile)
		before := len(diags)
		for _, r := range a.topOcc {
			if hasPlaceholder && !bareIdentRe.MatchString(boundName(r.RelRef)) {
				// The weaver refuses a non-bare bound name (SQLETCH125,
				// §11.3); never credit a conjunct built from one, so the
				// two passes agree on what "scoped" means.
				diags = append(diags, diagnostics.Errorf(diagnostics.CodePolicyUnscoped, q.HeaderSpan,
					"query touches policy-designated table %q, but policy %q cannot be proved to scope it: the name bound to the predicate placeholder (%q) is not a bare identifier",
					r.Table, p.Name, boundName(r.RelRef)).
					WithHint("%s, or opt out with `-- @policy-optout: %s (reason)`", foldChangeHint, p.Name))
				break
			}
			if why := columnAliasWhy(r.RelRef); why != "" {
				// §11.12: the predicate's column name may name another
				// column, so no conjunct is proved to scope this occurrence
				// (the weaver refuses it with SQLETCH125).
				diags = append(diags, diagnostics.Errorf(diagnostics.CodePolicyUnscoped, q.HeaderSpan,
					"query touches policy-designated table %q, but policy %q cannot be proved to scope it: %s",
					r.Table, p.Name, why).
					WithHint("%s, or opt out with `-- @policy-optout: %s (reason)`", columnAliasHint(r.RelRef), p.Name))
				break
			}
			if hasPlaceholder && r.JoinAliasHidden {
				// §11.11: the bound name is hidden by an aliased join group,
				// so no conjunct built from it is proved to scope this
				// occurrence (the weaver refuses it with SQLETCH125).
				diags = append(diags, diagnostics.Errorf(diagnostics.CodePolicyUnscoped, q.HeaderSpan,
					"query touches policy-designated table %q, but policy %q cannot be proved to scope it: %s",
					r.Table, p.Name, joinAliasWhy(r.Table, boundName(r.RelRef))).
					WithHint("%s, or opt out with `-- @policy-optout: %s (reason)`", joinAliasHint, p.Name))
				break
			}
			if hasPlaceholder && unquotedFoldChanges(profile, boundName(r.RelRef)) {
				// F7: the bound name folds to a different identifier
				// unquoted, so no conjunct built from it scopes this
				// occurrence — never credit one (the weaver refuses the
				// same occurrence with SQLETCH125).
				diags = append(diags, diagnostics.Errorf(diagnostics.CodePolicyUnscoped, q.HeaderSpan,
					"query touches policy-designated table %q, but policy %q cannot be proved to scope it: %s",
					r.Table, p.Name, foldChangeWhy(boundName(r.RelRef))).
					WithHint("%s, or opt out with `-- @policy-optout: %s (reason)`", foldChangeHint, p.Name))
				break
			}
			conjunct, _ := p.bind(profile, boundName(r.RelRef))
			present := false
			if r.NullableSide && hasPlaceholder {
				if res := onScanFor(profile, q, maxR, r.RelRef, onScans); res != nil {
					// wrongJoin: the located ON does not gate this
					// occurrence's rows (D2a soundness), so a conjunct there
					// does not scope the table — treat it as absent and
					// report SQLETCH124, independently re-deriving the same
					// decision the weaver makes when it refuses (SQLETCH125).
					present = res.found && !res.wrongJoin && res.cs.lexOK && !res.cs.hasOR &&
						segsContain(profile, res.cs.segs, conjunct)
				}
			} else {
				// A placeholder-less predicate never scopes a nested core's
				// read (§14.1): the weaver refuses it, so never credit it.
				present = (hasPlaceholder || !r.nested) && wherePresent(r, conjunct)
			}
			if !present {
				clause := "WHERE clause"
				if r.NullableSide && hasPlaceholder {
					clause = "join's ON clause (the table is on a null-extended outer-join side)"
				}
				diags = append(diags, diagnostics.Errorf(diagnostics.CodePolicyUnscoped, q.HeaderSpan,
					"query touches policy-designated table %q without policy %q's scoping conjunct in every shape",
					r.Table, p.Name).
					WithHint("expected an unconditional conjunct `%s` in the %s; a copy inside @if-present does not count — it vanishes in guard-off shapes", conjunct, clause))
				break
			}
		}
		if len(diags) != before {
			continue
		}
		if why := policyParamRoleConflict(q, p.ParamName); why != "" {
			// §11.4: every conjunct is in place, but its parameter is not
			// the required scalar the policy declares, so none is proved
			// to scope this query (the weaver refuses it with SQLETCH125).
			diags = append(diags, diagnostics.Errorf(diagnostics.CodePolicyUnscoped, paramDeclSpan(q, p.ParamName),
				"policy %q applies to this query but cannot be proved to scope it: %s", p.Name, why).
				WithHint("%s", paramRoleHint(p)))
		}
	}
	return diags
}

// onScanFor maps the relation back to the template and memoizes the
// ON-clause scan; nil when the relation cannot be located (the
// conservative answer — the caller then reports the conjunct absent).
func onScanFor(profile dialect.LexerProfile, q *template.QueryTemplate, maxR ast.Rendering,
	r dialect.RelRef, memo map[int]*joinOnResult) *joinOnResult {

	if r.Loc < 0 {
		return nil
	}
	tOff, synth := maxR.Map.ToTemplate(r.Loc)
	if synth {
		return nil
	}
	if res, ok := memo[tOff]; ok {
		return res
	}
	res := joinOn(profile, q, tOff, r.Join)
	memo[tOff] = &res
	return &res
}

// viewRead is a view the query reads that the policy cannot scope: it
// reads the designated table, or (unknown) nothing says what it reads:
// the catalog has no record under the current rules (outdated), or the
// snapshot could not tell.
type viewRead struct {
	view, table       string
	unknown, outdated bool
	// virtual: view names no view but a table that returns rows of other
	// relations by its definition (design 14 §11.28). content is its
	// record, if each of its rows is the row of one table.
	virtual bool
	content *cache.ContentRowid
	// The remaining kinds are about inheritance (design 14 §17). When
	// throughView is false, view names a table, not a view.
	// child: view inherits from the designated table. parent: the
	// designated table inherits from view. shared: table `via` inherits
	// from both. unrecorded: the catalog does not carry the inheritance
	// record, so any of these may hold. throughView: a view (view) reads
	// such a table (dep).
	child, parent, shared, unrecorded bool
	via                               string
	throughView                       bool
	dep                               string
	// outside: the snapshot holds no relation the name can stand for, so
	// nothing says what it reads (design 14 §20). name is the bare
	// name, as `tables:` takes it. With throughView, the view reads dep.
	outside bool
	name    string
	// designated (with unrecorded): the policy designates view, which can
	// be a MERGE table whose columns are not its members'.
	designated bool
	// columns: view is designated, but it is a MERGE table, or reads one
	// (dep), whose columns are not its members' for this reason.
	columns string
}

// inheritance reports whether the refusal is one of the inheritance
// kinds.
func (v viewRead) inheritance() bool { return v.child || v.parent || v.shared || v.unrecorded }

// mergeRead words the refusal d for a dialect whose tables share rows
// through MERGE tables (MySQL) instead of inheritance: the snapshot
// records a member as inheriting from the MERGE table. name returns the
// designated table's rows, and what is how the query reaches it.
func mergeRead(d diagnostics.Diagnostic, vr viewRead, name, what, pol string) diagnostics.Diagnostic {
	why, condition := "", ""
	if !vr.child { // name is the MERGE table
		condition = fmt.Sprintf(" if %q has the columns of its members in the same order, with the same names, types and collations", name)
	}
	switch {
	case vr.child:
		why = fmt.Sprintf("policy-designated MERGE table %q returns the rows of its member %q", vr.table, name)
	case vr.parent:
		why = fmt.Sprintf("the MERGE table %q returns the rows of its member, policy-designated table %q", name, vr.table)
	default:
		why = fmt.Sprintf("the MERGE tables %q and %q (policy-designated) share the member %q", name, vr.table, vr.via)
	}
	d.Message = fmt.Sprintf("query reads %s, and %s: policy %q cannot scope those rows there", what, why, pol)
	return d.WithHint("read %q instead, add %q to the policy's `tables:`%s, or opt out with `-- @policy-optout: %s (reason)`", vr.table, vr.view, condition, pol)
}

// mergeColumnsDiag words the refusal of a designated relation that returns
// rows through MERGE table name, whose columns are not its members'.
func mergeColumnsDiag(q *template.QueryTemplate, vr viewRead, name, what, pol string) diagnostics.Diagnostic {
	if vr.unknown {
		what = fmt.Sprintf("view %q, which may read table %q (the schema snapshot does not say)", vr.view, name)
	}
	return diagnostics.Errorf(diagnostics.CodePolicyViewRead, q.HeaderSpan,
		"query reads %s, a MERGE table: MySQL maps its columns to its members' by position, and %s, so a condition of policy %q on it can select rows of the member that the policy excludes",
		what, vr.columns, pol).
		WithHint("give %q the columns of every member in the same order, with the same names, types and collations (all in this database), read the members instead, or opt out with `-- @policy-optout: %s (reason)`", name, pol)
}

// virtualRead is the refusal of a read of a virtual table, or of a table
// that one keeps its data in.
func virtualRead(q *template.QueryTemplate, vr viewRead, pol string) diagnostics.Diagnostic {
	if vr.unknown {
		return diagnostics.Errorf(diagnostics.CodePolicyViewRead, q.HeaderSpan,
			"query reads %q, and its CREATE VIRTUAL TABLE statement does not say which relations it reads: policy %q cannot rule out a designated table behind it",
			vr.view, pol).
			WithHint("sqletch reads the statements of `fts5` and `fts5vocab`: write every option with its full name (`content=`) and no comment; or add %q to the policy's `tables:`, or opt out with `-- @policy-optout: %s (reason)`", vr.view, pol)
	}
	d := diagnostics.Errorf(diagnostics.CodePolicyViewRead, q.HeaderSpan,
		"query reads %q, which returns data of policy-designated table %q: policy %q cannot scope a read through it",
		vr.view, vr.table, pol)
	if vr.content != nil && len(vr.content.Columns) > 0 { // a catalog file can lack them
		return d.WithHint("join the designated table by rowid, in a SELECT without an outer join, subquery or CTE: `FROM %[1]s JOIN %[2]s ON %[2]s.%[3]s = %[1]s.rowid`; or add %[1]q to the policy's `tables:` (it must expose the columns the predicate names), or opt out with `-- @policy-optout: %[4]s (reason)`", vr.view, vr.table, vr.content.Columns[0], pol)
	}
	return d.WithHint("read %q directly, or opt out with `-- @policy-optout: %s (reason)`", vr.table, pol)
}

// CatalogRelations is what the catalog check reads of one snapshot,
// computed once: the inheritance closure in both directions and the
// relations each name of a query can stand for. It depends on the
// catalog and on the dialect's name comparison, never on a policy or a
// query, so one value serves every query checked against the snapshot,
// from any goroutine. It is not updated: a catalog that changes or is
// replaced needs a new value. The catalog is read at the first policy
// that asks (read), so a run without policies computes nothing.
type CatalogRelations struct {
	cat     *cache.Catalog
	profile dialect.LexerProfile // whose name comparison keys named

	once     sync.Once
	computed atomic.Bool
	byName   map[cache.RelName]*cache.Table
	// ancestors: the relations a relation inherits from, directly or
	// not; descendants: the reverse, in the order of cat.Inherits.
	ancestors, descendants map[cache.RelName][]cache.RelName
	// named: per "may" key, the catalog's tables and views in catalog
	// order, then the relations only the inheritance record names (a
	// foreign table as child or partition; tbl is nil).
	named map[string][]relCandidate
	// foreignKeys: the "may" keys of the foreign tables, which the
	// catalog's tables leave out.
	foreignKeys map[string]bool
	// mergeColumns: the MERGE tables (MySQL) whose columns are not shown
	// to be their members'.
	mergeColumns map[cache.RelName]string
}

type relCandidate struct {
	name cache.RelName
	tbl  *cache.Table
}

// NewCatalogRelations holds cat for the catalog check, which reads it
// once. A nil catalog gives nil, which skips the check.
func NewCatalogRelations(profile dialect.LexerProfile, cat *cache.Catalog) *CatalogRelations {
	if cat == nil {
		return nil
	}
	return &CatalogRelations{cat: cat, profile: profile}
}

// Computed reports whether the catalog has been read: false as long as
// no policy asked.
func (rel *CatalogRelations) Computed() bool { return rel != nil && rel.computed.Load() }

// read computes the derived relations, once.
func (rel *CatalogRelations) read() {
	rel.once.Do(func() {
		rel.compute()
		rel.computed.Store(true)
	})
}

func (rel *CatalogRelations) compute() {
	cat := rel.cat
	may, _ := dialect.RelationFolds(rel.profile)
	rel.byName, rel.ancestors = map[cache.RelName]*cache.Table{}, cat.InheritedFrom()
	rel.descendants, rel.named = map[cache.RelName][]cache.RelName{}, map[string][]relCandidate{}
	for i := range cat.Tables {
		t := &cat.Tables[i]
		n := cache.RelName{Schema: t.Schema, Name: t.Name}
		rel.byName[n] = t
		rel.named[may(t.Name)] = append(rel.named[may(t.Name)], relCandidate{n, t})
	}
	rel.foreignKeys = map[string]bool{}
	for _, n := range cat.ForeignTables {
		rel.foreignKeys[may(n.Name)] = true
	}
	outside := map[cache.RelName]bool{}
	for _, in := range cat.Inherits { // sorted by child: a stable order
		for _, par := range rel.ancestors[in.Child] {
			rel.descendants[par] = append(rel.descendants[par], in.Child)
		}
		for _, n := range append([]cache.RelName{in.Child}, in.Parents...) {
			if rel.byName[n] == nil && !outside[n] {
				outside[n] = true
				rel.named[may(n.Name)] = append(rel.named[may(n.Name)], relCandidate{name: n})
			}
		}
	}
	rel.mergeColumns = mergeColumns(rel.profile, cat, rel.byName)
}

// outside reports whether r can stand for a relation of which the
// snapshot says nothing: another MySQL database's, a SQLite TEMP relation, a
// PostgreSQL foreign table. Any of them can show a designated table's
// rows. A schema the query writes must be that of a table the snapshot
// holds, compared by the "must" key: a table of the same name elsewhere
// says nothing. An unqualified name that a foreign table carries too may
// be either. One of the engine's table-valued functions reads no relation.
func (rel *CatalogRelations) outside(r dialect.TableRef) bool {
	if r.Local {
		return false
	}
	// The functions are SQLite's, which finds them without a schema and
	// through main.
	if r.Call && (r.Schema == "" || dialect.ASCIILower(r.Schema) == "main") && dialect.IsTableFunction(rel.profile, r.Name) {
		return false
	}
	may, must := dialect.RelationFolds(rel.profile)
	k := may(r.Name)
	if r.Schema == "" && rel.foreignKeys[k] {
		return true
	}
	for _, c := range rel.named[k] {
		if c.tbl != nil && (r.Schema == "" || must(r.Schema) == must(c.name.Schema)) {
			return false
		}
	}
	sys, ok := rel.profile.(dialect.SystemRelations)
	return !ok || !sys.SystemRelation(r.Schema, r.Name)
}

// Catalog is the snapshot rel was built from (nil for a nil rel).
func (rel *CatalogRelations) Catalog() *cache.Catalog {
	if rel == nil {
		return nil
	}
	return rel.cat
}

// viewReadFor reports the first view among the query's relations that
// policy p governs without designating it. A view counts when it is
// read and the policy governs reads of this statement kind, or written
// and the policy covers the kind (an INSERT target only through a
// row-modifying conflict arm; what a data-modifying CTE writes or reads
// under that CTE's kind), the rules analyzeApplicability applies to a
// designated table. over is the non-maximal overread set
// (overreadDeep): a view read only there is a read too. A name is
// matched to every catalog view sharing its "may" key, whatever its
// schema, and a CTE of the same name does not hide the view: both err
// towards refusing. A table that returns rows of other relations by its
// definition is judged like a view, unless joined says that the query
// reads only those of its rows that the policy scopes. A governed name the
// snapshot does not hold is reported too (outside); named is what each
// rendering names, the maximal one included.
func viewReadFor(p *Policy, may func(string) string, relationsVersion, readsVersion int, rel *CatalogRelations, kind dialect.StmtKind,
	rels []topRel, deep []dialect.TableRef, over map[string]bool, named []namedRelations, conflict conflictArm, nested []dialect.NestedDML,
	joined func(*cache.Table) bool) (viewRead, bool) {

	if rel == nil {
		return viewRead{}, false
	}
	rel.read()
	cat := rel.cat
	// A catalog without the dialect's current relations record does not
	// say which tables share rows: every one may share them with a
	// designated one.
	unrecorded := cat.Inheritance < relationsVersion
	// Inheritance (design 14 §17): a child's rows are also the rows of
	// every relation it inherits from, so two relations return common
	// rows when one inherits from the other or a third inherits from
	// both. shares reports how relation n returns rows of a table the
	// policy designates.
	shares := func(n cache.RelName) (viewRead, bool) {
		for _, par := range rel.ancestors[n] {
			if p.designates(may, par.Name) {
				return viewRead{view: n.Name, table: par.Name, child: true}, true
			}
		}
		for _, d := range rel.descendants[n] {
			if p.designates(may, d.Name) {
				return viewRead{view: n.Name, table: d.Name, parent: true}, true
			}
		}
		for _, d := range rel.descendants[n] {
			for _, par := range rel.ancestors[d] {
				if par != n && p.designates(may, par.Name) {
					return viewRead{view: n.Name, table: par.Name, shared: true, via: d.Name}, true
				}
			}
		}
		if unrecorded {
			return viewRead{view: n.Name, unrecorded: true}, true
		}
		return viewRead{}, false
	}
	written := map[string]int{}
	for _, r := range rels {
		if r.Table != "" && (r.DMLTarget || kind == dialect.StmtInsert) {
			written[may(r.Table)]++
		}
	}
	// The kinds under which the statement's target is modified: its own
	// kind; for an INSERT only a row-modifying conflict arm; for an
	// UPDATE also a conflict arm that deletes other rows (SQLite UPDATE
	// OR REPLACE) — updateConflictTarget's rule.
	writes := p.appliesTo(kind)
	switch kind {
	case dialect.StmtInsert:
		writes = conflict.governedBy(p)
	case dialect.StmtUpdate:
		writes = writes || conflict.del && conflict.governedBy(p)
	}
	// A data-modifying CTE writes under its own kind, whatever the
	// outer statement is.
	// A relation it reads answers to that kind, too.
	nestedUse := map[string]bool{}
	nestedRel := map[cache.RelName]bool{} // the same, as the query writes them
	for _, d := range nested {
		if d.Table != "" && p.coversNested(d) {
			nestedUse[may(d.Table)] = true
			nestedRel[cache.RelName{Schema: d.Schema, Name: d.Table}] = true
		}
		if p.governsReads(d.Kind) {
			for _, r := range d.Reads {
				nestedUse[may(r.Name)] = true
				nestedRel[cache.RelName{Schema: r.Schema, Name: r.Name}] = true
			}
		}
	}
	reads := p.governsReads(kind)
	total := map[string]int{}
	spelled := map[string]string{} // a key's name as the query writes it
	var order []string
	for _, tr := range deep {
		k := may(tr.Name)
		if total[k] == 0 {
			order = append(order, k)
			spelled[k] = tr.Name
		}
		total[k]++
	}
	overKeys := make([]string, 0, len(over))
	for k := range over {
		if total[k] == 0 {
			overKeys = append(overKeys, k)
		}
		total[k]++
	}
	slices.Sort(overKeys)
	for _, k := range append(order, overKeys...) {
		governed := (written[k] > 0 && writes) || (total[k] > written[k] && reads) || nestedUse[k]
		if !governed {
			continue
		}
		name := cmp.Or(spelled[k], k)
		if unrecorded && p.designates(may, name) && dialect.HasMergeTables(rel.profile) {
			return viewRead{view: name, unrecorded: true, designated: true}, true
		}
		for _, c := range rel.named[k] {
			if p.designates(may, c.name.Name) {
				if vr, ok := rel.mergeColumnsRead(c); ok {
					return vr, true
				}
				continue
			}
			v := c.tbl
			if v != nil && !v.IsView && v.ReadsUnknown {
				return viewRead{view: v.Name, unknown: true, virtual: true}, true
			}
			if v != nil && !v.IsView {
				for _, r := range v.Reads {
					scoped := v.ContentRowid != nil && v.ContentRowid.Table == r && joined(v)
					if p.designates(may, r.Name) && !scoped {
						return viewRead{view: v.Name, table: r.Name, virtual: true, content: v.ContentRowid}, true
					}
				}
			}
			if v == nil || !v.IsView {
				if vr, ok := shares(c.name); ok {
					return vr, true
				}
				continue
			}
			if outdated := !cat.HasViewReads(readsVersion); outdated || v.ReadsUnknown {
				return viewRead{view: v.Name, unknown: true, outdated: outdated}, true
			}
			for _, r := range v.Reads {
				if p.designates(may, r.Name) {
					return viewRead{view: v.Name, table: r.Name}, true
				}
			}
			// The view reads a relation that returns rows of a designated
			// table, or (no inheritance record) a table that may.
			for _, r := range v.Reads {
				if t := rel.byName[r]; t != nil && t.IsView {
					continue
				}
				if vr, ok := shares(r); ok {
					vr.throughView, vr.dep, vr.view = true, r.Name, v.Name
					return vr, true
				}
				// Every read PostgreSQL and MySQL record has a schema; a
				// SQLite name without one is a WITH entry of the body or
				// a relation of main.
				if r.Schema != "" && rel.outside(dialect.TableRef{Schema: r.Schema, Name: r.Name}) {
					return viewRead{view: v.Name, name: v.Name, outside: true, throughView: true, dep: r.Schema + "." + r.Name}, true
				}
			}
		}
		// An outdated record can leave out the relation the query reads,
		// also when it holds one of that name in another schema: nothing
		// says what the query reads.
		if unrecorded && !p.designates(may, name) {
			return viewRead{view: name, unrecorded: true}, true
		}
	}
	// Names the snapshot does not hold. Here the schema is part of the
	// name, so what is only written is told from what is read: `INSERT
	// INTO reporting.t SELECT … FROM app.t` reads app.t alone. A name the
	// statement defines itself counts for neither, and the target of a
	// nested INSERT is only written. A MERGE, a conflict arm that modifies
	// rows and a nested UPDATE or DELETE keep their target among the reads,
	// as for a designated table.
	target := map[cache.RelName]int{}
	for _, r := range rels {
		if r.Table != "" && (r.DMLTarget || kind == dialect.StmtInsert) {
			target[cache.RelName{Schema: r.Schema, Name: r.Table}]++
		}
	}
	for _, in := range named {
		read := map[cache.RelName]int{}
		for _, r := range in.deep {
			if !r.Local {
				read[cache.RelName{Schema: r.Schema, Name: r.Name}]++
			}
		}
		for n, c := range target {
			read[n] -= c
		}
		for _, d := range in.nested {
			if d.Kind == dialect.StmtInsert && !d.Upsert && !d.Merge {
				read[cache.RelName{Schema: d.Schema, Name: d.Table}]--
			}
		}
		for _, r := range in.deep {
			n := cache.RelName{Schema: r.Schema, Name: r.Name}
			governed := (target[n] > 0 && writes) || (read[n] > 0 && reads) || nestedRel[n]
			if !governed || !rel.outside(r) || p.designates(may, r.Name) {
				continue
			}
			name := r.Name
			if r.Schema != "" {
				name = r.Schema + "." + name
			}
			return viewRead{view: name, name: r.Name, outside: true}, true
		}
	}
	return viewRead{}, false
}
