// Package cache holds the committed oracle cache and the catalog
// snapshot model. In P3 only the catalog data model is needed (the
// resolver and star expansion consume it); the oracle fills it from a
// live database in P4. See docs/design/04-type-oracle.md §3.
package cache

import (
	"cmp"
	"slices"
	"strings"
)

// Catalog is an offline snapshot of the schema portions sqletch needs:
// relation and column existence, types, NOT NULL, and defaults.
type Catalog struct {
	Format   int    `json:"format"`
	SchemaFP string `json:"schema_fp"`
	// ViewReads says this snapshot recorded what every view reads
	// (Table.Reads): a policy on a table must also govern the views over
	// it (design 14 §16). A catalog that holds views without it predates
	// the record, and what its views read is unknown. omitempty, and set
	// only when a view exists, keeps view-free catalogs byte-identical.
	ViewReads bool `json:"view_reads,omitempty"`
	// ViewReadsVersion is the version of the rules under which the
	// snapshot determined what the views read, where its dialect has more
	// than one (dialect.ViewReadsVersion). Absent means version 1, so a
	// dialect that never changed its rules, and every catalog without
	// views, keeps its bytes. Read it through HasViewReads.
	ViewReadsVersion int `json:"view_reads_version,omitempty"`
	// Inheritance is the version of the rules under which this snapshot
	// lists the relations of the schema (Tables) and which of them return
	// rows of another (Inherits), also when none does; each dialect
	// counts its own versions (dialect.RelationsRecord). 0 and every
	// version below the dialect's current one predate the record the
	// policy check reads: a relation or an edge can be missing, and any
	// two tables may share rows (design 14 §17.2).
	Inheritance int `json:"inheritance,omitempty"`
	// Inherits lists every relation that inherits from another
	// (PostgreSQL: inheritance children and partitions; MySQL: the
	// members of a MERGE table, whose parent it is) with its direct
	// parents, sorted by child. It names relations of every kind, also
	// those Tables does not hold (a foreign table can be a child or a
	// partition): the rows of a child are returned by a read of each
	// relation it inherits from, whatever the child is.
	Inherits []Inherit `json:"inherits,omitempty"`
	// Nullability is the version of the nullability record this snapshot
	// carries (NullabilityVersion): which rules the engine was asked
	// under for the facts the nullability analyzer narrows from. Only a
	// dialect that versions this record (dialect.NullabilityRecord) sets
	// it. On such a dialect a catalog with a lower version was taken
	// under older rules, and its facts can grant a non-null verdict the
	// current rules withhold; the schema fingerprint does not tell the
	// two apart (design 04 §3).
	Nullability int `json:"nullability,omitempty"`
	// ShadowedBuiltins lists, sorted, the builtin function names the
	// nullability analyzer grants under (dialect.NullabilityBuiltins)
	// that a user-defined function of this schema carries too. On
	// PostgreSQL such a function can win overload resolution for an
	// unqualified call (count(bigint) beats count("any")) and return
	// NULL, so the analyzer grants nothing under a listed name (design
	// 05 §2b). omitempty, and set only when such a function exists,
	// keeps every other catalog byte-identical; that the engine was
	// asked is stated by Nullability (version 2 and later), so a
	// PostgreSQL catalog without the field and below that version says
	// nothing about such functions.
	ShadowedBuiltins []string `json:"shadowed_builtins,omitempty"`
	// ForeignTables names, sorted by (schema, name), the foreign tables
	// of the schema. Tables holds none of them, and the engine checks
	// none of their constraints: a name written in a query that may
	// denote one must not be taken for the table of that name in
	// another schema (design 05 §2a). omitempty, and set only when one
	// exists, keeps every other catalog byte-identical; that the engine
	// was asked is stated by Nullability (version 3 and later).
	ForeignTables []RelName `json:"foreign_tables,omitempty"`
	Tables        []Table   `json:"tables"`
}

// ContentRowid names the table whose rows another table returns, and the
// columns of it that hold the rowid, in lower case where the engine names
// them (`rowid`) and as declared otherwise.
type ContentRowid struct {
	Table   RelName  `json:"table"`
	Columns []string `json:"columns"`
}

// Inherit is one relation and the relations it inherits from directly,
// sorted by (schema, name).
type Inherit struct {
	Child   RelName   `json:"child"`
	Parents []RelName `json:"parents"`
}

// InheritanceVersion is the current version of PostgreSQL's relations
// record (Catalog.Inheritance):
//
//	1: Inherits lists the edges of pg_inherits.
//	2: Tables holds the relations without columns.
//
// The nullability analyzer needs version 1 only (RecordsInherits).
const InheritanceVersion = 2

// RecordsInherits reports whether the engine was asked which relations
// inherit from which, under any version of the record.
func (c *Catalog) RecordsInherits() bool { return c.Inheritance > 0 }

// NullabilityVersion is the current version of the nullability record:
//
//	1: Column.NotNull is false for a column whose not-null constraint is
//	   not validated (PostgreSQL 18 NOT VALID).
//	2: ShadowedBuiltins lists the user functions that carry a builtin
//	   name the analyzer grants under; an empty list says there is none.
//
//	3: ForeignTables names the foreign tables; an empty list says there
//	   is none.
//
// Raise it whenever a snapshot starts to record a fact differently, or
// a new fact, that the nullability analyzer narrows from.
const NullabilityVersion = 3

// RelName names a relation the way the engine's catalog reports it.
type RelName struct {
	Schema string `json:"schema"`
	Name   string `json:"name"`
}

type Table struct {
	Schema string `json:"schema"`
	Name   string `json:"name"`
	OID    uint32 `json:"oid"`
	// HasChildren marks a plain-inheritance parent (PostgreSQL:
	// relhassubclass on relkind 'r'). Children may DROP an inherited
	// NOT NULL (proven on PG 16), so a parent scan can return NULL
	// where attnotnull says otherwise — the analyzer must not narrow
	// such tables unless the reference is `FROM ONLY`. Partitioned
	// parents ('p') are exempt: partitions cannot drop inherited NOT
	// NULL (42P16); one with a foreign partition is found through
	// Catalog.ForeignDescendants instead. omitempty keeps every
	// inheritance-free catalog byte-identical.
	HasChildren bool `json:"has_children,omitempty"`
	// IsView marks a relation that is a VIEW rather than a base table.
	// SQLite's column-origin attribution (sqlite3_column_origin_name)
	// resolves a view's result columns THROUGH to the view's base
	// tables, whose declared NOT NULL the view's (invisible, possibly
	// null-extending) body need not preserve — so a base table appearing
	// directly in FROM must not be allowed to vouch for a column that
	// actually flows through a view. The nullability analyzer treats any
	// view in play as a wholesale narrowing kill-switch. The PostgreSQL
	// (relkind v/m) and MySQL server (table_type VIEW) snapshots record it
	// too (their view-provenance fix), and design 20 relies on it on
	// every dialect: a view's column NOT NULL does not carry its base
	// column's constraint, so a write into a view never derives a
	// nullable parameter. The native MySQL catalog refuses CREATE VIEW.
	// omitempty keeps view-free catalogs byte-identical.
	IsView bool `json:"is_view,omitempty"`
	// Reads lists, for a view, every relation its body reads, directly
	// or through other views, sorted by (schema, name). ReadsUnknown
	// marks a view whose body the snapshot could not read; whoever asks
	// what it reads must assume anything. Both are also set for a table
	// that returns rows of other relations by its definition (SQLite: a
	// virtual table, and the tables a virtual table keeps its data in).
	Reads        []RelName `json:"reads,omitempty"`
	ReadsUnknown bool      `json:"reads_unknown,omitempty"`
	// ColumnsHidden marks a MERGE table (MySQL) with more columns than
	// Cols: the server hides those the snapshot account has no right on.
	// omitempty keeps every other catalog byte-identical.
	ColumnsHidden bool `json:"columns_hidden,omitempty"`
	// ContentRowid is set for a table whose every row is the row of
	// another table with the same rowid (SQLite: FTS5 external content).
	ContentRowid *ContentRowid `json:"content_rowid,omitempty"`
	// ConflictReplace says that an INSERT or UPDATE of the table can delete
	// another row: a UNIQUE or PRIMARY KEY constraint resolves a collision
	// that way (SQLite ON CONFLICT REPLACE). ConflictUnknown says that the
	// table's definition could not be read for it.
	ConflictReplace bool     `json:"conflict_replace,omitempty"`
	ConflictUnknown bool     `json:"conflict_unknown,omitempty"`
	Cols            []Column `json:"cols"`
}

type Column struct {
	Name     string `json:"name"`
	Att      int16  `json:"att"`
	TypeOID  uint32 `json:"type_oid"`
	TypeName string `json:"type_name"`
	// Collation is the collation of a character column, which names its
	// character set too, in a MERGE table and its members (MySQL): TypeName
	// does not say it, and the server does not compare it (design 14
	// §11.27). Every other table leaves it out, so a catalog without MERGE
	// tables keeps its bytes.
	Collation  string `json:"collation,omitempty"`
	NotNull    bool   `json:"not_null"`
	HasDefault bool   `json:"has_default"`
	// AutoIncrement marks a MySQL AUTO_INCREMENT column: the server stores
	// the next value when a statement inserts 0 (without
	// NO_AUTO_VALUE_ON_ZERO). HasDefault is set too.
	AutoIncrement bool `json:"auto_increment,omitempty"`
}

// Lookup finds a table by unqualified name, preferring the "public"
// schema on ties. Returns nil when absent.
func (c *Catalog) Lookup(name string) *Table {
	var found *Table
	for i := range c.Tables {
		t := &c.Tables[i]
		if t.Name != name {
			continue
		}
		if t.Schema == "public" {
			return t
		}
		if found == nil {
			found = t
		}
	}
	return found
}

// LookupQualified finds a table by an explicit schema qualifier, or
// falls back to Lookup's unqualified resolution when schema is empty.
// An explicitly qualified name never falls back: resolving it to a
// same-named table of another schema is exactly the confusion the
// nullability analysis must not inherit.
func (c *Catalog) LookupQualified(schema, name string) *Table {
	if schema == "" {
		return c.Lookup(name)
	}
	for i := range c.Tables {
		t := &c.Tables[i]
		if t.Schema == schema && t.Name == name {
			return t
		}
	}
	return nil
}

// LookupOID finds a table by OID. Returns nil when absent.
func (c *Catalog) LookupOID(oid uint32) *Table {
	for i := range c.Tables {
		if c.Tables[i].OID == oid {
			return &c.Tables[i]
		}
	}
	return nil
}

func (t *Table) Col(name string) *Column {
	for i := range t.Cols {
		if t.Cols[i].Name == name {
			return &t.Cols[i]
		}
	}
	return nil
}

func (t *Table) ColByAtt(att int16) *Column {
	for i := range t.Cols {
		if t.Cols[i].Att == att {
			return &t.Cols[i]
		}
	}
	return nil
}

func relNameCmp(a, b RelName) int {
	return cmp.Or(strings.Compare(a.Schema, b.Schema), strings.Compare(a.Name, b.Name))
}

// SetInherits records which relations inherit from which, and that the
// record was taken (Inheritance), also when none does. direct maps a
// child to its direct parents. A dialect with a version count of its own
// states it after the call.
func (c *Catalog) SetInherits(direct map[RelName][]RelName) {
	c.Inheritance = InheritanceVersion
	c.Inherits = nil
	for child, parents := range direct {
		ps := slices.Clone(parents)
		slices.SortFunc(ps, relNameCmp)
		ps = slices.Compact(ps)
		if len(ps) > 0 {
			c.Inherits = append(c.Inherits, Inherit{Child: child, Parents: ps})
		}
	}
	slices.SortFunc(c.Inherits, func(a, b Inherit) int { return relNameCmp(a.Child, b.Child) })
}

// SetForeignTables records the foreign tables' names (ForeignTables).
func (c *Catalog) SetForeignTables(names []RelName) {
	c.ForeignTables = nil
	if len(names) == 0 {
		return
	}
	ns := slices.Clone(names)
	slices.SortFunc(ns, relNameCmp)
	c.ForeignTables = slices.Compact(ns)
}

// SetShadowedBuiltins records the builtin function names that a
// user-defined function carries (ShadowedBuiltins).
func (c *Catalog) SetShadowedBuiltins(names []string) {
	c.ShadowedBuiltins = nil
	if len(names) == 0 {
		return
	}
	ns := slices.Clone(names)
	slices.Sort(ns)
	c.ShadowedBuiltins = slices.Compact(ns)
}

// ShadowsBuiltin reports whether a user-defined function carries the
// builtin function name (compared exactly, as the engine reports it).
func (c *Catalog) ShadowsBuiltin(name string) bool {
	return slices.Contains(c.ShadowedBuiltins, name)
}

// InheritedFrom returns, for every relation that inherits, all the
// relations it inherits from, directly or through other children,
// sorted by (schema, name).
func (c *Catalog) InheritedFrom() map[RelName][]RelName {
	direct := map[RelName][]RelName{}
	for _, in := range c.Inherits {
		direct[in.Child] = in.Parents
	}
	out := make(map[RelName][]RelName, len(direct))
	for child := range direct {
		seen := map[RelName]bool{}
		stack := slices.Clone(direct[child])
		for len(stack) > 0 {
			n := stack[len(stack)-1]
			stack = stack[:len(stack)-1]
			if seen[n] {
				continue
			}
			seen[n] = true
			stack = append(stack, direct[n]...)
		}
		all := make([]RelName, 0, len(seen))
		for n := range seen {
			all = append(all, n)
		}
		slices.SortFunc(all, relNameCmp)
		out[child] = all
	}
	return out
}

// ForeignDescendants returns the relations that have, among the
// relations inheriting from them directly or through other children, one
// the catalog holds no table for. Tables keeps every ordinary and
// partitioned table, so such a descendant is a foreign table (or a
// relation the snapshot could not read): the engine does not enforce its
// constraints, and a read of each relation returned here includes its
// rows. Nil when there is none.
func (c *Catalog) ForeignDescendants() map[RelName]bool {
	if len(c.Inherits) == 0 {
		return nil
	}
	known := make(map[RelName]bool, len(c.Tables))
	for i := range c.Tables {
		known[RelName{c.Tables[i].Schema, c.Tables[i].Name}] = true
	}
	var out map[RelName]bool
	var direct map[RelName][]RelName
	for _, in := range c.Inherits {
		if known[in.Child] {
			continue
		}
		if direct == nil {
			out, direct = map[RelName]bool{}, make(map[RelName][]RelName, len(c.Inherits))
			for _, e := range c.Inherits {
				direct[e.Child] = e.Parents
			}
		}
		stack := slices.Clone(in.Parents)
		for len(stack) > 0 {
			n := stack[len(stack)-1]
			stack = stack[:len(stack)-1]
			if out[n] {
				continue
			}
			out[n] = true
			stack = append(stack, direct[n]...)
		}
	}
	return out
}

// HasViewReads reports whether the catalog records what every view reads
// under the rules of the given version or later ones.
func (c *Catalog) HasViewReads(version int) bool {
	return c.ViewReads && c.ViewReadsRecord() >= version
}

// ViewReadsRecord returns the version of the record of what the views read:
// 0 without one, and 1 for one that states no version.
func (c *Catalog) ViewReadsRecord() int {
	if !c.ViewReads {
		return 0
	}
	return max(c.ViewReadsVersion, 1)
}

// SetViewReadsVersion states the version of the rules behind the record
// that SetViewReads made. Without views there is no record to state.
func (c *Catalog) SetViewReadsVersion(version int) {
	c.ViewReadsVersion = 0
	if c.ViewReads && version > 1 {
		c.ViewReadsVersion = version
	}
}

// SetViewReads records what the views read. direct maps a view's OID to
// the relations its body names; unknown holds the OIDs of views whose
// body could not be read. Reads becomes the closure through views (a
// name that is itself a view of this catalog contributes what that view
// reads, and stays listed), and a view reading an unknown view is
// unknown too. A table that is no view takes part when direct or unknown
// holds it. Other tables, and ViewReads without a view, are left untouched.
func (c *Catalog) SetViewReads(direct map[uint32][]RelName, unknown map[uint32]bool) {
	byName := map[RelName]*Table{}
	views := false
	for i := range c.Tables {
		t := &c.Tables[i]
		byName[RelName{t.Schema, t.Name}] = t
		views = views || t.IsView
	}
	reader := func(t *Table) bool { return t.IsView || direct[t.OID] != nil || unknown[t.OID] }
	if views {
		c.ViewReads = true
	}
	for i := range c.Tables {
		t := &c.Tables[i]
		if !reader(t) {
			continue
		}
		seen := map[RelName]bool{}
		visited := map[uint32]bool{t.OID: true}
		opaque := unknown[t.OID]
		stack := append([]RelName(nil), direct[t.OID]...)
		for len(stack) > 0 {
			n := stack[len(stack)-1]
			stack = stack[:len(stack)-1]
			if seen[n] {
				continue
			}
			seen[n] = true
			if v := byName[n]; v != nil && reader(v) && !visited[v.OID] {
				visited[v.OID] = true
				opaque = opaque || unknown[v.OID]
				stack = append(stack, direct[v.OID]...)
			}
		}
		t.Reads = t.Reads[:0]
		for n := range seen {
			t.Reads = append(t.Reads, n)
		}
		slices.SortFunc(t.Reads, func(a, b RelName) int {
			return cmp.Or(strings.Compare(a.Schema, b.Schema), strings.Compare(a.Name, b.Name))
		})
		if len(t.Reads) == 0 {
			t.Reads = nil
		}
		t.ReadsUnknown = opaque
	}
}
