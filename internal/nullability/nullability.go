// Package nullability decides, per result column, whether the
// generated Go field must be a pointer — under the spec's
// per-shape-sound discipline: narrowing uses only the skeleton;
// guarded fragments NEVER narrow. See docs/design/05-nullability.md.
//
// Correctness invariant: if Analyze reports a column non-nullable, no
// reachable shape can return NULL there. False positives (nullable
// verdicts for always-present values) cost a pointer, never a panic.
package nullability

import (
	"maps"
	"slices"

	"github.com/moznion/go-sqletch/internal/ast"
	"github.com/moznion/go-sqletch/internal/cache"
	"github.com/moznion/go-sqletch/internal/dialect"
	"github.com/moznion/go-sqletch/internal/template"
)

// funcWhitelist lists functions whose bare top-level call is total
// (never NULL) regardless of arguments. Additions require a per-shape
// soundness argument, not just "usually not null":
//   - count: always returns a bigint, 0 on empty input
//   - now:   always returns the transaction timestamp
//
// A name is trusted only while no user-defined function carries it
// (cache.Catalog.ShadowedBuiltins): every name here and in strictAggs
// must be listed in dialect.NullabilityBuiltins, which is what the
// snapshot looks for.
//
// Deliberately absent: coalesce (null when ALL args are null —
// needs argument analysis), sum/min/max (NULL on empty input).
var funcWhitelist = map[string]bool{
	"count": true,
	"now":   true,
}

// strictAggs are aggregates that return non-NULL whenever their
// argument is non-NULL on every input row AND every output row's
// group is non-empty — i.e. under a statement-level GROUP BY without
// grouping sets. Without GROUP BY the empty input yields one NULL
// row; with grouping sets the () set aggregates a possibly-empty
// input. FILTER clauses empty a group's aggregated input and OVER
// changes the semantics entirely — TargetItem.AggArg is nil for both.
// sum and avg are not strict where dialect.SumsCanBeNull.
var strictAggs = map[string]bool{
	"sum": true,
	"min": true,
	"max": true,
	"avg": true,
}

// Analyze returns nullable-ness per result column of desc.Columns.
//
// The discipline, mechanically:
//   - Guarded joins are ignored entirely. They are INNER/LEFT and
//     contribute no result columns (R2), so they can filter rows but
//     never null-extend a skeleton column. Reasoning "guarded INNER
//     join implies its FK is non-null" would be per-shape UNSOUND
//     (review counterexample F1b) — do not add it.
//   - No WHERE-based narrowing at all in v0.1, not even from skeleton
//     predicates (kept conservative; guarded-predicate narrowing is
//     never sound, F1a).
//   - Skeleton outer joins null-extend their side (RelRef.NullableSide,
//     computed by the frontend for LEFT/RIGHT/FULL).
//   - SrcRel provenance is trusted only when the source relation is
//     visibly PRESENT in the statement's own FROM list (schema-aware)
//     and no construct can smuggle provenance past Relations():
//     engines attribute columns THROUGH derived tables, CTEs, and
//     (on some engines) views to base tables, and grouping sets null
//     out grouping columns outright. Every one of those was a proven
//     NULL-into-value counterexample before this check — see
//     TestNullabilitySoundnessAdversarial. An unrecognized or
//     unresolvable source OID therefore fails SAFE to nullable.
//   - Names compare through the profile's keys (see nameKeys): hazards on
//     "may", grants on "must".
func Analyze(profile dialect.LexerProfile, maxTree dialect.Tree, maxR ast.Rendering, desc dialect.Desc,
	cat *cache.Catalog, overrides map[string]Verdict) []bool {

	vs := AnalyzeVerdicts(profile, maxTree, maxR, desc, cat, overrides)
	out := make([]bool, len(vs))
	for i, v := range vs {
		out[i] = v.Nullable
	}
	return out
}

// Verdict couples the per-column decision with the reason it was
// reached — surfaced by `explain` so a conservative verdict is
// auditable (and an `overrides` entry or `-- @nullable` directive can
// be written with confidence) instead of opaque.
type Verdict struct {
	Nullable bool
	Reason   string
}

// AnalyzeVerdicts is Analyze with reasons. An overrides entry (keyed by
// result-column name) is the author-forced verdict for every column of
// that name, adopted verbatim: its Reason names where it was declared
// (sqletch.yaml `overrides` or a `-- @nullable` directive, design 25),
// which only the caller knows.
func AnalyzeVerdicts(profile dialect.LexerProfile, maxTree dialect.Tree, maxR ast.Rendering, desc dialect.Desc,
	cat *cache.Catalog, overrides map[string]Verdict) []Verdict {

	return analyzeShape(profile, maxTree, maxR, desc, cat, overrides, groupingOf(profile, maxTree, cat))
}

// grouping is what the shapes of a statement have in common: whether any may
// aggregate, whether all have a GROUP BY, whether any has grouping sets, and
// whether any has a stray aggregate (dialect.StrayAggregator).
type grouping struct {
	aggregates, grouped, sets, stray bool
}

// combine judges the shapes behind g and o together.
func (g grouping) combine(o grouping) grouping {
	return grouping{aggregates: g.aggregates || o.aggregates, grouped: g.grouped && o.grouped, sets: g.sets || o.sets, stray: g.stray || o.stray}
}

func groupingOf(profile dialect.LexerProfile, t dialect.Tree, cat *cache.Catalog) grouping {
	names := newNameKeys(profile, cat)
	s, ok := t.(dialect.StrayAggregator)
	return grouping{grouped: t.HasGroupBy(), sets: t.HasGroupingSets(), stray: ok && s.HasStrayAggregate(),
		aggregates: cat != nil && names.aggregates(t, names.scope(t, cteEnv{}))}
}

func analyzeShape(profile dialect.LexerProfile, maxTree dialect.Tree, maxR ast.Rendering, desc dialect.Desc,
	cat *cache.Catalog, overrides map[string]Verdict, shapes grouping) []Verdict {

	names := newNameKeys(profile, cat)

	// Statement-wide kill-switches no recursion can lift: a top-level
	// set operation (engines may attribute the output to a branch's
	// base table — SQLite: the FIRST branch), top-level grouping sets
	// (super-aggregate rows null grouping columns), name-keyed
	// attribution defeated by database qualifiers (MySQL/SQLite), and an
	// aggregate without GROUP BY (its one row exists without any input row,
	// so not even a WHERE filter says anything about it). A stray aggregate
	// can make any query around it such a one, a derived table's included.
	untrusted := ""
	switch {
	case maxTree.HasSetOperation():
		untrusted = "narrowing disabled: statement is a set operation"
	case shapes.sets:
		untrusted = "narrowing disabled: ROLLUP/CUBE/GROUPING SETS nulls grouping columns"
	case maxTree.HasUnresolvableProvenance():
		untrusted = "narrowing disabled: database-qualified names defeat name-keyed column attribution"
	case touchesView(maxTree, names):
		untrusted = "narrowing disabled: a view in the statement attributes result columns through to base tables whose NOT NULL its (invisible, possibly null-extending) body need not preserve"
	case shapes.aggregates && !shapes.grouped:
		untrusted = "narrowing disabled: an aggregate without GROUP BY returns a row even when no input row matches, and columns are NULL in it"
	case shapes.stray:
		untrusted = "narrowing disabled: MySQL moves an aggregate without a column out of a subquery's WHERE, ON or VALUES to a query around it, which then returns a row even when no input row matches"
	}
	// A RETURNING item that reads a row the statement does not have is NULL
	// whatever the catalog says (§3b). The items match the described columns
	// by position unless one is a star; then no column can be told from it.
	absent := absentRows(maxTree, len(desc.Columns))
	if untrusted == "" && absent.any && absent.items == nil {
		untrusted = "narrowing disabled: " + absentRowReason
	}
	trustSrc := untrusted == ""

	// present: source OIDs accounted for by skeleton FROM relations —
	// now RECURSIVELY (design 05 §2b): derived tables and referenced
	// CTE definitions contribute their own relations, with the
	// enclosing side's null-extension compounded in, and hazardous
	// subqueries (set ops, grouping sets, recursive CTEs) POISON every
	// table they mention instead of distrusting the whole statement.
	// Guarded relations are excluded where locations allow: their
	// instance never supplies result columns (R2), and a skeleton
	// instance of the same table must not inherit a guarded instance's
	// properties.
	present := map[uint32]*presence{}
	res := &instanceResolver{names: names, merged: mergedNames(maxTree, names)}
	if trustSrc && cat != nil {
		// memo caches each descended sub-level's presence contribution so a
		// CTE body referenced N times is analyzed once, not re-descended per
		// reference (which is exponential for chained CTEs — a DoS). See
		// descend / mergePresence for why the cache is result-preserving.
		memo := map[memoKey]map[uint32]presence{}
		collectPresence(maxTree, cteEnv{}, maxR, names, false, present, res, true, memo)
		if u, ok := maxTree.(dialect.UnsettledQualifiers); ok {
			for _, name := range u.UnsettledQualifiers() {
				res.unsettled = append(res.unsettled, names.relMay(name))
			}
		}
	}

	// Skeleton `col IS NOT NULL` conjuncts narrow the filtered column
	// past null-extension and catalog nullability: WHERE runs after
	// the joins, and a skeleton conjunct is present in every shape
	// (guarded-predicate narrowing stays forbidden — F1a). The
	// (SrcRel, SrcAtt) key cannot tell two instances of the same
	// table apart, so narrowing additionally requires the table to
	// have exactly ONE instance ACROSS ALL LEVELS and no poisoned
	// exposure (a hazardous subquery mentioning the table shares its
	// attribution key).
	//
	// UPDATE … RETURNING is EXEMPT wholesale. The "WHERE runs after the
	// joins" premise holds for SELECT/DELETE, but an UPDATE's WHERE
	// tests the OLD row while RETURNING yields the NEW one, so
	// `UPDATE t SET c=NULL WHERE c IS NOT NULL RETURNING c` narrows c to
	// non-null yet returns NULL. The target relation's columns are the
	// ones RETURNING can mutate; FROM-joined relations in an UPDATE are
	// read-only and would stay soundly narrowable, but the shared
	// analyzer has no cheap handle on which relation is the target, so
	// the sound conservative choice is to skip filtered narrowing for
	// the whole UPDATE. SQLite shares this path and this exemption.
	filtered := map[srcKey]bool{}
	if trustSrc && cat != nil && maxTree.Kind() != dialect.StmtUpdate {
		for _, cr := range maxTree.NotNullConjuncts() {
			if !inSkeleton(maxR, cr.Loc) {
				continue
			}
			_, cols, ok := res.resolve(cr.Fields)
			if !ok {
				continue
			}
			// Whichever of the tables the name denotes, its one instance is
			// the filtered one.
			for _, c := range cols {
				if p := present[c.table.OID]; p != nil && p.count == 1 && !p.poisoned {
					filtered[srcKey{rel: c.table.OID, att: c.Att}] = true
				}
			}
		}
	}

	// The expression-column whitelist matches desc columns to target
	// items by index, which only holds without star expansion and with
	// equal lengths.
	targets := maxTree.TargetItems()
	aligned := len(targets) == len(desc.Columns)
	for _, ti := range targets {
		if ti.Star {
			aligned = false
		}
	}
	sublink := sublinkColumns(maxTree, targets, len(desc.Columns))

	// Strict aggregates narrow only when every output row's group is
	// non-empty: a statement-level GROUP BY in every shape, with no
	// grouping sets (trustSrc already excludes the latter).
	groupedAggs := trustSrc && shapes.grouped

	// A target item's totality is a fact about ONE core's rows, before
	// super-aggregation. A set operation adds the other branches' rows
	// (SQLite's target items are the first branch's only; PostgreSQL
	// reports none), and grouping sets null any grouping EXPRESSION in
	// super-aggregate rows, total or not — except count, which cannot be
	// a grouping expression.
	setOp := maxTree.HasSetOperation()

	// Where the engine reports names, a non-null verdict also needs the
	// parse tree to confirm the reported source.
	var confirmed []bool
	if cat != nil && dialect.ProvenanceIsNamed(profile) {
		confirmed = namedSources(maxTree, maxR, desc, names)
	}

	out := make([]Verdict, len(desc.Columns))
	for i, col := range desc.Columns {
		if v, ok := overrides[col.Name]; ok {
			out[i] = v
			continue
		}
		if absent.items != nil && absent.items[i] {
			out[i] = Verdict{Nullable: true, Reason: absentRowReason}
			continue
		}
		// Direct column reference: catalog NOT NULL, provided the
		// source relation is trusted, present, and not null-extended. A
		// scalar-subquery projection is NOT a direct reference — SQLite
		// resolves its provenance through the sublink to the base column,
		// but the sublink yields NULL on zero matches, so that provenance
		// must not be trusted (audit-19; PG/MySQL report SrcRel=0 here).
		// When a `*` is in the projection the target items cannot be
		// index-aligned to desc columns, so a per-column Sublink flag is
		// unavailable — if ANY target is a sublink we then cannot tell
		// which desc column it is, so no through-attributed column may be
		// narrowed (audit-21; a star + a sublink over a BLOB otherwise
		// narrows the sublink column that returns NULL on zero matches).
		if col.SrcRel != 0 && cat != nil && !sublink(i) {
			out[i] = srcVerdict(col, cat, trustSrc, untrusted, present, filtered)
			if !out[i].Nullable && confirmed != nil && !confirmed[i] {
				t := cat.LookupOID(col.SrcRel)
				out[i] = Verdict{Nullable: true,
					Reason: t.Name + "." + t.ColByAtt(col.SrcAtt).Name +
						" is only the name MySQL reports: an expression, a derived table or a CTE may supply another value under it"}
			}
			continue
		}
		// Expression column: nullable unless provably total.
		if aligned {
			ti := targets[i]
			if ti.FuncName != "" && cat != nil && cat.ShadowsBuiltin(ti.FuncName) {
				// A user function of this name exists and can be the one
				// the call resolves to: no builtin's guarantee applies.
				out[i] = Verdict{Nullable: true,
					Reason: "a user-defined function named " + ti.FuncName + " can be the one this call resolves to"}
				continue
			}
			switch {
			case setOp, shapes.sets && ti.FuncName != "count":
				out[i] = Verdict{Nullable: true, Reason: untrusted}
				continue
			case ti.FieldCall && ti.FuncName != "count" && !res.scalarColumn(ti.AggArg):
				// name(arg) with an argument that may be a row is the
				// field arg.name when no builtin of that name takes a row:
				// now takes nothing, the strict aggregates take no row.
				// count takes "any" and stays the aggregate.
				out[i] = Verdict{Nullable: true,
					Reason: ti.FuncName + "(…) with one argument can be a field of that argument, not the builtin"}
				continue
			case funcWhitelist[ti.FuncName]:
				out[i] = Verdict{Nullable: false,
					Reason: "total function " + ti.FuncName + "()"}
				continue
			case ti.Total:
				out[i] = Verdict{Nullable: false,
					Reason: "total expression (literal/EXISTS/null test/total coalesce)"}
				continue
			case (ti.FuncName == "sum" || ti.FuncName == "avg") && dialect.SumsCanBeNull(profile):
				out[i] = Verdict{Nullable: true,
					Reason: ti.FuncName + "() is NULL when its input holds both +Inf and -Inf, which the declared type of a column does not rule out"}
				continue
			case groupedAggs && strictAggs[ti.FuncName] && ti.AggArg != nil:
				if inst, cols, ok := res.resolve(ti.AggArg); ok && !inst.NullableSide &&
					!slices.ContainsFunc(cols, func(c tableColumn) bool {
						return !c.NotNull || res.names.unenforced(c.table) && !inst.Only
					}) {
					out[i] = Verdict{Nullable: false,
						Reason: ti.FuncName + "(" + cols[0].table.Name + "." + cols[0].Name +
							") over a non-null column with GROUP BY"}
					continue
				}
			}
		}
		out[i] = Verdict{Nullable: true,
			Reason: "expression column without a totality proof"}
	}
	return out
}

// sublinkColumns returns, for a statement of n described columns, which of
// them can be a scalar subquery of its select list (targets) or its RETURNING
// list: every one when there is such an item and a star hides its position.
func sublinkColumns(t dialect.Tree, targets []dialect.TargetItem, n int) func(i int) bool {
	var items []bool
	star := false
	for _, ti := range targets {
		items = append(items, ti.Sublink)
		star = star || ti.Star
	}
	if r, ok := t.(dialect.ReturningRows); ok && len(targets) == 0 {
		for _, item := range r.ReturningItems() {
			items = append(items, item.Sublink)
			star = star || item.Star
		}
	}
	if star || len(items) != n {
		hidden := slices.Contains(items, true)
		return func(int) bool { return hidden }
	}
	return func(i int) bool { return items[i] }
}

const absentRowReason = "RETURNING reads the row before an INSERT or the row after a DELETE, which is all NULL"

// absentRow is what a RETURNING list reads of a row the statement does not
// have: any says that some item does, and items says which, per described
// column; items is nil when the items do not match the columns by position.
type absentRow struct {
	any   bool
	items []bool
}

// absentRows judges the RETURNING list of t (dialect.ReturningRows) by the
// statement's kind. An INSERT has no row before the change, except for the
// rows its conflict arm updates; a DELETE has none after it. An UPDATE has
// both for every row it returns. Any other statement is not known to have
// either.
func absentRows(t dialect.Tree, columns int) absentRow {
	r, ok := t.(dialect.ReturningRows)
	if !ok {
		return absentRow{}
	}
	var noOld, noNew bool
	switch t.Kind() {
	case dialect.StmtInsert:
		noOld = true
	case dialect.StmtDelete:
		noNew = true
	case dialect.StmtUpdate:
		return absentRow{}
	default:
		noOld, noNew = true, true
	}
	items := r.ReturningItems()
	out := absentRow{items: make([]bool, len(items))}
	aligned := len(items) == columns
	for i, item := range items {
		out.items[i] = item.Old && noOld || item.New && noNew
		out.any = out.any || out.items[i]
		aligned = aligned && !item.Star
	}
	if !aligned || !out.any {
		out.items = nil
	}
	return out
}

// srcKey identifies a described column's source: the engine's
// (relation OID, attribute) attribution.
type srcKey struct {
	rel uint32
	att int16
}

// nameKeys compares names the way the profile's engine does
// (dialect.IdentFolds, design 01). A relation or CTE name has two keys:
// what makes a column nullable or withdraws trust (null extension,
// inheritance, poison, views, a second instance, an ambiguous bare name)
// applies to everything the name MAY denote; what lets a column be
// non-null, and what hides a relation behind a CTE, needs the one thing
// it MUST denote. Column names have a single key.
type nameKeys struct {
	cat                  *cache.Catalog
	col, relMay, relMust func(string) string
	// refScope: a CTE's body is resolved in the scope of each reference.
	refScope bool
	// foreign: the relations a foreign table inherits from, at any depth
	// (cache.Catalog.ForeignDescendants).
	foreign map[cache.RelName]bool
	// unrecorded: the dialect's tables inherit and the catalog does not
	// say which do (cache.Catalog.Inheritance): any of its tables may
	// have a foreign descendant.
	unrecorded bool
}

func newNameKeys(profile dialect.LexerProfile, cat *cache.Catalog) nameKeys {
	may, must := dialect.RelationFolds(profile)
	k := nameKeys{cat: cat, col: dialect.ColumnFold(profile), relMay: may, relMust: must,
		refScope: dialect.CTEBodiesUseReferenceScope(profile)}
	if cat != nil {
		// The record of a MySQL catalog names the members of MERGE tables.
		// MySQL opens no MERGE table whose member allows a NULL where the
		// MERGE table does not, so a member that the catalog does not hold
		// (another database's) is no hazard.
		if dialect.TablesInherit(profile) {
			k.foreign = cat.ForeignDescendants()
			k.unrecorded = !cat.RecordsInherits()
		}
	}
	return k
}

// unenforced reports a table whose scan can return NULL in a NOT NULL
// column: a plain-inheritance parent (a child may drop the constraint),
// or a table with a foreign table among its inheritance descendants or
// partitions (the engine never checks a foreign table's constraints).
// FROM ONLY reads neither kind of descendant. A catalog that lacks the
// inheritance record of its dialect cannot rule a foreign descendant
// out for any table, so every table is one: the analyzer never narrows
// from the absence of a record, whatever handed it the catalog.
func (k nameKeys) unenforced(t *cache.Table) bool {
	return k.unrecorded || t.HasChildren || k.foreign[cache.RelName{Schema: t.Schema, Name: t.Name}]
}

// tables resolves a written relation name: every catalog table it may
// denote, and those of which it certainly denotes one (nil when something
// else can carry the name, or when that depends on server configuration).
// They are several for an unqualified name that tables of several schemas
// have: the server's search path decides, which the catalog does not hold. A
// name that may denote a foreign table (cache.Catalog.ForeignTables, which
// Tables does not hold) has none for the same reason: a foreign table
// enforces no NOT NULL.
func (k nameKeys) tables(schema, name string) (oneOf, may []*cache.Table) {
	key, schemaKey := k.relMay(name), k.relMay(schema)
	for i := range k.cat.Tables {
		t := &k.cat.Tables[i]
		if k.relMay(t.Name) != key || schema != "" && k.relMay(t.Schema) != schemaKey {
			continue
		}
		may = append(may, t)
		if k.relMust(t.Name) == k.relMust(name) &&
			(schema == "" || k.relMust(t.Schema) == k.relMust(schema)) {
			oneOf = append(oneOf, t)
		}
	}
	for _, f := range k.cat.ForeignTables {
		if k.relMay(f.Name) == key && (schema == "" || k.relMay(f.Schema) == schemaKey) {
			return nil, may
		}
	}
	return oneOf, may
}

// only returns the single table of a set, or nil.
func only(tables []*cache.Table) *cache.Table {
	if len(tables) != 1 {
		return nil
	}
	return tables[0]
}

func (k nameKeys) column(t *cache.Table, name string) *cache.Column {
	key := k.col(name)
	for i := range t.Cols {
		if k.col(t.Cols[i].Name) == key {
			return &t.Cols[i]
		}
	}
	return nil
}

// instance is one named, non-guarded skeleton FROM relation resolved
// against the catalog (nameKeys.tables): oneOf is nil when the name only
// may denote the tables in may.
type instance struct {
	dialect.RelRef
	oneOf []*cache.Table
	may   []*cache.Table
	item  int // index in instanceResolver.items
}

// instanceResolver answers "which TOP-LEVEL relation instance and
// catalog column does this (possibly qualified) column path name?" —
// alias-first for qualified paths, unique-candidate for bare names.
// Only top-level relations enter it: aggregate arguments and WHERE
// conjuncts belong to the outer scope. Cross-level instance COUNTS
// live in the presence map instead.
//
// A resolution is a grant: it succeeds only for a relation that certainly is
// one of known tables. A bare name still counts every relation that may have the
// column, so an uncertain one makes it ambiguous. opaque records a
// relation whose columns are not known (a derived table, a CTE, a
// table-valued function): USING may merge its column into the bare name.
type instanceResolver struct {
	names  nameKeys
	rels   []instance
	opaque bool
	merged func(column string) bool // a join merges columns of this name
	// items are the names of all FROM items, guarded and opaque ones
	// included; unsettled is dialect.UnsettledQualifiers. Both on the may key.
	items, unsettled []string
}

// mergedNames returns the predicate for the names that the statement's joins
// merge; every name may be one under a NATURAL join.
func mergedNames(t dialect.Tree, names nameKeys) func(string) bool {
	using, natural := t.MergedColumns()
	return func(column string) bool {
		return natural || slices.ContainsFunc(using, func(u string) bool { return names.col(u) == names.col(column) })
	}
}

// itemName is the name that qualifies a FROM item's columns.
func itemName(rel dialect.RelRef) string {
	if rel.Alias != "" {
		return rel.Alias
	}
	return rel.Table
}

// elsewhere reports whether a column qualified with inst's name may be read
// from something else. The alias of a join group hides the relations in it,
// so their names can mean another item, a USING alias or the group. SQLite
// also accepts several items of one name: a merged column is the first one's,
// any other must be unambiguous. inst is therefore credited with a merged
// column of a shared name only if it is the first item and, conservatively,
// not null-extended.
func (r *instanceResolver) elsewhere(inst instance, column string) bool {
	name := r.names.relMay(itemName(inst.RelRef))
	if inst.JoinAliasHidden || slices.Contains(r.unsettled, name) {
		return true
	}
	if !r.merged(column) {
		return false
	}
	first := slices.Index(r.items, name)
	return first != inst.item || inst.NullableSide && slices.Contains(r.items[first+1:], name)
}

// renamed reports whether a column alias list gives c, a column of inst's
// table, another name. Its catalog name then means another column. The
// catalog omits dropped and system columns, as the list does. A join
// group's list counts as renaming every column in the group.
func (r *instanceResolver) renamed(inst instance, c tableColumn) bool {
	if inst.JoinColumnsRenamed {
		return true
	}
	i := slices.IndexFunc(c.table.Cols, func(o cache.Column) bool { return o.Att == c.Att })
	return i < len(inst.ColumnAliases) && r.names.col(inst.ColumnAliases[i]) != r.names.col(c.Name)
}

// add records the relation whose name was appended to items last.
func (r *instanceResolver) add(rel dialect.RelRef, oneOf, may []*cache.Table) {
	r.rels = append(r.rels, instance{RelRef: rel, oneOf: oneOf, may: may, item: len(r.items) - 1})
}

// firstUserTypeOID is PostgreSQL's FirstNormalObjectId: a type from there
// on is user-defined, and the catalog does not say whether it is a row.
const firstUserTypeOID = 16384

// scalarColumn reports whether fields name a catalog column whose type
// is a built-in one, which is no row. Only asked for a FieldCall, which
// only PostgreSQL's facade sets.
func (r *instanceResolver) scalarColumn(fields []string) bool {
	if fields == nil {
		return false
	}
	_, cols, ok := r.resolve(fields)
	return ok && !slices.ContainsFunc(cols, func(c tableColumn) bool { return c.TypeOID >= firstUserTypeOID })
}

// tableColumn is a column and the table that has it.
type tableColumn struct {
	*cache.Column
	table *cache.Table
}

// columns returns the column that name is in each table that inst certainly
// denotes one of, or nil unless each has it under that name.
func (r *instanceResolver) columns(inst instance, name string) []tableColumn {
	out := make([]tableColumn, 0, len(inst.oneOf))
	for _, t := range inst.oneOf {
		c := tableColumn{r.names.column(t, name), t}
		if c.Column == nil || r.renamed(inst, c) {
			return nil
		}
		out = append(out, c)
	}
	return out
}

// resolve returns the relation that a column name reads, and its column in
// every table the relation may be: what follows from a grant must hold for
// each of them.
func (r *instanceResolver) resolve(fields []string) (instance, []tableColumn, bool) {
	switch len(fields) {
	case 1:
		var found instance
		n := 0
		for _, inst := range r.rels {
			if slices.ContainsFunc(inst.may, func(t *cache.Table) bool { return r.names.column(t, fields[0]) != nil }) {
				found = inst
				n++
			}
		}
		// A merged name reads the preserved side of the join, or either side
		// of a FULL JOIN. The other relation may be opaque, or its column
		// missing from the catalog (generated columns on SQLite), so one
		// candidate does not prove that the value is its column's. For a
		// relation nothing null-extends it is, or equals it (INNER JOIN).
		if found.NullableSide && r.merged(fields[0]) {
			return instance{}, nil, false
		}
		// Beside an opaque relation the folds must not credit more names
		// than the exact comparison of table and column does.
		if n == 1 {
			if cols := r.columns(found, fields[0]); len(cols) > 0 &&
				(!r.opaque || !slices.ContainsFunc(cols, func(c tableColumn) bool { return c.Name != fields[0] || found.Table != c.table.Name })) {
				return found, cols, true
			}
		}
	case 2:
		for _, inst := range r.rels {
			if r.names.relMust(itemName(inst.RelRef)) != r.names.relMust(fields[0]) {
				continue
			}
			if cols := r.columns(inst, fields[1]); len(cols) > 0 && !r.elsewhere(inst, fields[1]) {
				return inst, cols, true
			}
			return instance{}, nil, false
		}
	}
	return instance{}, nil, false
}

// srcVerdict decides a source-attributed column under the provenance
// discipline, spelling out which gate stopped the narrowing.
func srcVerdict(col dialect.ColumnDesc, cat *cache.Catalog,
	trustSrc bool, untrusted string, present map[uint32]*presence,
	filtered map[srcKey]bool) Verdict {

	if !trustSrc {
		return Verdict{Nullable: true, Reason: untrusted}
	}
	p := present[col.SrcRel]
	if p == nil {
		return Verdict{Nullable: true,
			Reason: "source relation is not present in FROM (untrusted provenance)"}
	}
	t := cat.LookupOID(col.SrcRel)
	if t == nil {
		return Verdict{Nullable: true, Reason: "source relation unknown to the catalog"}
	}
	c := t.ColByAtt(col.SrcAtt)
	if c == nil {
		return Verdict{Nullable: true, Reason: "source column unknown to the catalog"}
	}
	qual := t.Name + "." + c.Name
	// A skeleton IS NOT NULL conjunct runs after the joins: it beats
	// both null-extension and catalog nullability.
	if filtered[srcKey{rel: col.SrcRel, att: col.SrcAtt}] {
		return Verdict{Nullable: false,
			Reason: qual + " is filtered by an unconditional IS NOT NULL"}
	}
	if p.poisoned {
		return Verdict{Nullable: true,
			Reason: qual + " is exposed through a hazardous subquery (set operation, grouping sets, an aggregate without GROUP BY, a recursive or data-modifying CTE, a CTE read before its definition or redefined where it is read, a null-extended LATERAL body that returns it, or on SQLite a selected scalar subquery)"}
	}
	if p.inherited {
		reason := qual + "'s table has inheritance children, which may drop NOT NULL, or a foreign-table partition, which does not enforce it"
		if !cat.RecordsInherits() {
			// Only a dialect whose tables inherit sets inherited at all.
			reason = "the committed catalog has no inheritance record, so " + qual +
				"'s table may have descendants that do not enforce NOT NULL: run sqletch generate"
		}
		return Verdict{Nullable: true, Reason: reason}
	}
	if p.nullExtended {
		return Verdict{Nullable: true,
			Reason: qual + " is null-extended by an outer join"}
	}
	if !p.granted {
		return Verdict{Nullable: true,
			Reason: qual + "'s table, or a CTE it is read through, is named only in a spelling whose meaning depends on the server's identifier case sensitivity"}
	}
	if !c.NotNull {
		return Verdict{Nullable: true, Reason: qual + " is nullable in the catalog"}
	}
	return Verdict{Nullable: false, Reason: qual + " is NOT NULL in the catalog"}
}

// touchesView reports whether the statement references, at ANY nesting
// level, a relation the catalog knows as a view. DeepTables walks every
// base-relation name position — FROM lists, joins, derived tables, CTE
// bodies, set-operation branches, and subqueries inside expressions — so
// a view is caught wherever it can contribute an attributed column.
//
// The hazard: engines attribute a view's result columns THROUGH to the
// view's base tables (SQLite via sqlite3_column_origin_name; PostgreSQL
// and MySQL resolve view columns to their base relation OID/org_table),
// so a base table appearing directly in FROM can vouch for a column that
// actually flows through the view's invisible, possibly null-extending
// body. All three snapshots now mark views (cache.Table.IsView): the
// SQLite oracle, the PostgreSQL snapshot (relkind v/m), and the MySQL
// snapshot (information_schema.tables.table_type = 'VIEW'). A base table
// present in FROM alongside a view that exposes it is exactly the
// unsound case this kill-switch closes.
//
// A name that a table of one schema and a view of another share does not fire
// it: only PostgreSQL has such names, and it reports a view's columns with the
// view as their source (design 05 §2b).
func touchesView(t dialect.Tree, names nameKeys) bool {
	if names.cat == nil {
		return false
	}
	for _, tr := range t.DeepTables() {
		oneOf, may := names.tables(tr.Schema, tr.Name)
		if slices.ContainsFunc(may, isView) &&
			(len(oneOf) < 2 || !slices.ContainsFunc(oneOf, func(tbl *cache.Table) bool { return !tbl.IsView })) {
			return true
		}
	}
	return false
}

func isView(t *cache.Table) bool { return t.IsView }

// inSkeleton reports whether a rendered offset lies in skeleton text:
// covered by NO fragment. Fragments carry every conditional emission
// (@if-present, @when, @choose cases, @filter-tree, woven policies) —
// only bare skeleton bytes are outside all of them, and only those
// are present in every shape.
func inSkeleton(maxR ast.Rendering, loc int) bool {
	if loc < 0 {
		return false
	}
	for _, fr := range maxR.Frags {
		if loc >= fr.Start && loc < fr.End {
			return false
		}
	}
	return true
}

// presence is one accounted-for source OID with its aggregated
// hazards across every path that exposes it: null-extension (its own
// side OR any enclosing derived/CTE's side), a non-ONLY scan of a
// plain-inheritance parent, and poisoning by a hazardous subquery.
// count is the number of relation instances across all levels, granted
// whether one of them certainly names the table: hazards alone never let
// a column be non-null.
type presence struct {
	granted      bool
	nullExtended bool
	inherited    bool
	poisoned     bool
	count        int
}

// cteBinding is a CTE definition paired with the environment visible
// INSIDE its own body, captured at DEFINITION time: the enclosing scope
// plus only the same-level definitions that precede it. Carrying the
// body env with the definition is what lets a reference resolve the
// body correctly no matter how deeply nested the reference site is — a
// definition's body scope is a property of where it was WRITTEN, never
// of where it is USED (MySQL deviates; see rebound). Reconstructing the body scope from the
// referencing level (the old fallback) leaked later same-level
// definitions into a body they cannot see, dropping a base relation's
// null-extension hazard when a deeper reference bound a base table to a
// forward CTE name.
type cteBinding struct {
	def     dialect.CTEDef
	bodyEnv cteEnv
}

// tables returns every relation name the body mentions, at any depth.
func (b *cteBinding) tables() []dialect.TableRef {
	if b.def.Tree == nil {
		return b.def.PoisonTables
	}
	return b.def.Tree.DeepTables()
}

// cteEnv is the CTE names in scope at one point of the statement, by
// "may" key.
type cteEnv struct {
	// visible is what collectPresence resolves a FROM reference with: the
	// definitions a name may denote, positional within a WITH list. A
	// definition replaces an outer one only when they are one name under
	// every configuration.
	visible map[string][]*cteBinding
	// named holds EVERY definition of a name in the enclosing WITH lists,
	// whatever its position. poison follows them all: the name lists it
	// gets carry no scope, and the bodies it covers may see later
	// definitions (WITH RECURSIVE; on SQLite, any WITH list).
	named map[string][]*cteBinding
	// within holds the definitions whose bodies enclose this point.
	within []*cteBinding
	// lateral: inside a LATERAL body, where a name may denote a column of
	// an enclosing level.
	lateral bool
	// outer is the innermost level whose columns are visible to a LATERAL
	// body here, nil outside one (outerReads).
	outer *level
}

// bind makes b visible in env. Slices are never appended in place: cloned
// environments share them.
func (k nameKeys) bind(env cteEnv, b *cteBinding) {
	key := k.relMay(b.def.Name)
	bs := []*cteBinding{b}
	for _, o := range env.visible[key] {
		if k.relMust(o.def.Name) != k.relMust(b.def.Name) {
			bs = append(bs, o)
		}
	}
	env.visible[key] = bs
}

// ctes resolves a relation reference against env: every visible CTE it may
// denote, and whether it must denote one, which hides the catalog.
func (k nameKeys) ctes(env cteEnv, rel dialect.RelRef) (bs []*cteBinding, hidden bool) {
	if rel.Schema != "" {
		return nil, false
	}
	bs = env.visible[k.relMay(rel.Table)]
	return bs, slices.ContainsFunc(bs, func(b *cteBinding) bool {
		return k.relMust(b.def.Name) == k.relMust(rel.Table)
	})
}

// later returns the definitions a relation reference may denote that follow
// it in an enclosing WITH list. SQLite binds the name to such a definition;
// PostgreSQL and MySQL do not see it. A name read inside its own body is
// not a later one. A visible definition hides the ones outside it when the
// reference must denote it.
func (k nameKeys) later(env cteEnv, rel dialect.RelRef) []*cteBinding {
	if rel.Schema != "" {
		return nil
	}
	key := k.relMay(rel.Table)
	var out []*cteBinding
	for _, b := range slices.Backward(env.named[key]) { // innermost first
		if slices.Contains(env.visible[key], b) {
			if k.relMust(b.def.Name) == k.relMust(rel.Table) {
				break
			}
			continue
		}
		if !slices.Contains(env.within, b) {
			out = append(out, b)
		}
	}
	return out
}

// rebound reports whether a reference to b at env can give a name read by
// b's body, or by a CTE that body reads, a meaning it does not have where
// the body is defined. On MySQL a WITH nested between the two does that by
// defining the name; elsewhere bodies are bound where they are defined.
func (k nameKeys) rebound(b *cteBinding, env cteEnv) bool {
	if !k.refScope {
		return false
	}
	seen := map[*cteBinding]bool{}
	var visit func(b *cteBinding) bool
	visit = func(b *cteBinding) bool {
		if seen[b] {
			return false
		}
		seen[b] = true
		for _, tr := range b.tables() {
			if tr.Schema != "" {
				continue
			}
			key := k.relMay(tr.Name)
			atDef := b.bodyEnv.named[key]
			for _, v := range env.visible[key] {
				if !slices.Contains(atDef, v) {
					return true
				}
			}
			if slices.ContainsFunc(atDef, visit) {
				return true
			}
		}
		return false
	}
	return visit(b)
}

// clone copies the environment, so that additions stay invisible to the
// holders of the original.
func (e cteEnv) clone() cteEnv {
	out := cteEnv{
		visible: make(map[string][]*cteBinding, len(e.visible)),
		named:   make(map[string][]*cteBinding, len(e.named)),
		within:  e.within,
		lateral: e.lateral,
		outer:   e.outer,
	}
	maps.Copy(out.visible, e.visible)
	maps.Copy(out.named, e.named)
	return out
}

// scope returns the environment inside t: env plus t's own WITH list.
func (k nameKeys) scope(t dialect.Tree, env cteEnv) cteEnv {
	// A WITH list is visible to the enclosing SELECT/DML FROM (and to
	// derived tables) in full — every definition, regardless of order —
	// so env ends up with them all. A definition's OWN body sees a narrower
	// scope: the outer environment plus only the definitions that
	// PRECEDE it in the list. PostgreSQL (and MySQL) resolve a name
	// inside a non-recursive CTE body against earlier definitions only,
	// so a forward reference binds to an outer/base relation, never to
	// the later same-named CTE; keying the body scope positionally is
	// what keeps that base relation's null-extension hazard from being
	// dropped. (WITH RECURSIVE is poisoned before recursion, so a
	// definition's self-visibility never matters here.) SQLite makes a
	// whole WITH list visible within each body, so a name with a later
	// definition can mean that CTE instead: it is resolved positionally
	// AND everything the later body mentions is poisoned (nameKeys.later).
	if ctes := t.CTEs(); len(ctes) > 0 {
		env = env.clone()
		for _, def := range ctes {
			// A definition's body sees the enclosing scope plus only the
			// definitions preceding it — captured here, at definition
			// time, and carried with the binding so a reference from any
			// depth resolves the body against the same scope. named is
			// shared, and complete before any body is entered.
			b := &cteBinding{def: def, bodyEnv: cteEnv{visible: maps.Clone(env.visible), named: env.named, lateral: env.lateral, outer: env.outer}}
			// Clip: sibling scopes must not append into one backing array.
			b.bodyEnv.within = append(slices.Clip(env.within), b)
			k.bind(env, b)
			key := k.relMay(def.Name)
			env.named[key] = append(slices.Clip(env.named[key]), b)
		}
	}
	return env
}

// collectPresence walks one statement level: catalog relations join
// the presence map (hazards merged), CTE references and derived
// tables recurse with the enclosing null-extension compounded, and
// hazardous sub-levels poison instead of contributing (design 05
// §2b). env carries the CTE definitions visible from enclosing scopes;
// this level's own definitions are added with positional visibility (a
// definition's body sees only the definitions preceding it, matching
// engine name resolution — see the body of this function).
func collectPresence(t dialect.Tree, env cteEnv,
	maxR ast.Rendering, names nameKeys, nullExt bool,
	present map[uint32]*presence, res *instanceResolver, top bool,
	memo map[memoKey]map[uint32]presence) {

	env = names.scope(t, env)
	here := &level{env: env, rels: t.Relations(), derived: t.DerivedRels()}
	if nullExt {
		newOuterReads(names, present).selected(t, here)
	}
	for _, rel := range here.rels {
		if top {
			res.items = append(res.items, names.relMay(itemName(rel)))
		}
		if isGuarded(maxR, rel.Loc) {
			continue
		}
		if rel.Table == "" {
			res.opaque = res.opaque || top
			continue
		}
		ctes, hidden := names.ctes(env, rel)
		if top && len(ctes) > 0 {
			res.opaque = true
		}
		for _, b := range names.later(env, rel) {
			poison(b.tables(), b.bodyEnv, names, present)
		}
		for _, b := range ctes {
			if names.rebound(b, env) {
				// The descent below resolves the body where it is defined, so
				// its verdicts do not hold for what the body reads here.
				poison(b.tables(), env, names, present)
			}
			if b.def.Tree == nil {
				// A data-modifying CTE (DELETE/UPDATE/INSERT … RETURNING).
				// The engine attributes its RETURNING columns to the base
				// tables the DML reads, and one of those may be null-
				// extended by a join INSIDE the DML (e.g. RETURNING a RIGHT
				// JOIN's null side). Granting nothing is insufficient: any
				// OTHER clean instance of that table in the outer FROM would
				// vouch for the OID. Poison every table the body mentions so
				// no path narrows it (design 05 §2b).
				poison(b.tables(), b.bodyEnv, names, present)
				continue
			}
			// Always descend with the definition's OWN captured body env,
			// never one reconstructed from this (possibly deeper)
			// reference level. A non-recursive body's scope excludes its
			// own name by construction (bodyEnv is the PRECEDING set), so
			// no self-reference loop is possible; a recursive body is
			// poisoned in descend before any recursion.
			// It grants only when the reference can be nothing else.
			descend(b.def.Tree, b.def.Recursive, b.bodyEnv, maxR, names,
				nullExt || rel.NullableSide, hidden && len(ctes) == 1, present, res, memo)
		}
		if hidden {
			continue
		}
		oneOf, may := names.tables(rel.Schema, rel.Table)
		if len(ctes) > 0 {
			oneOf = nil
		}
		for _, tbl := range may {
			p := present[tbl.OID]
			if p == nil {
				p = &presence{}
				present[tbl.OID] = p
			}
			p.count++
			// A column that reports tbl as its source settles which of them
			// the name denotes.
			if slices.Contains(oneOf, tbl) {
				p.granted = true
			}
			if nullExt || rel.NullableSide {
				p.nullExtended = true
			}
			// A plain-inheritance parent's NOT NULL is not enforced on
			// its children (PG 16, proven by the adversarial suite), and
			// nothing enforces a foreign partition's — unless the
			// reference is FROM ONLY, its scan can return NULL where the
			// catalog says otherwise.
			if names.unenforced(tbl) && !rel.Only {
				p.inherited = true
			}
		}
		if top {
			res.add(rel, oneOf, may)
			res.opaque = res.opaque || len(may) == 0
		}
	}

	for i, d := range here.derived {
		descend(d.Tree, false, here.inside(i), maxR, names, nullExt || d.NullableSide, true, present, res, memo)
	}
}

// memoKey identifies a descended sub-level's presence contribution. The
// contribution is a pure function of (the sub-tree's identity, the
// effective null-extension it is referenced under): the sub-tree pointer
// also fixes its `recursive` flag and its captured body environment (a
// parse node occupies exactly one syntactic position, so it is always
// descended with the same env), leaving nullExt as the only other
// variable. Two references under DIFFERENT null-extension contexts get
// different keys and never share a verdict.
type memoKey struct {
	tree    dialect.Tree
	nullExt bool
}

// mergePresence folds a cached delta into the live presence map. Every
// presence field is accumulated additively (count) or by OR (the
// hazard flags) exactly as collectPresence/poison would when descending
// directly, so a merged delta is byte-for-byte equivalent to
// re-descending — the memoization changes performance, never verdicts.
// Additivity is also why the merge order over the delta map is
// irrelevant to the result (determinism preserved). Without grants, only
// the hazards count: the delta sits behind a name that may denote
// something else.
func mergePresence(dst map[uint32]*presence, delta map[uint32]presence, grants bool) {
	for oid, d := range delta {
		p := dst[oid]
		if p == nil {
			p = &presence{}
			dst[oid] = p
		}
		p.granted = p.granted || (d.granted && grants)
		p.count += d.count
		p.nullExtended = p.nullExtended || d.nullExtended
		p.inherited = p.inherited || d.inherited
		p.poisoned = p.poisoned || d.poisoned
	}
}

// exposesColumns reports whether any of a body's projection items is a
// column of its FROM clause: only those keep a table's attribution.
func exposesColumns(sub dialect.Tree) bool {
	return slices.ContainsFunc(sub.TargetItems(), func(ti dialect.TargetItem) bool {
		return ti.Star || ti.Column != nil
	})
}

// hasSublinkProjection reports whether any of a body's projection items
// is a scalar subquery (TargetItem.Sublink). Only the SQLite frontend
// sets that flag — the dialect whose column-origin attribution resolves
// THROUGH a sublink to a base column — so on PostgreSQL/MySQL this is
// always false and descend's behavior is unchanged (audit-20).
func hasSublinkProjection(sub dialect.Tree) bool {
	for _, ti := range sub.TargetItems() {
		if ti.Sublink {
			return true
		}
	}
	return false
}

// descend enters one subquery. A nil tree cannot occur here: a
// data-modifying CTE never reaches descend (its poisoning is handled
// at the reference site in collectPresence, where its PoisonTables are
// in scope). A hazardous body (recursive CTE, set operation, grouping
// sets, columns beside an aggregate without GROUP BY) poisons every table
// it mentions: its output can carry those tables' attribution while
// breaking their declared constraints (SQLite attributes compound output
// to the FIRST branch's table; grouping sets null grouping columns).
func descend(sub dialect.Tree, recursive bool, env cteEnv,
	maxR ast.Rendering, names nameKeys, nullExt, grants bool,
	present map[uint32]*presence, res *instanceResolver,
	memo map[memoKey]map[uint32]presence) {

	if sub == nil {
		return
	}
	// Reuse a previously computed contribution for this (sub-tree, nullExt):
	// N references to one CTE body descend it once instead of N (or, for
	// chained CTEs, 2^N) times. res is never touched below top level, so
	// the cached delta captures the whole effect.
	key := memoKey{tree: sub, nullExt: nullExt}
	if delta, ok := memo[key]; ok {
		mergePresence(present, delta, grants)
		return
	}
	// Compute this sub-level's contribution into a fresh scratch map, then
	// cache and merge. Nested descends recurse through the same memo and
	// accumulate into the scratch, so the cached delta is the sub-level's
	// COMPLETE presence contribution. The reference graph over parse nodes
	// is acyclic (non-recursive bodies never see their own name; recursive
	// bodies poison without descending), so no key is re-entered before it
	// is stored.
	scratch := map[uint32]*presence{}
	implicitGroup := !sub.HasGroupBy() && exposesColumns(sub) && names.aggregates(sub, names.scope(sub, env))
	if recursive || sub.HasSetOperation() || sub.HasGroupingSets() || hasSublinkProjection(sub) || implicitGroup {
		// A body whose projection is a scalar subquery is a hazard on
		// SQLite: sqlite3_column_origin_name resolves the outer column
		// THROUGH the derived table / CTE and through the sublink to the
		// base column, so an outer reference to that body column would
		// narrow via provenance the body's own FROM grants — but the
		// sublink yields NULL on zero matches. The top-level guard
		// (TargetItem.Sublink) only reaches the analyzed statement's own
		// projection; poisoning every table this body mentions closes the
		// nested case (audit-20; PG/MySQL never set Sublink and report no
		// through-provenance, so this is a no-op there).
		poison(sub.DeepTables(), env, names, scratch)
		newOuterReads(names, scratch).body(sub, env)
	} else {
		collectPresence(sub, env, maxR, names, nullExt, scratch, res, false, memo)
	}
	delta := make(map[uint32]presence, len(scratch))
	for oid, p := range scratch {
		delta[oid] = *p
	}
	memo[key] = delta
	mergePresence(present, delta, grants)
}

// poison marks every table refs may name as poisoned: a
// poisoned OID never narrows, on ANY exposing path, because a
// hazardous or data-modifying subquery can carry that table's column
// attribution while breaking its declared NOT NULL (a set operation's
// branch attribution, grouping-set nulling, or a DML body's RETURNING
// of a null-extended join side).
//
// refs are the relation names the subquery mentions and env the CTEs in
// scope there. Engines attribute columns through CTEs too, so a name that
// may mean a CTE also poisons everything that CTE's body mentions,
// transitively. The base tables the name may mean are poisoned either way:
// refs do not say which one is meant (a DML target is the table even
// under a CTE of its name), and an extra poisoned table only costs an
// Option. Where bodies are resolved in the scope of their reference, the
// names in a CTE's body are looked up in env too, which holds every
// definition the body's own environment has.
func poison(refs []dialect.TableRef, env cteEnv, names nameKeys, present map[uint32]*presence) {
	seen := map[*cteBinding]bool{}
	var visit func(refs []dialect.TableRef, env cteEnv)
	visit = func(refs []dialect.TableRef, env cteEnv) {
		for _, tr := range refs {
			_, may := names.tables(tr.Schema, tr.Name)
			for _, tbl := range may {
				p := present[tbl.OID]
				if p == nil {
					p = &presence{}
					present[tbl.OID] = p
				}
				p.poisoned = true
			}
			if tr.Schema != "" {
				continue
			}
			for _, b := range env.named[names.relMay(tr.Name)] {
				if !seen[b] { // a body can name itself, directly or in a cycle
					seen[b] = true
					next := b.bodyEnv
					if names.refScope {
						next = env
					}
					visit(b.tables(), next)
				}
			}
		}
	}
	visit(refs, env)
}

// AnalyzeAll runs Analyze over every verified rendering and unions the
// results per column — the spec's nullable-most rule for @choose
// projection cases (a case may be nullable where another is not;
// review counterexample F1c). Renderings must already have passed the
// column-agreement check (equal lengths).
func AnalyzeAll(profile dialect.LexerProfile, fe dialect.Frontend, rs []ast.Rendering, descs []dialect.Desc,
	cat *cache.Catalog, overrides map[string]Verdict) ([]bool, error) {

	vs, err := AnalyzeAllVerdicts(profile, fe, rs, descs, cat, overrides)
	if err != nil {
		return nil, err
	}
	out := make([]bool, len(vs))
	for i, v := range vs {
		out[i] = v.Nullable
	}
	return out, nil
}

// AnalyzeAllVerdicts is AnalyzeAll with reasons: the union keeps the
// first rendering's reason while a column stays non-nullable and
// adopts the flipping rendering's reason when one turns it nullable.
// A column, an aggregate and a GROUP BY clause (none, or one with grouping
// sets) can come from different @choose blocks. Renderings combine the cases of
// at most two blocks, so all three may meet in none: their grouping is taken
// over all of them, whichever shapes the enumeration has. It is the only
// property of a shape outside a select item that decides whether the item is
// NULL and that a @choose case can change: FROM, WHERE filters and set
// operations are the same in every rendering, up to guarded fragments, which
// never narrow.
func AnalyzeAllVerdicts(profile dialect.LexerProfile, fe dialect.Frontend, rs []ast.Rendering, descs []dialect.Desc,
	cat *cache.Catalog, overrides map[string]Verdict) ([]Verdict, error) {

	rs = rs[:min(len(rs), len(descs))]
	trees := make([]dialect.Tree, len(rs))
	shapes := grouping{grouped: true}
	for i, r := range rs {
		tree, err := fe.Parse(r.SQL)
		if err != nil {
			return nil, err
		}
		trees[i] = tree
		shapes = shapes.combine(groupingOf(profile, tree, cat))
	}
	var out []Verdict
	for i, r := range rs {
		n := analyzeShape(profile, trees[i], r, descs[i], cat, overrides, shapes)
		if out == nil {
			out = n
			continue
		}
		for c := range out {
			if c < len(n) && !out[c].Nullable && n[c].Nullable {
				out[c] = n[c]
			}
		}
	}
	return out, nil
}

// isGuarded reports whether the rendered offset falls inside an
// @if-present fragment's emission.
func isGuarded(maxR ast.Rendering, loc int) bool {
	if loc < 0 {
		return false
	}
	for _, fr := range maxR.Frags {
		if loc >= fr.Start && loc < fr.End {
			_, ok := fr.Item.(*template.IfPresent)
			return ok
		}
	}
	return false
}
