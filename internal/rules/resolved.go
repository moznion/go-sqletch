package rules

import (
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/moznion/go-sqletch/internal/ast"
	"github.com/moznion/go-sqletch/internal/cache"
	"github.com/moznion/go-sqletch/internal/diagnostics"
	"github.com/moznion/go-sqletch/internal/dialect"
	"github.com/moznion/go-sqletch/internal/template"
)

// CheckResolved runs the catalog-dependent rule pass on the parsed
// maximal rendering: R3 (resolution-based guarded scope), R2's star
// expansion, ambiguity detection, and the planner-sensitive
// combination table. See docs/design/03-structural-rules.md §6–7.
//
// R3 judges every reference to a relation: column references, a bare
// name the engine reads as a relation's row (dialect.RowReferences),
// `alias.*` outside the top-level select list (which is R2's), and the
// locking clause's table list (ColRef.Relation).
//
// Qualified column references are resolved innermost-first (design 03
// §6): a qualifier introduced by an enclosing subquery scope
// (ColRef.ScopeAliases) shadows a same-named top-level relation, so the
// reference binds locally and the top-level guard is not re-derived for
// it; a correlated qualified reference (qualifier absent from every
// enclosing subquery FROM) is still checked. On MySQL and SQLite the
// inner relation shadows only when it can have the column. An
// unqualified name in a subquery is the statement's own relation's when
// nothing in the enclosing subqueries can define it (ColRef.Scope,
// ColRef.ScopeOutputs). Where the facts do not say what a name reads,
// and a relation that the reference can rely on may have it, the
// reference stays unreported.
func CheckResolved(profile dialect.LexerProfile, q *template.QueryTemplate, maxR ast.Rendering,
	maxTree dialect.Tree, cat *cache.Catalog) []diagnostics.Diagnostic {

	var diags []diagnostics.Diagnostic
	res := newResolver(profile, q, maxR, maxTree, cat)
	res.definedNames(maxTree.DerivedRels(), maxTree.CTEs())

	// R3: every reference resolving into an optional join must be
	// guarded at least as strongly as the join: a column reference, the
	// relation's row (a bare name that is no column, where the engine
	// reads one so), `alias.*` inside an expression or a subquery, and an
	// entry of the locking clause's table list.
	for _, cr := range maxTree.ColumnRefs() {
		if len(cr.Fields) == 0 {
			continue
		}
		field := cr.Fields[len(cr.Fields)-1]
		refGuards := res.guardsAt(cr.Loc)
		var cands []*relInfo
		switch {
		case cr.Relation:
			// A locking clause or a DELETE list names relations of the statement's own
			// FROM clause, by alias when there is one — the key byMay
			// has. Every relation the name MAY be must cover it.
			cands = res.named(cr.Fields)
		case cr.Star:
			// A top-level `alias.*` select item is R2's finding.
			if _, ok := res.starItems[cr.Loc]; ok {
				continue
			}
			// Innermost-first, like a qualified column below.
			if res.starInScope(cr) {
				continue
			}
			cands = res.named(cr.Fields)
		case len(cr.Fields) >= 2:
			qualifier := cr.Fields[len(cr.Fields)-2]
			// Innermost-first resolution: a qualifier introduced by a
			// nearer subquery scope shadows a same-named top-level
			// relation, so this reference does not touch the top-level
			// join and its guard must not be re-derived here (design 03
			// §6). A correlated reference whose qualifier is absent from
			// every enclosing subquery FROM is not shadowed and is
			// checked as before, preserving the correlated-ref guarantee.
			//
			// Only a two-field ref (alias.column) can be alias-shadowed: a
			// three-or-more-field ref is schema-qualified
			// (schema.table.column) and a bare FROM alias — which carries
			// no schema — can never shadow it, so such a reference is
			// always resolved and checked against the top-level relation.
			//
			// Shadowing SKIPS the check, so it needs a name the engine
			// certainly binds to the inner scope ("must" key); the
			// relations the qualifier is checked against are every one it
			// MAY name under some server configuration ("may" key) — a
			// guard on any of them must cover the reference (fail closed).
			cands = res.named(cr.Fields[:len(cr.Fields)-1])
			if len(cr.Fields) == 2 && res.scopeContains(cr.ScopeAliases, qualifier) {
				if !res.names.QualifierFallsThrough || res.scopeDefines(cr.Scope, qualifier, field) {
					continue
				}
				// The engine goes on to the enclosing query's relation of
				// that name, when that one has the column.
				cands = res.having(cands, field)
			}
		default:
			name := field
			if cr.InSubquery {
				cands = res.outerCandidates(cr, name, refGuards)
				break
			}
			// An output alias takes the name only where the engine reads
			// an output column. Every engine reads one first in an ORDER
			// BY item that is the name and nothing else; inside an ORDER
			// BY expression, and in WHERE/HAVING/ON, the name is a column
			// (or a row) of a FROM item, so the guard must still be
			// resolved even when the name equals an output alias. Skipping
			// on name equality alone masked R3 for a guarded-column
			// reference sharing an alias's spelling (F2).
			alias := res.outputAliases[res.colFold(name)]
			if alias && res.orderByNames[cr.Loc] || cr.OutputFirst && res.hasName(cr.Outputs, name) {
				continue
			}
			cands = res.columnCandidates(name, res.visible(cr))
			if len(cands) > 1 {
				diags = append(diags, diagnostics.Errorf(diagnostics.CodeAmbiguousRef,
					res.spanAt(cr.Loc, len(name)),
					"unqualified column %q matches %d relations; qualify it", name, len(cands)))
				continue
			}
			cands = res.settle(cr, name, cands)
			if len(cands) == 0 {
				// A GROUP BY item that is the name and nothing else reads a
				// column first and an output column second, never a row.
				cands = res.unlistedCandidates(cr, name, refGuards, alias && res.groupByNames[cr.Loc], false)
			}
		}
		for _, rel := range cands {
			if len(rel.guards) == 0 || supersetAtoms(refGuards, rel.guards) {
				continue
			}
			diags = append(diags, diagnostics.Errorf(diagnostics.CodeScopeViolation,
				res.spanAt(cr.Loc, len(field)),
				"%q resolves to the optional join %q guarded by %s, but this reference is not covered by that guard (R3)",
				field, rel.name(), atomsString(rel.guards)).
				WithHint("move this reference inside @if-present(%s)", atomsParamList(rel.guards)))
			break
		}
	}

	diags = append(diags, res.checkMergingJoins(maxTree.MergingJoins())...)

	// R2: SELECT * must not expand into optional-join columns.
	allRelations := func(clause string, loc int) {
		for _, rel := range res.rels {
			if len(rel.guards) > 0 {
				diags = append(diags, diagnostics.Errorf(diagnostics.CodeStarExpansion,
					res.spanAt(loc, 1),
					"%s * would include columns of the optional join %q, changing the result shape per shape (R2)", clause, rel.name()).
					WithHint("list the skeleton columns explicitly or use a qualified star"))
				return
			}
		}
	}
	// A qualified star of a RETURNING list is a column reference to R3.
	if rt, ok := maxTree.(dialect.ReturningRows); ok {
		for _, it := range rt.ReturningItems() {
			if it.AllRelations {
				allRelations("RETURNING", it.Loc)
			}
		}
	}
	for _, ti := range maxTree.TargetItems() {
		if !ti.Star {
			continue
		}
		if ti.Qualifier == "" {
			allRelations("SELECT", ti.Loc)
			continue
		}
		for _, rel := range res.named(res.starPath(ti)) {
			if len(rel.guards) > 0 {
				diags = append(diags, diagnostics.Errorf(diagnostics.CodeStarExpansion,
					res.spanAt(ti.Loc, len(ti.Qualifier)),
					"%s.* projects columns of an optional join; optional joins may not contribute result columns (R2)", ti.Qualifier))
				break
			}
		}
	}

	// R7 companion warning: an optional NOT NULL column without a
	// default fails at execution time in shapes that omit it —
	// prepare-level verification cannot see that (spec: known limits).
	if maxTree.Kind() == dialect.StmtInsert && len(q.InsertColGuards) > 0 && cat != nil {
		if rels := maxTree.Relations(); len(rels) > 0 {
			if tbl := cat.Lookup(rels[0].Table); tbl != nil {
				for _, gi := range q.InsertColGuards {
					name := strings.Trim(gi.Name, `"`)
					// Fold both sides like R2/R3: a mixed-case NOT NULL
					// column resolves at runtime on a case-insensitive
					// dialect, so an exact-string lookup would silently miss
					// it (F3).
					if c := res.col(tbl, name); c != nil && c.NotNull && !c.HasDefault {
						diags = append(diags, diagnostics.Warnf(diagnostics.CodeOptionalInsertNotNull, gi.Span,
							"column %q is NOT NULL without a default; shapes omitting it will fail at execution time", name).
							WithHint("add a database default, or make the column unconditional"))
					}
				}
			}
		}
	}

	// Planner-sensitive combinations: FOR UPDATE/SHARE cannot lock the
	// nullable side of an outer join — with a guarded LEFT JOIN this
	// fails only in guard-on shapes, invisibly to prepare (spec:
	// Verification Model known limits).
	if maxTree.HasLockingClause() {
		for _, rel := range res.rels {
			if len(rel.guards) > 0 && rel.Join == dialect.JoinLeft {
				diags = append(diags, diagnostics.Errorf(diagnostics.CodePlannerSensitive,
					rel.fragSpan(q),
					"FOR UPDATE/SHARE combined with an optional LEFT JOIN fails at plan time in shapes where the join is active").
					WithHint("use an INNER join, an EXISTS predicate, or drop the locking clause"))
			}
		}
	}
	return diags
}

type relInfo struct {
	dialect.RelRef
	guards []template.GuardAtom
	// table is the catalog table the relation names exactly (nil when
	// none); mayTables is every catalog table it MAY name under some
	// server configuration (the "may" relation key) — the candidates an
	// unqualified column reference is checked against.
	table     *cache.Table
	mayTables []*cache.Table
	frag      *template.IfPresent
	// outNames is the column-folded set of a derived table's output
	// column names when its select list states every one of them; nil
	// when the names are not known.
	outNames map[string]bool
	// merged is what a later USING or NATURAL join can find in the
	// relation: outNames' counterpart for every dialect, CTEs included.
	merged mergedNames
}

// mergedNames are the column names of a relation that the statement
// itself defines (a derived table, a CTE). defined is false for any other
// relation; names is nil when they are not known.
type mergedNames struct {
	defined bool
	names   map[string]bool
}

func (r *relInfo) name() string {
	if r.Alias != "" {
		return r.Alias
	}
	return r.Table
}

// columnsUnknown reports that the catalog does not say which column names
// the relation has: it names no catalog table (a derived table, a CTE, a
// table function), or a column alias list renames its columns.
func (r *relInfo) columnsUnknown() bool {
	return len(r.mayTables) == 0 || r.Renamed || len(r.ColumnAliases) > 0 || r.JoinColumnsRenamed
}

func (r *relInfo) fragSpan(q *template.QueryTemplate) diagnostics.Span {
	if r.frag != nil {
		return r.frag.Span
	}
	return q.HeaderSpan
}

type resolver struct {
	q    *template.QueryTemplate
	maxR ast.Rendering
	rels []*relInfo
	// mergesFirst is dialect.MergesFirstColumn.
	mergesFirst bool
	// partialLists is dialect.ColumnListIsPartial.
	partialLists bool
	// byMay maps a relation name's (alias else table) "may" key to every
	// relation carrying it: a qualifier is checked against all relations
	// it could name under some server configuration (F3; MySQL's
	// lower_case_table_names). byMust is the same under the "must" key.
	byMay  map[string][]*relInfo
	byMust map[string][]*relInfo
	// outputAliases is keyed by column-folded alias name.
	outputAliases map[string]bool
	// orderByNames and groupByNames hold the parsed-SQL byte offset of
	// every statement-level ORDER BY / GROUP BY item that is one
	// unqualified name and nothing else: the only positions where a name
	// can be an output alias (F2). A position the facade does not report
	// gets no exemption.
	orderByNames, groupByNames map[int]bool
	// starItems holds the parsed-SQL byte offset of every top-level
	// `qualifier.*` select item, with its qualifier as written: R2 judges
	// those, so R3 leaves them.
	starItems map[int][]string
	// mergedNames holds the folded names that the FROM joins merge with
	// USING; mergedAny says that a NATURAL join merges others.
	mergedNames map[string]bool
	mergedAny   bool
	// readsRow reports whether the engine can read an unqualified name
	// that is no column as a relation's row (dialect.RowReferences).
	readsRow func(string) bool
	// names is how the engine finds a name; implicit holds the
	// column-folded names of its ImplicitColumns. hasCatalog is false
	// when no catalog was given: then no name is judged by its absence.
	names      dialect.Resolution
	implicit   map[string]bool
	hasCatalog bool
	catalog    []cache.Table
	// colFold is the engine's column-name key; relMay/relMust are its
	// relation-name keys (dialect.IdentFolds).
	colFold, relMay, relMust func(string) string
}

func newResolver(profile dialect.LexerProfile, q *template.QueryTemplate, maxR ast.Rendering,
	maxTree dialect.Tree, cat *cache.Catalog) *resolver {

	res := &resolver{
		q: q, maxR: maxR,
		byMay:         map[string][]*relInfo{},
		byMust:        map[string][]*relInfo{},
		outputAliases: map[string]bool{},
		orderByNames:  map[int]bool{},
		groupByNames:  map[int]bool{},
		starItems:     map[int][]string{},
		colFold:       dialect.ColumnFold(profile),
		mergesFirst:   dialect.MergesFirstColumn(profile),
		partialLists:  dialect.ColumnListIsPartial(profile),
		readsRow:      func(name string) bool { return dialect.NameReadsRow(profile, name) },
	}
	res.relMay, res.relMust = dialect.RelationFolds(profile)
	res.names = dialect.ResolutionOf(profile)
	res.implicit, res.hasCatalog = map[string]bool{}, cat != nil
	if cat != nil {
		res.catalog = cat.Tables
	}
	for _, n := range res.names.ImplicitColumns {
		res.implicit[res.colFold(n)] = true
	}
	using, natural := maxTree.MergedColumns()
	res.mergedNames, res.mergedAny = res.nameSet(using), natural
	derived := maxTree.DerivedRels()
	for _, rr := range maxTree.Relations() {
		ri := &relInfo{RelRef: rr}
		if rr.Derived > 0 && rr.Derived <= len(derived) &&
			!rr.Renamed && len(rr.ColumnAliases) == 0 && !rr.JoinColumnsRenamed {
			ri.outNames = res.outputNames(derived[rr.Derived-1].Tree, 0)
		}
		if frag := res.fragAt(rr.Loc); frag != nil {
			ri.guards = frag.Guards
			ri.frag = frag
		}
		if cat != nil && rr.Table != "" {
			ri.table = cat.Lookup(rr.Table)
			ri.mayTables = res.tablesNamed(rr.Schema, rr.Table)
		}
		res.rels = append(res.rels, ri)
		if n := ri.name(); n != "" {
			res.byMay[res.relMay(n)] = append(res.byMay[res.relMay(n)], ri)
			res.byMust[res.relMust(n)] = append(res.byMust[res.relMust(n)], ri)
		}
		if n := rr.JoinAlias; n != "" {
			res.byMay[res.relMay(n)] = append(res.byMay[res.relMay(n)], ri)
		}
	}
	for _, ti := range maxTree.TargetItems() {
		if ti.Name != "" {
			res.outputAliases[res.colFold(ti.Name)] = true
		}
		if ti.Star && ti.Qualifier != "" && ti.Loc >= 0 {
			res.starItems[ti.Loc] = nil
		}
	}
	for _, cr := range maxTree.ColumnRefs() {
		if _, ok := res.starItems[cr.Loc]; ok && cr.Star {
			res.starItems[cr.Loc] = cr.Fields
		}
	}
	for _, loc := range maxTree.OrderByNameLocs() {
		if loc >= 0 {
			res.orderByNames[loc] = true
		}
	}
	for _, loc := range maxTree.GroupByNameLocs() {
		if loc >= 0 {
			res.groupByNames[loc] = true
		}
	}
	return res
}

// named returns every relation that a name as written (`orgs`,
// `db.orgs`) MAY denote. Two stated schemas that differ under every
// server configuration rule a relation out, whether it has an alias or
// not; a schema that only one side states does not.
func (res *resolver) named(path []string) []*relInfo {
	rels := res.byMay[res.relMay(path[len(path)-1])]
	if len(path) < 2 {
		return rels
	}
	schema := res.relMay(path[len(path)-2])
	var out []*relInfo
	for _, rel := range rels {
		if rel.Schema == "" || res.relMay(rel.Schema) == schema {
			out = append(out, rel)
		}
	}
	return out
}

// starPath returns the relation name of a `qualifier.*` select item as
// written.
func (res *resolver) starPath(ti dialect.TargetItem) []string {
	if path := res.starItems[ti.Loc]; len(path) > 0 {
		return path
	}
	return []string{ti.Qualifier}
}

// scopeContains reports whether qualifier certainly names one of the
// enclosing subquery scope names ("must" key: shadowing skips a check,
// so a name that only MAY match must not shadow).
func (res *resolver) scopeContains(scope []string, qualifier string) bool {
	q := res.relMust(qualifier)
	for _, s := range scope {
		if res.relMust(s) == q {
			return true
		}
	}
	return false
}

// tablesNamed returns every catalog table that a table name as written
// MAY denote.
func (res *resolver) tablesNamed(schema, name string) []*cache.Table {
	var out []*cache.Table
	for i := range res.catalog {
		t := &res.catalog[i]
		if res.relMay(t.Name) == res.relMay(name) && (schema == "" || res.relMay(t.Schema) == res.relMay(schema)) {
			out = append(out, t)
		}
	}
	return out
}

// scopeDefines reports whether a FROM item of an enclosing subquery can
// have the column: any item when qualifier is "", else one that certainly
// has that name. An item whose columns are not known can have any.
func (res *resolver) scopeDefines(scope []dialect.ScopeItem, qualifier, col string) bool {
	return slices.ContainsFunc(scope, func(it dialect.ScopeItem) bool {
		if qualifier != "" && res.relMust(it.Name) != res.relMust(qualifier) {
			return false
		}
		if it.Table == "" || it.Renamed {
			return true
		}
		tables := res.tablesNamed(it.Schema, it.Table)
		return len(tables) == 0 || res.implicit[res.colFold(col)] ||
			slices.ContainsFunc(tables, func(t *cache.Table) bool { return res.col(t, col) != nil })
	})
}

// canHave reports whether one of the statement's own relations can have
// the column, as a SQLite generated column too, which the catalog does not
// list.
func (res *resolver) canHave(rel *relInfo, col string) bool {
	has, known := res.hasColumn(rel, col)
	return has || !known || res.implicit[res.colFold(col)] || res.mergesFirst && rel.canGenerate()
}

// having returns the relations among rels that can have the column.
func (res *resolver) having(rels []*relInfo, col string) []*relInfo {
	return slices.DeleteFunc(slices.Clone(rels), func(rel *relInfo) bool { return !res.canHave(rel, col) })
}

// hasName reports whether one of the output columns has the name.
func (res *resolver) hasName(outputs []string, name string) bool {
	return slices.ContainsFunc(outputs, func(out string) bool { return res.colFold(out) == res.colFold(name) })
}

// visible returns the statement's own relations that an unqualified name of
// the reference can read.
func (res *resolver) visible(cr dialect.ColRef) []*relInfo {
	if cr.Visible == (dialect.RelRange{}) {
		return res.rels
	}
	return res.relsAt(cr.Visible)
}

// outerCandidates returns the optional relations of the statement that an
// unqualified name in a subquery can only read, or nil when something else
// may define it: an enclosing subquery, or a relation of the statement that
// the reference can rely on.
func (res *resolver) outerCandidates(cr dialect.ColRef, name string, refGuards []template.GuardAtom) []*relInfo {
	if !res.hasCatalog || cr.Detached || res.scopeDefines(cr.Scope, "", name) || res.hasName(cr.ScopeOutputs, name) {
		return nil
	}
	cands := res.columnCandidates(name, res.visible(cr))
	if len(cands) == 0 {
		return res.unlistedCandidates(cr, name, refGuards, false, res.scopeContains(cr.ScopeAliases, name))
	}
	cands = res.settle(cr, name, cands)
	if slices.ContainsFunc(cands, func(rel *relInfo) bool { return !uncovered(rel, refGuards) }) {
		return nil
	}
	return cands
}

// starInScope reports whether a `name.*` reference inside a subquery
// certainly reads a relation of an enclosing subquery scope, not one of
// the statement's own FROM clause.
//
// An unqualified name binds to the nearest relation of that name. A
// schema-qualified one (`public.orgs.*`) binds only to a table that has
// no alias (ScopeItem.Aliased): it passes by an alias of that spelling
// (`FROM audits AS orgs`). A table that states no schema is one of a
// schema that search_path decides, so it is no proof against an outer
// relation that states the star's schema. An outer one that states none
// is the same table, and then only both or neither can be meant.
func (res *resolver) starInScope(cr dialect.ColRef) bool {
	name := cr.Fields[len(cr.Fields)-1]
	if len(cr.Fields) == 1 {
		return res.scopeContains(cr.ScopeAliases, name)
	}
	schema := cr.Fields[len(cr.Fields)-2]
	stated := slices.ContainsFunc(res.named(cr.Fields), func(rel *relInfo) bool {
		return rel.Alias == "" && rel.Schema != ""
	})
	return slices.ContainsFunc(cr.Scope, func(it dialect.ScopeItem) bool {
		return !it.Aliased && it.Table != "" && res.relMust(it.Table) == res.relMust(name) &&
			(it.Schema == "" && !stated || res.relMust(it.Schema) == res.relMust(schema))
	})
}

// outputNames returns the column-folded output column names of a derived
// table's body, or nil when its select list does not state every one: a
// star, an item that is neither aliased nor a bare column (the engine
// derives such a name from the expression), a set operation, VALUES. The
// first listed columns are left out: a column list names them.
func (res *resolver) outputNames(body dialect.Tree, listed int) map[string]bool {
	if body == nil || body.HasSetOperation() {
		return nil
	}
	items := body.TargetItems()
	if len(items) == 0 {
		return nil
	}
	stated := make([]string, 0, len(items))
	for i, ti := range items {
		switch {
		case ti.Star:
			return nil
		case i < listed:
		case ti.Name != "":
			stated = append(stated, ti.Name)
		case len(ti.Column) > 0:
			stated = append(stated, ti.Column[len(ti.Column)-1])
		default:
			return nil
		}
	}
	return res.nameSet(stated)
}

// nameSet returns the column-folded set of the output names a statement
// states, or nil when SQLite gives one of them another name: it renames a
// repeated one (`k`, `k:1`). The other engines keep both.
func (res *resolver) nameSet(stated []string) map[string]bool {
	names := make(map[string]bool, len(stated))
	for _, n := range stated {
		names[res.colFold(n)] = true
	}
	if res.mergesFirst && len(names) < len(stated) {
		return nil
	}
	return names
}

// mayDefine reports whether rel, whose column names the catalog does not
// give, can define the unqualified name of the reference at loc.
func (res *resolver) mayDefine(rel *relInfo, name string, loc int) bool {
	if slices.Contains(rel.ArgRefs, loc) {
		return false // the reference is an argument of this table function
	}
	if rel.outNames != nil {
		return rel.outNames[res.colFold(name)]
	}
	return rel.merged.names == nil || rel.merged.names[res.colFold(name)]
}

// fragAt returns the @if-present fragment whose rendered range covers
// the given rendered offset, or nil for skeleton/@choose positions.
func (res *resolver) fragAt(loc int) *template.IfPresent {
	if loc < 0 {
		return nil
	}
	for _, fr := range res.maxR.Frags {
		if loc >= fr.Start && loc < fr.End {
			if ip, ok := fr.Item.(*template.IfPresent); ok {
				return ip
			}
			return nil
		}
	}
	return nil
}

// guardsAt returns the guard set of the fragment enclosing a rendered
// offset. Skeleton and @choose case positions have the empty set.
func (res *resolver) guardsAt(loc int) []template.GuardAtom {
	if frag := res.fragAt(loc); frag != nil {
		return frag.Guards
	}
	return nil
}

// col looks a column up in a catalog table under the dialect's
// identifier folding, so a mixed-case name matches on a
// case-insensitive dialect (F3).
func (res *resolver) col(tbl *cache.Table, name string) *cache.Column {
	folded := res.colFold(name)
	for i := range tbl.Cols {
		if res.colFold(tbl.Cols[i].Name) == folded {
			return &tbl.Cols[i]
		}
	}
	return nil
}

// settle narrows cands, the relations that may have the column, to those
// that certainly have it (hasColumn), when there is one: a relation whose
// name can also mean a table without the column then does not have it, or
// the name would be ambiguous. A name that a join merges is not ambiguous,
// and keeps them all.
func (res *resolver) settle(cr dialect.ColRef, name string, cands []*relInfo) []*relInfo {
	if res.mergedAny || res.mergedNames[res.colFold(name)] {
		return cands
	}
	var certain []*relInfo
	for _, rel := range res.visible(cr) {
		if has, _ := res.hasColumn(rel, name); has {
			certain = append(certain, rel)
		}
	}
	if len(cands) == 0 || len(certain) == 0 {
		return cands
	}
	return certain
}

// columnCandidates returns every relation of rels an unqualified column
// reference may bind to: one whose name MAY denote a catalog table
// (mayTables) having the column. A CTE that hides a catalog table of its
// name has the columns it states, not the table's.
func (res *resolver) columnCandidates(col string, rels []*relInfo) []*relInfo {
	var out []*relInfo
	for _, rel := range rels {
		if rel.merged.names != nil && !rel.merged.names[res.colFold(col)] {
			continue
		}
		for _, t := range rel.mayTables {
			if res.col(t, col) != nil {
				out = append(out, rel)
				break
			}
		}
	}
	return out
}

// checkMergingJoins applies R3 to the column names that a USING or
// NATURAL join compares. Its left column comes from whatever relation in
// front of the join has one. When that is an optional join's, the shape
// without it compares another relation's column, or none (a NATURAL join
// without common columns is a cross join): valid SQL with another
// meaning.
func (res *resolver) checkMergingJoins(joins []dialect.MergingJoin) []diagnostics.Diagnostic {
	var diags []diagnostics.Diagnostic
	for _, j := range joins {
		left, right := res.relsAt(j.Left), res.relsAt(j.Right)
		if len(left) == 0 || len(right) == 0 {
			continue
		}
		uncovered := func(rel *relInfo) bool {
			return len(rel.guards) > 0 && !supersetAtoms(right[0].guards, rel.guards)
		}
		kind, names, listed := "USING", j.Using, true
		if j.Natural {
			kind = "NATURAL"
			names, listed = res.columnNames(right)
		}
		name, rel := "", (*relInfo)(nil)
		for _, n := range names {
			if rel = res.mergedFrom(left, n, !j.Natural, uncovered); rel != nil {
				name = n
				break
			}
		}
		if rel == nil && !listed {
			if i := slices.IndexFunc(left, uncovered); i >= 0 {
				rel = left[i]
			}
		}
		if rel == nil {
			continue
		}
		what := "the common columns of this NATURAL join can include columns"
		if name != "" {
			what = fmt.Sprintf("this %s join compares column %q", kind, name)
			if has, _ := res.hasColumn(rel, name); !has {
				what = fmt.Sprintf("this %s join can compare a column %q that the catalog does not list (a SQLite generated column, a relation whose column names are not known, or a table name that several schemas have)", kind, name)
			}
		}
		diags = append(diags, diagnostics.Errorf(diagnostics.CodeScopeViolation,
			res.spanAt(right[0].Loc, len(right[0].Table)),
			"%s of the optional join %q guarded by %s, but the join is not covered by that guard; without it the join would have another condition (R3)",
			what, rel.name(), atomsString(rel.guards)).
			WithHint("write the condition with ON over relations that are in every shape, or move this join inside @if-present(%s)", atomsParamList(rel.guards)))
	}
	return diags
}

// definedNames fills merged for the relations the statement defines.
func (res *resolver) definedNames(derived []dialect.SubRel, ctes []dialect.CTEDef) {
	for _, rel := range res.rels {
		var columns []string
		var body dialect.Tree
		switch {
		case rel.Table == "":
			rel.merged.defined = true
			same := func(a string) bool { return a == rel.Alias }
			i := slices.IndexFunc(derived, func(d dialect.SubRel) bool { return same(d.Alias) })
			if i < 0 || slices.ContainsFunc(derived[i+1:], func(d dialect.SubRel) bool { return same(d.Alias) }) ||
				slices.ContainsFunc(res.rels, func(o *relInfo) bool { return o != rel && o.Table == "" && same(o.Alias) }) {
				continue // a table function, or not the only item of that name
			}
			columns, body = derived[i].Columns, derived[i].Tree
		case rel.Schema == "" && !rel.DMLTarget: // a statement writes to a table, never to a CTE
			i := slices.IndexFunc(ctes, func(c dialect.CTEDef) bool { return res.relMay(c.Name) == res.relMay(rel.Table) })
			if i < 0 {
				continue
			}
			rel.merged.defined = true
			if res.relMust(ctes[i].Name) != res.relMust(rel.Table) {
				continue // the CTE or a table, depending on the server
			}
			columns, body = ctes[i].Columns, ctes[i].Tree
		default:
			continue
		}
		if rel.Renamed || len(rel.ColumnAliases) > 0 || rel.JoinColumnsRenamed {
			continue
		}
		names := res.nameSet(columns)
		if len(columns) == 0 || res.partialLists {
			rest := res.outputNames(body, len(columns))
			if rest == nil {
				continue // and the list may not name them all
			}
			maps.Copy(names, rest)
		}
		rel.merged.names = names
	}
}

// relsAt returns the relations in r, without a copy.
func (res *resolver) relsAt(r dialect.RelRange) []*relInfo {
	to := min(r.To, len(res.rels))
	return res.rels[min(r.From, to):to:to]
}

// mergedFrom returns the optional relation among left that a merging
// join can take its column name from, or nil. The engine takes the first
// relation that has the column (PostgreSQL and MySQL refuse a second one
// that no earlier join merged with it). A relation whose columns are not
// known can have it, and does not settle the question for a later one; on
// PostgreSQL and MySQL a later one that has it settles it for both,
// because two would be ambiguous. On SQLite, which takes the first, an
// optional table in front of the relation that has the column, or may have
// it, can have it too: the catalog lists no generated column.
// must says that some relation has the column: USING names it, and the
// engine has accepted the statement.
func (res *resolver) mergedFrom(left []*relInfo, name string, must bool, uncovered func(*relInfo) bool) *relInfo {
	var optional, unknown, generated, front *relInfo
	for _, rel := range left {
		has, known := res.hasColumn(rel, name)
		switch {
		case uncovered(rel):
			if has || !known && res.mergesFirst {
				return rel
			}
			if !known && unknown == nil {
				unknown = rel
			}
			if optional == nil && rel.canGenerate() {
				optional = rel
				if res.mergesFirst {
					generated = rel
				}
			}
		case has:
			return generated // an unknown one before it has no such column either
		case !known:
			must = false
			front = generated // nil when the unknown one stands first
		}
	}
	if unknown != nil {
		return unknown
	}
	if !must {
		return front
	}
	// The catalog lists the column in no relation: a table has it as a
	// SQLite generated column.
	return optional
}

// canGenerate reports whether r can be a table with generated columns,
// which the SQLite catalog does not list: no view, CTE or derived table.
func (r *relInfo) canGenerate() bool {
	return !r.merged.defined && slices.ContainsFunc(r.mayTables, func(t *cache.Table) bool { return !t.IsView })
}

// hasColumn reports whether rel has a column of that name, and whether
// that is known. It is not when rel's name can mean several tables (an
// unqualified name of two schemas) and only some of them have the column.
func (res *resolver) hasColumn(rel *relInfo, name string) (has, known bool) {
	if rel.merged.defined {
		return rel.merged.names[res.colFold(name)], rel.merged.names != nil
	}
	if rel.columnsUnknown() {
		return false, false
	}
	n := 0
	for _, t := range rel.mayTables {
		if res.col(t, name) != nil {
			n++
		}
	}
	return n == len(rel.mayTables), n == 0 || n == len(rel.mayTables)
}

// columnNames returns every column name of rels; ok is false when one of
// them has columns that are not known.
func (res *resolver) columnNames(rels []*relInfo) (names []string, ok bool) {
	ok = true
	for _, rel := range rels {
		switch {
		case rel.merged.names != nil:
			names = append(names, slices.Sorted(maps.Keys(rel.merged.names))...)
		case rel.merged.defined || rel.columnsUnknown():
			ok = false
		default:
			for _, t := range rel.mayTables {
				for _, c := range t.Cols {
					names = append(names, c.Name)
				}
			}
		}
	}
	return names, ok
}

// uncovered reports that rel is an optional join whose guard does not
// cover a reference under refGuards.
func uncovered(rel *relInfo, refGuards []template.GuardAtom) bool {
	return len(rel.guards) > 0 && !supersetAtoms(refGuards, rel.guards)
}

// unlistedCandidates returns the relations that an unqualified name which
// is no catalog column reads, for a reference under refGuards, or nil when
// that is not certain. output says that the name reads an output column if
// it is no column, innerRow that it is a relation of an enclosing subquery
// if it is a row.
//
// The engine reads a column first, and the catalog does not hold every
// column: a derived table, a CTE, a table function, a table missing from
// the catalog and a relation with a column alias list can define the
// name, unless the statement states their names (mayDefine). One that is
// in every shape of the reference may be what the name reads, and keeps it
// unreported. Without one, the name reads, in this order: an optional
// relation that states it, the row of the relation of that name
// (dialect.RowReferences), and an optional relation whose names are not
// known. The last is a conclusion from the statement being valid, so
// whatever else can define the name rules it out: an output alias, an
// implicit column, and on SQLite a generated column of a table, which the
// catalog does not list.
func (res *resolver) unlistedCandidates(cr dialect.ColRef, name string, refGuards []template.GuardAtom, output, innerRow bool) []*relInfo {
	folded := res.colFold(name)
	var stated, unknown []*relInfo
	generated := false
	for _, rel := range res.visible(cr) {
		switch optional := uncovered(rel, refGuards); {
		case !rel.columnsUnknown() && !rel.merged.defined:
			generated = generated || !optional && res.mergesFirst && rel.canGenerate()
		case !res.mayDefine(rel, name, cr.Loc):
		case !optional:
			return nil
		case rel.merged.names[folded]:
			stated = append(stated, rel)
		default:
			unknown = append(unknown, rel)
		}
	}
	if len(stated) > 0 && res.hasCatalog {
		return stated
	}
	if output {
		return nil
	}
	if res.readsRow(name) {
		if innerRow {
			return nil
		}
		if rows := res.byMay[res.relMay(name)]; len(rows) > 0 {
			return rows
		}
	}
	if cr.Returning && (folded == "old" || folded == "new") {
		return nil // can be the row of that name
	}
	if !res.hasCatalog || generated || res.implicit[folded] ||
		res.scopeDefines(cr.Scope, "", name) || res.hasName(cr.Outputs, name) {
		return nil
	}
	return unknown
}

// spanAt maps a rendered offset back to a template span of the given
// display length.
func (res *resolver) spanAt(loc, n int) diagnostics.Span {
	if loc < 0 {
		return res.q.HeaderSpan
	}
	tOff, _ := res.maxR.Map.ToTemplate(loc)
	return diagnostics.Span{File: res.q.HeaderSpan.File, Start: tOff, End: tOff + n}
}

func supersetAtoms(super, sub []template.GuardAtom) bool {
	for _, a := range sub {
		if !containsAtom(super, a) {
			return false
		}
	}
	return true
}

func atomsString(atoms []template.GuardAtom) string {
	return "`" + atomsParamList(atoms) + "`"
}

func atomsParamList(atoms []template.GuardAtom) string {
	var s strings.Builder
	for i, a := range atoms {
		if i > 0 {
			s.WriteString(", ")
		}
		s.WriteString(a.Param)
	}
	return s.String()
}
