package dialect

import "fmt"

// JoinType classifies how a FROM relation is introduced.
type JoinType int

const (
	JoinBase JoinType = iota // plain FROM item, not a join
	JoinInner
	JoinLeft
	JoinRight
	JoinFull
	JoinCross
	JoinOther
)

func (j JoinType) String() string {
	switch j {
	case JoinBase:
		return "FROM item"
	case JoinInner:
		return "INNER JOIN"
	case JoinLeft:
		return "LEFT JOIN"
	case JoinRight:
		return "RIGHT JOIN"
	case JoinFull:
		return "FULL JOIN"
	case JoinCross:
		return "CROSS JOIN"
	}
	return "join"
}

// RelRef is one relation of the statement's FROM/target clauses.
type RelRef struct {
	Alias  string // alias if present, else ""
	Table  string // relation name ("" for subselects etc.)
	Schema string // explicit schema/database qualifier, "" when unqualified
	// Only marks a `FROM ONLY table` reference (PostgreSQL): the scan
	// excludes inheritance children, so child rows cannot undermine
	// the parent's NOT NULL declarations.
	Only bool
	Loc  int // byte offset of the relation in the parsed SQL
	Join JoinType
	// NullableSide reports whether this relation sits on a
	// null-extended side of an outer join in this statement (right of
	// LEFT, left of RIGHT, either side of FULL) — the nullability
	// analysis input.
	NullableSide bool
	// JoinAliasHidden reports that the relation sits inside a
	// parenthesized join group carrying its own alias (PostgreSQL
	// `(a JOIN b) AS j`): outside that group the relation's name is not
	// referenceable, so a qualified reference to it written in the
	// core's WHERE resolves to a same-named relation of an ENCLOSING
	// query level when one exists (a correlated sublink, a LATERAL
	// subquery) — or fails. SQLite does the same to one table in aliased
	// parentheses (`(a) AS j`), and then the name can also be another FROM
	// item's; the members of an aliased join keep their names there
	// (JoinAliased). MySQL cannot alias a join group.
	JoinAliasHidden bool
	// JoinAliased reports that the relation sits inside parentheses that
	// carry an alias (SQLite `(a JOIN b) AS j`, `(a) AS j`). Relations does
	// not report that alias as Alias, and the relation's own name may not be
	// visible. JoinAlias is the alias of the outermost ones.
	JoinAliased bool
	JoinAlias   string
	// Renamed reports that columns of the relation can have another name or
	// qualifier than Alias, Table and the catalog say: the relation has a
	// column list, or a join around it has an alias (`(a JOIN b) AS j`,
	// `a JOIN b USING (k) AS j`). Only the PostgreSQL facade sets it.
	Renamed bool
	// ColumnAliases is the column list after the alias (PostgreSQL
	// `orgs AS o(x, y)`): it renames the relation's columns in order, and
	// the columns beyond it keep their names. nil without one. MySQL and
	// SQLite accept such a list on no table.
	ColumnAliases []string
	// JoinColumnsRenamed reports that the relation sits inside a join group
	// whose alias has a column list (`(a JOIN b) AS j(x, y)`), so a bare name
	// can mean another column than the relation's.
	JoinColumnsRenamed bool
	// DMLTarget reports that this relation is the one relation an
	// UPDATE/DELETE writes, so its rows decide only their own fate. Any
	// other relation of the statement is read, and policies treat it like a
	// SELECT's (design 14 §D6). A MySQL multi-table statement that writes
	// several relations, or whose target needs the catalog to tell (an
	// unqualified SET column), marks none. Never set for an INSERT.
	DMLTarget bool
	// Derived is the 1-based index in DerivedRels() of the derived table this
	// relation is; 0 for any other relation. An alias cannot identify it: two
	// items can have the same one, or none. Only the PostgreSQL facade sets it.
	Derived int
	// ArgRefs holds the byte locations of the column references inside the
	// arguments of this table function (`jsonb_each(to_jsonb(o)) AS e`).
	// The function's own output columns are not visible there, so it
	// cannot be what such a reference reads. Only the PostgreSQL facade
	// sets it.
	ArgRefs []int
}

// TableRef is one base-table name referenced anywhere in the
// statement, including subquery and CTE bodies — the policy weaver's
// visibility input (design 14 §11.1) and the nullability analyzer's
// poisoning input (design 05 §2b). References to CTE *names* are
// deliberately included: a CTE shadowing a policy-designated table is
// conservatively treated as touching it (a false positive is a loud
// diagnostic with an opt-out, never a silent leak). Loc is -1 where
// the parser exposes no offset.
type TableRef struct {
	Name   string
	Schema string // explicit schema/database qualifier, "" when unqualified
	Loc    int
	// Local: the name certainly stands for something the statement itself
	// defines, so it reads no relation of its own: a WITH entry in scope,
	// or an item of the FROM clause that a locking clause (FOR UPDATE OF)
	// or the list of a multi-table DELETE names. Set only by DeepTables of
	// a whole statement: a sub-facade does not see the enclosing WITH
	// lists, and false says nothing.
	Local bool
	// Call marks a name written in function form (SQLite `docs('x')`): a
	// virtual table, or a table-valued function such as json_each, which
	// reads no table. The text does not say which.
	Call bool
}

// SubRel is one FROM-reachable derived table, wrapped in its own Tree
// facade so the nullability analyzer can recurse instead of
// distrusting the whole statement (design 05 §2b).
type SubRel struct {
	Alias        string
	NullableSide bool // on a null-extended side of the ENCLOSING level
	// Lateral: the body may read columns of the enclosing level.
	Lateral bool
	// Columns is the column list after the alias, which renames the body's
	// output positionally; nil without one. Only the MySQL facade sets it.
	Columns []string
	Tree    Tree
}

// StarMerger is an optional Tree capability: how the FROM joins merge the
// columns of an unqualified star. The nullability analyzer uses it to match a
// star's columns by position where the engine reports only names
// (NamedProvenance), so only the MySQL facade has it.
type StarMerger interface {
	// StarMerges returns, per relation of Relations(), the columns its join
	// merges with the relations before it (USING). A star lists the merged
	// columns first, then the other columns of the relations before, then
	// the relation's own. ok is false when the FROM clause merges columns in
	// any other way: the star then has another order.
	StarMerges() (using [][]string, ok bool)
}

// StrayAggregator is an optional Tree capability, for an engine that moves an
// aggregate out of the query it stands in: MySQL does so with one that reads
// no column and stands in WHERE, ON or VALUES, which cannot aggregate
// (`(SELECT 1 FROM t WHERE count(*) > 0)`). SQLite and PostgreSQL reject it.
type StrayAggregator interface {
	// HasStrayAggregate reports whether a SELECT has such a call at any
	// depth, CTE bodies and derived tables included. It does not say which
	// query the call belongs to; for one in a CTE body, that depends on where
	// the CTE is read.
	HasStrayAggregate() bool
}

// ReturningRows is an optional Tree capability, for an engine that names a
// base column as the source of a RETURNING item which can be NULL whatever
// that column declares: PostgreSQL 18 for the row before or after the change
// (`old` and `new`; the row a statement does not have is all NULL, design 05
// §3b), SQLite for a scalar subquery (design 05 §2b). A Tree without it has no
// such items.
type ReturningRows interface {
	// ReturningItems returns one entry per item of the statement's own
	// RETURNING list, in order; nil without one.
	ReturningItems() []ReturningItem
}

// ReturningItem is one item of a RETURNING list (ReturningRows).
type ReturningItem struct {
	// Star: the item is a star and returns any number of columns.
	Star bool
	// AllRelations: the item is the unqualified star, which returns the
	// columns of every relation of the statement. Loc is its location.
	AllRelations bool
	Loc          int
	// Old and New report that the item reads the row before or after the
	// change, anywhere in its expression. A qualifier that names a relation
	// of the statement is that relation and is not reported. Only the
	// PostgreSQL facade sets them.
	Old, New bool
	// Sublink: the item is a scalar subquery, as TargetItem.Sublink. Only the
	// SQLite facade sets it.
	Sublink bool
}

// UnsettledQualifiers is an optional Tree capability: the qualifiers whose
// meaning Relations does not settle. Only the SQLite facade has it: SQLite
// accepts several FROM items of one name. On PostgreSQL
// RelRef.JoinAliasHidden is enough.
type UnsettledQualifiers interface {
	// UnsettledQualifiers returns, for the statement's own FROM clause, the
	// alias of every aliased join group, the names of the relations that the
	// alias hides, and the name of every table function without an alias.
	UnsettledQualifiers() []string
}

// OutputRef is one ORDER BY or GROUP BY item that reads a result column
// which is a parameter without a cast (see UntypedOutputReader).
type OutputRef struct {
	Loc int // byte offset of the item in the parsed SQL
	// End is the offset just past the item as it is written, by the
	// engine's own token boundaries: one name, however it is spelled
	// (`U&"\003Fcolumn\003F"` is one identifier, its UESCAPE clause
	// included), or one integer with the signs and parentheses the engine
	// folds into it (`-(-1)`). 0 when the facade cannot tell.
	End int
	// Param is the number of the placeholder that the result column is
	// (1 for $1).
	Param int
	// ImplicitName is set when the item names the column by the name the
	// engine gives a parameter without an alias: that name, spelled so
	// that it can follow AS (PostgreSQL `"?column?"`). A cast changes the
	// column's name, so the fix needs this alias as well. It is the
	// facade's spelling, not the item's: an item can spell the name in a
	// form that is several tokens (`U&"\003Fcolumn\003F"`).
	ImplicitName string
}

// UntypedOutputReader is an optional Tree capability, for an engine that
// infers parameter types and lets ORDER BY and GROUP BY read a result
// column by its name or position. PostgreSQL gives a result column that
// is nothing but a parameter (`SELECT $1 AS v`) the type text as soon as
// such an item reads it, and otherwise leaves the type to the clauses
// analyzed later (LIMIT, OFFSET). An item that is not in every shape
// therefore makes the parameter's type depend on the shape. Only the
// PostgreSQL facade has it: the other dialects take parameter types from
// annotations.
type UntypedOutputReader interface {
	// UntypedOutputRefs returns the items of the statement's own ORDER BY
	// and GROUP BY, grouping sets included, that are a bare name or an
	// integer and may read such a result column. It over-reports where the
	// tree does not settle the reading: a GROUP BY name that is also a
	// column of the FROM clause, and a position behind a star. The query
	// of an INSERT … SELECT counts as the statement's own. nil for a set
	// operation, which types its columns before the ORDER BY.
	UntypedOutputRefs() []OutputRef
}

// CTEDef is one WITH-list definition.
type CTEDef struct {
	Name      string
	Recursive bool
	// Columns is the column list after the name, which renames the body's
	// output positionally; nil without one.
	Columns []string
	// Tree is the facade over the body, nil when the body is not a
	// plain query (a data-modifying CTE): such bodies expose only
	// RETURNING rows via a target list the engine attributes to the
	// base tables the DML reads.
	Tree Tree
	// PoisonTables lists every base-table name a data-modifying body
	// (nil Tree) mentions. PostgreSQL attributes a wCTE column through
	// GetCTETargetList — the RETURNING list — to a base table's OID,
	// and that table may sit on a null-extended side of a join inside
	// the DML (e.g. RETURNING a RIGHT JOIN's null-extended side). The
	// analyzer must POISON these OIDs so no clean OUTER instance of the
	// same table can vouch for the null-extended provenance (design 05
	// §2b). Populated only by the PostgreSQL facade — MySQL/SQLite CTE
	// bodies are SELECT-only, so it stays nil there.
	PoisonTables []TableRef
}

// StmtKind is the statement class sqletch supports.
type StmtKind int

const (
	StmtOther StmtKind = iota
	StmtSelect
	StmtUpdate
	StmtInsert
	StmtDelete
)

// ColRef is one reference to a column or to a relation anywhere in the
// statement: a column reference, `alias.*`, or an entry of the
// statement's own locking clause (Relation).
type ColRef struct {
	Fields     []string // qualified parts, e.g. ["u", "id"] or ["id"]
	Star       bool     // reference ends in * (e.g. u.*); Fields is the part before it
	Loc        int      // byte offset in the parsed SQL (-1 when the facade cannot tell)
	InSubquery bool     // inside a sublink/derived table/CTE scope
	// Relation marks an entry of the table list of the statement's own
	// locking clause (`FOR UPDATE OF o`) or of a MySQL multi-table DELETE
	// (`DELETE o, u FROM …`): Fields names a relation of the
	// statement's FROM clause (the alias when it has one), never a
	// column. A locking clause inside a subquery names only that
	// subquery's relations and is not reported.
	Relation bool
	// ScopeAliases is the set of effective relation names (alias if
	// present, else table name) introduced by the subquery scope(s)
	// ENCLOSING this reference — the union across every enclosing
	// subquery level, as far as they are visible at the reference (a
	// derived table does not see the FROM items beside it), but NOT the
	// top-level statement's own FROM. It is
	// nil for a top-level reference. R3 uses it to resolve a qualified
	// reference innermost-first: a qualifier found here is bound by a
	// nearer scope (SQL resolves innermost-first), so the reference does
	// not touch a same-named top-level relation and its guard need not
	// be re-derived. A correlated reference — whose qualifier is a
	// top-level relation absent from every enclosing subquery FROM — is
	// NOT listed here and is still checked. Facades under-collect rather
	// than over-collect: a
	// missing name only preserves the pre-existing (sound) check, an
	// extra name would wrongly suppress one.
	ScopeAliases []string
	// Scope holds the FROM items of those scopes that the reference sees,
	// the ones without a name included: what can define an unqualified
	// name before the statement's own relations are asked. Facades
	// over-collect rather than under-collect here: a missing item can have
	// a valid reference refused. An item without a table can define any
	// name, so a facade that cannot tell what a clause sees adds one.
	// Outside a subquery only such an item occurs.
	Scope []ScopeItem
	// ScopeOutputs are the output aliases of those scopes' select lists
	// that the engine can read at the reference.
	ScopeOutputs []string
	// Outputs are the names of the statement's own output columns that the
	// engine can read at the reference. OutputFirst says that it reads them
	// before the FROM clause, not after it.
	Outputs     []string
	OutputFirst bool
	// Visible is the part of Relations that a reference in the statement's
	// own FROM clause sees: a join's ON its two sides, a LATERAL item or a
	// function call the items before it. It is zero when the reference sees
	// all of them, and for the first item, where no name of a valid
	// statement reads one.
	Visible RelRange
	// Detached marks a reference in a WITH body or a derived table of the
	// statement that is not LATERAL: it does not see the statement's own
	// relations.
	Detached bool
	// Returning marks a reference in the statement's own RETURNING list, a
	// subquery there included, where PostgreSQL 18 has the rows `old` and
	// `new`. Only the PostgreSQL facade sets it.
	Returning bool
}

// ScopeItem is a FROM item of a subquery.
type ScopeItem struct {
	Name string // alias, else table or function name; "" without one
	// Table and Schema name the table it reads, as written. Table is ""
	// for any other item and for a name that can be a CTE's.
	Table, Schema string
	Aliased       bool // Name is an alias
	Renamed       bool // a column list can give the columns other names
}

// ScopeNames returns the names of items, without the empty ones.
func ScopeNames(items []ScopeItem) []string {
	var out []string
	for _, it := range items {
		if it.Name != "" {
			out = append(out, it.Name)
		}
	}
	return out
}

// ColumnOrigin is one reading of a select item as a column (TargetItem.Origins).
type ColumnOrigin struct {
	// Path is the column's path; it ends in "*" for a star.
	Path []string
	// Casts are the names that the item calls as functions on the column,
	// except those of polymorphic types (`anyelement`), which keep it whatever
	// its type is. The reading holds only if each names the column's type.
	Casts []string
}

// NullabilityBuiltins returns, sorted, every builtin function name under
// which the nullability analyzer grants a non-null verdict
// (TargetItem.FuncName: the total functions and the strict aggregates,
// design 05 §2b). On an engine whose overload resolution lets a user
// function of such a name win an unqualified call (PostgreSQL), the
// snapshot records which of these names a user function carries
// (cache.Catalog.ShadowedBuiltins), and the analyzer grants nothing
// under a recorded name.
func NullabilityBuiltins() []string {
	return []string{"avg", "count", "max", "min", "now", "sum"}
}

// TargetItem is one projection entry.
type TargetItem struct {
	Name      string // output alias ("" if none)
	Star      bool   // item is * or qualifier.*
	Qualifier string // "u" for u.*; "" for bare *
	FuncName  string // builtin-lookup key when the item is a bare call: the name as the engine matches builtins (PG exact post-parse, MySQL/SQLite ASCII-lowered) — never a Go Unicode fold
	// FieldCall marks a call the engine reads as a field selection when no
	// function of that name takes the argument: PostgreSQL resolves f(x)
	// to x.f for a row-valued x with a field f. Set for an unqualified
	// call with exactly one argument and nothing else (no DISTINCT, ORDER
	// BY, FILTER, OVER, VARIADIC, argument name or star). A builtin's
	// guarantee then holds only when the builtin takes the argument
	// (design 05 §2b). MySQL and SQLite have no such reading.
	FieldCall bool
	// Total marks an expression that can never evaluate to NULL
	// regardless of data: a non-NULL literal, EXISTS, an IS [NOT]
	// NULL / boolean test, a non-null value function, a cast of a
	// total expression, or coalesce with at least one total argument.
	// Data-INDEPENDENT only — a column reference never makes an
	// expression total (its nullability is the analyzer's job).
	Total bool
	// AggArg is the qualified path of the call's single bare-column
	// argument (["u","org_id"] or ["org_id"]) when the item is a
	// plain aggregate call over exactly one column with no FILTER
	// clause and no OVER clause; nil otherwise. The nullability
	// analyzer combines it with GROUP BY presence: an aggregate over
	// a non-nullable column of a non-null-extended relation is
	// non-null when every output row's group is non-empty.
	AggArg []string
	// Column is the qualified path of the column when the item is a bare
	// column reference, parenthesized or not; nil for every other item. The
	// nullability analyzer uses it to follow an output name to its source
	// where the engine reports only names (NamedProvenance), to tell whether
	// a query exposes columns of its FROM clause, and to name the outputs of a
	// body.
	Column []string
	// Origins are the columns the engine may report as the item's source, one
	// per reading of the item: a Column, also through casts that keep its type,
	// a field of a relation's row, or a qualified star. nil for an item that
	// has no source or reads only the statement's own FROM. The nullability
	// analyzer uses it to find the outer columns a LATERAL body returns. Only
	// the PostgreSQL facade sets it: MySQL's reports need a confirmation that
	// outer columns never get, and SQLite has no LATERAL.
	Origins []ColumnOrigin
	// Sublink marks a projection item that IS a scalar subquery
	// (`(SELECT …)`). Such a column can be NULL when the subquery matches
	// no rows, regardless of the subquery column's catalog nullability.
	// PostgreSQL/MySQL report no base-table provenance for it (SrcRel=0),
	// but SQLite's sqlite3_column_origin_name resolves THROUGH the sublink
	// to the base column, so the analyzer must not trust that provenance
	// for a Sublink item (audit-19). ReturningItem.Sublink is the same for a
	// RETURNING list, which TargetItems does not report.
	Sublink bool
	// Loc of a qualified star is that of its ColRef.
	Loc int
}

// AggregateCall is one aggregate call (see Tree.Aggregates).
type AggregateCall struct {
	// Columns are the column references in the call's arguments, FILTER and
	// ORDER BY, without those inside a subquery there; Subquery reports that
	// there is one.
	Columns  [][]string
	Subquery bool
	// Scopes are the queries between the statement and the call, outermost
	// first; empty when the call stands in the statement itself. Each is a
	// facade of only what the call sees of that query: its WITH list and its
	// FROM clause are separate entries, and a call inside the FROM clause or
	// a CTE body sees no FROM clause at that level.
	Scopes []Tree
}

// Tree is the narrow dialect-AST facade the rules engine consumes.
// Deliberately minimal: extending it is a compile-visible act.
type Tree interface {
	StmtCount() int
	Kind() StmtKind
	Relations() []RelRef
	// DeepTables reports every base-table name referenced anywhere in
	// the statement, and every name that may be one (TableRef.Call) —
	// subqueries and CTE bodies included, unlike
	// Relations, which stops at the statement's own FROM/target
	// clauses. The policy weaver compares the two to reject designated
	// tables in positions it cannot scope (design 14 §D6).
	DeepTables() []TableRef
	ColumnRefs() []ColRef
	TargetItems() []TargetItem
	// TopConjunctLocs returns the byte locations of the statement's
	// top-level WHERE conjuncts (AND-flattened).
	TopConjunctLocs() []int
	// HavingConjunctLocs is TopConjunctLocs for the statement-level
	// HAVING clause (empty when the statement has none).
	HavingConjunctLocs() []int
	// OrderByLocs returns byte locations of statement-level ORDER BY
	// item expressions.
	OrderByLocs() []int
	// OrderByNameLocs and GroupByNameLocs return the byte locations of
	// the statement-level ORDER BY / GROUP BY items that are one
	// unqualified name and nothing else (parentheses around it apart):
	// the positions where an engine can read a bare name as an output
	// column. An item inside an expression, a grouping set or a window
	// definition is not reported.
	OrderByNameLocs() []int
	GroupByNameLocs() []int
	HasDistinctOn() bool
	HasLockingClause() bool
	// HasFetchWithTies reports FETCH FIRST … WITH TIES, which makes
	// the ORDER BY clause mandatory (@order-by then needs a @default).
	HasFetchWithTies() bool
	// HasSetOperation reports a statement-level set operation
	// (UNION/INTERSECT/EXCEPT, SQLite compound selects). Engines may
	// attribute set-op output to a branch's base table (SQLite: the
	// FIRST branch), which no per-branch analysis can license —
	// SrcRel narrowing is off for the level (design 05 §2b).
	HasSetOperation() bool
	// SetOpBranches returns the leaf query cores of a statement-level
	// set operation in document order — nested and parenthesized
	// operands flattened — each as a sub-facade (Kind StmtSelect) whose
	// Relations are that core's own FROM relations, located (Loc) in
	// the ORIGINAL parsed SQL, and whose DeepTables are everything the
	// core reads. Clauses owned by the whole set operation (its WITH,
	// ORDER BY, LIMIT) belong to no branch; a parenthesized operand's
	// own clauses belong to its branch. nil when the statement is not
	// a set operation. The policy weaver scopes every branch
	// independently (design 14 §13); it cross-checks this list against
	// its own lexical branch split and refuses on any disagreement.
	SetOpBranches() []Tree
	// NestedCores returns every leaf query core nested under the
	// statement in a position the policy weaver may scope (design 14
	// §14, §15): the body of a non-recursive WITH entry whose body is a
	// query, a FROM-position subquery (LATERAL included), and the body
	// of an EXISTS / IN / op ANY / op ALL / scalar subquery in a core's
	// WHERE or HAVING — recursively, with a set operation inside any of
	// them flattened into its leaf cores like SetOpBranches. Each is a
	// located sub-facade (Kind StmtSelect) whose Relations are that
	// core's own FROM relations. The statement's own cores (itself, or
	// its SetOpBranches) are not listed, and neither is a subquery in
	// any other clause (SELECT list, ORDER BY, ON, …), an ARRAY
	// subquery, or a WITH RECURSIVE list. The order is deterministic
	// for a given statement. A facade that does not support nested
	// weaving returns nil, which keeps every nested designated read a
	// refused hidden read.
	NestedCores() []Tree
	// DerivedRels returns the statement's own FROM-reachable derived
	// tables, each wrapped in a sub-facade for recursive analysis.
	DerivedRels() []SubRel
	// CTEs returns the statement's WITH-list definitions in order.
	CTEs() []CTEDef
	// HasUnresolvableProvenance reports that the ORACLE's column
	// attribution for this statement can cross-resolve to a wrong
	// catalog entry: MySQL/SQLite attribute by BARE table name with
	// no database qualifier, so any db-qualified reference anywhere
	// in the statement (subqueries included) poisons every
	// name-keyed attribution. PostgreSQL attributes by OID and always
	// reports false (design 05 §2a).
	HasUnresolvableProvenance() bool
	// HasGroupingSets reports ROLLUP / CUBE / GROUPING SETS in the
	// statement-level GROUP BY: super-aggregate rows null out grouping
	// columns regardless of catalog NOT NULL, so SrcRel-based
	// narrowing is unsound while one is present (design 05 §2a).
	HasGroupingSets() bool
	// HasGroupBy reports a statement-level GROUP BY clause (of any
	// form). With one present — and no grouping sets — every output
	// row aggregates a NON-EMPTY group, which is what lets strict
	// aggregates over non-nullable columns narrow (design 05 §3a).
	HasGroupBy() bool
	// Aggregates returns the aggregate calls that may belong to a SELECT:
	// those in its select list, HAVING, ORDER BY and window definitions, at
	// any depth, subqueries included. One in a subquery belongs to the
	// innermost query whose columns its arguments read, which only the
	// catalog can tell (design 05 §2c); see also StrayAggregator. Window
	// functions are not aggregates, but their arguments and windows may
	// contain some. nil for any other statement and for a set operation, and
	// always on PostgreSQL, which rejects a bare column beside an aggregate.
	Aggregates() []AggregateCall
	// NotNullConjuncts returns the bare column reference of every
	// depth-0 statement-level WHERE conjunct of the exact form
	// `col IS NOT NULL`. Loc is the conjunct's byte offset in the
	// parsed SQL — the analyzer uses it to require the conjunct to be
	// SKELETON text (present in every shape) before narrowing.
	NotNullConjuncts() []ColRef
	// HasConflictUpdate reports a statement whose conflict handling
	// MODIFIES an existing row — PostgreSQL/SQLite `ON CONFLICT … DO
	// UPDATE`, MySQL `ON DUPLICATE KEY UPDATE`, MySQL `REPLACE`, and
	// SQLite's REPLACE algorithm (`INSERT OR REPLACE`, `REPLACE INTO`,
	// `UPDATE OR REPLACE`); the REPLACE forms delete the colliding row
	// (such a facade also implements ConflictDeleter). A `DO NOTHING`
	// arm, `INSERT IGNORE`, and every other statement report false. The
	// policy weaver refuses to weave such an
	// upsert on a designated table (design 14 §D6, owner decision
	// 2026-08-21): the DO UPDATE arm rewrites rows but cannot carry a
	// woven WHERE that scopes the conflict, so refusal is the sound
	// minimum.
	HasConflictUpdate() bool
	// NestedDML reports every data-modifying statement nested inside
	// this one — PostgreSQL's data-modifying CTEs (`WITH d AS (DELETE
	// … RETURNING …) …`), at any depth — as (kind, target table)
	// pairs, in document order. An INSERT whose conflict arm modifies
	// rows (`ON CONFLICT … DO UPDATE`) is reported with Upsert set; a
	// plain nested INSERT is reported with Upsert false. A nested MERGE
	// (PostgreSQL 17) is listed once for each kind of action it has, with
	// Merge set. The top-level
	// statement itself is never listed. The policy weaver refuses a
	// designated target of a nested UPDATE/DELETE/upsert whose kind the
	// policy covers, whatever the outer statement's kind (design 14
	// §D6, owner decision 2026-10-21). MySQL and SQLite admit only
	// SELECT bodies in WITH, so their facades report nothing.
	NestedDML() []NestedDML
	// MergedColumns returns the column names that the joins of the
	// statement's own FROM clause merge with USING, and whether a NATURAL
	// join, whose names the tree does not say, merges others. A bare
	// reference to a merged column reads the value of the join, not a
	// column of one relation (design 05 §3a).
	MergedColumns() (using []string, natural bool)
	// MergingJoins returns the joins of the statement's own FROM clause
	// that MergedColumns speaks of, outer joins before the ones inside
	// them.
	MergingJoins() []MergingJoin
	// ValueTargets reports every direct value position (design 20 §3.1)
	// of the statement: a placeholder that is the whole value of an
	// INSERT VALUES item paired with an explicit column list, or of a
	// single-column UPDATE SET item — looking through explicit casts and
	// parentheses, never through any other expression. Conflict arms,
	// INSERT … SELECT/SET, tuple and subfield assignments, and every
	// other clause are not listed. Facades under-report rather than
	// over-report: an unlisted position keeps its parameter a plain
	// value, while a wrongly listed one could make it nullable.
	ValueTargets() []ValueTarget
}

// MergingJoin is a join whose condition is a list of column names: USING,
// or the common columns of a NATURAL join, which the tree does not say.
// Left and Right are the relations on its two sides, in text order.
type MergingJoin struct {
	Natural     bool
	Using       []string
	Left, Right RelRange
}

// RelRange is the part of Relations() from the index From up to To, which
// is not in it. The relations of a join, and those in front of a FROM item,
// stand side by side there, and a list of them for each join of a chain
// would grow with the square of its length.
type RelRange struct{ From, To int }

// Extend returns r and the relations behind it up to the index to. They
// begin at from, which is where r ends unless it is zero.
func (r RelRange) Extend(from, to int) RelRange {
	if r == (RelRange{}) {
		r.From = from
	}
	r.To = to
	return r
}

// MergedNames is Tree.MergedColumns over the joins MergingJoins returns.
func MergedNames(joins []MergingJoin) (using []string, natural bool) {
	for _, j := range joins {
		using = append(using, j.Using...)
		natural = natural || j.Natural
	}
	return using, natural
}

// NestedDML is one data-modifying statement nested inside the parsed
// statement (see Tree.NestedDML).
type NestedDML struct {
	Kind   StmtKind // StmtUpdate, StmtDelete, or StmtInsert
	Table  string   // target relation name
	Schema string   // explicit schema qualifier, "" when unqualified
	// Upsert marks a nested INSERT whose conflict arm modifies rows
	// (ON CONFLICT … DO UPDATE) — an update-shaped modification.
	Upsert bool
	// Merge marks an action of a MERGE: the statement is listed once for
	// each kind of action its WHEN clauses have.
	Merge bool
	Loc   int // byte offset of the target relation in the parsed SQL
	// Reads are the relations the statement reads at any depth: every
	// occurrence in its own text but the target, and everything in the
	// body of a CTE it names, whose rows decide what it writes. A CTE is
	// found by name whatever its scope, so the list can hold too much,
	// never too little. Document order.
	Reads []TableRef
}

// ValueTarget is one direct value position: the placeholder at Loc (a
// byte offset in the parsed SQL) is the entire value written into
// Column of the statement's target relation.
type ValueTarget struct {
	Column string
	// Qualifier is the table/alias qualifier written on the target
	// column (MySQL `SET u.nickname = ?`), "" when unqualified.
	Qualifier string
	Loc       int
}

// ParseError reports a dialect parse failure at a byte offset into the
// parsed SQL (rendered text; callers map it back to the template).
type ParseError struct {
	Pos int
	Msg string
}

func (e *ParseError) Error() string { return fmt.Sprintf("parse error at %d: %s", e.Pos, e.Msg) }

// ColumnEquality is a condition `a.x = b.y` between two qualified columns.
type ColumnEquality struct{ Left, Right ColRef }

// ColumnEqualities is an optional Tree capability of a dialect whose
// catalog can hold cache.Table.ContentRowid: the equalities that are true
// in every row the FROM and WHERE clauses of a SELECT let through, whatever
// its other conditions are. nil for a set operation, for a statement with
// an outer join, and where the facade is not certain.
type ColumnEqualities interface {
	ColumnEqualities() []ColumnEquality
}

// ConflictDeleter is an optional Tree capability: HasConflictDelete
// reports a statement whose conflict handling DELETES an existing row
// (MySQL `REPLACE`, F10; SQLite `INSERT OR REPLACE` / `REPLACE INTO` /
// `UPDATE OR REPLACE`, F17). The policy weaver then governs the
// statement by `delete` coverage in addition to the `update` coverage
// HasConflictUpdate already triggers (design 14 §5, upsert refinement).
// A Tree that does not implement it has no deleting conflict form.
type ConflictDeleter interface {
	HasConflictDelete() bool
}

// ConstraintConflicts is an optional Tree capability of a dialect whose
// tables can say how a violated constraint is resolved
// (cache.Table.ConflictReplace): ConstraintsResolveConflicts reports an
// INSERT or UPDATE that leaves the resolution of at least one UNIQUE or
// PRIMARY KEY collision to the table.
type ConstraintConflicts interface {
	ConstraintsResolveConflicts() bool
}

// Frontend parses rendered SQL and answers node-completeness probes
// (design 02 §4). Probe methods return nil when the fragment forms
// exactly one complete node of its slot.
type Frontend interface {
	Parse(sql string) (Tree, error)
	ProbeExpr(expr string) error
	ProbeJoinItem(item string) error
	ProbeOrderBy(clause string) error
	ProbeOrderByKey(expr string) error
	ProbeGroupBy(clause string) error
	ProbeSetItem(item string) error
	ProbeInsertValue(expr string) error
}

// JoinProbeTable is the relation in front of the probed item in every
// ProbeJoinItem implementation.
const JoinProbeTable = "sqletch_probe_t"

// JoinProbeBaseChanged is the ParseError message for an item that is
// attached to the relation before it instead of joining a new one.
const JoinProbeBaseChanged = "fragment changes the preceding FROM entry; it must start with its join keyword"

// IsJoinProbeBase reports whether rel is still the plain probe table. An
// item that starts with an alias, a word that is an alias on this dialect
// only (`full` on MySQL) or call arguments makes it another relation,
// which the shape without the item does not have.
func IsJoinProbeBase(rel RelRef) bool {
	return rel.Table == JoinProbeTable && rel.Schema == "" && rel.Alias == ""
}
