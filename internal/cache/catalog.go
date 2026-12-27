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
	// Inheritance is the version of the inheritance record
	// (Table.Parents) this snapshot carries: InheritanceVersion when the
	// engine was asked which tables inherit from which, also when the
	// answer was "none"; 0 when it was not asked. Only a dialect whose
	// tables can inherit (dialect.TableInheritance) sets it. On such a
	// dialect a catalog without it predates the record, and any two of
	// its tables may share rows (design 14 §17).
	Inheritance int     `json:"inheritance,omitempty"`
	Tables      []Table `json:"tables"`
}

// InheritanceVersion is the current version of the inheritance record.
const InheritanceVersion = 1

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
	// NULL (42P16). omitempty keeps every inheritance-free catalog
	// byte-identical.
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
	// what it reads must assume anything.
	Reads        []RelName `json:"reads,omitempty"`
	ReadsUnknown bool      `json:"reads_unknown,omitempty"`
	// Parents lists, for an inheritance child or a partition, every
	// table it inherits from, directly or through other children,
	// sorted by (schema, name). The child's rows are returned by a read
	// of each of them, so a policy on one must govern the other (design
	// 14 §17). omitempty: only a table that inherits carries it. Whether the
	// record was taken at all is Catalog.Inheritance.
	Parents []RelName `json:"parents,omitempty"`
	Cols    []Column  `json:"cols"`
}

type Column struct {
	Name       string `json:"name"`
	Att        int16  `json:"att"`
	TypeOID    uint32 `json:"type_oid"`
	TypeName   string `json:"type_name"`
	NotNull    bool   `json:"not_null"`
	HasDefault bool   `json:"has_default"`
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

// SetParents records the tables each child inherits from, and that the
// record was taken (Inheritance), also when no table inherits. direct
// maps a child's OID to its direct parents; Parents becomes the closure.
func (c *Catalog) SetParents(direct map[uint32][]RelName) {
	c.Inheritance = InheritanceVersion
	if len(direct) == 0 {
		return
	}
	byName := map[RelName]uint32{}
	for i := range c.Tables {
		byName[RelName{c.Tables[i].Schema, c.Tables[i].Name}] = c.Tables[i].OID
	}
	for i := range c.Tables {
		t := &c.Tables[i]
		seen := map[RelName]bool{}
		stack := append([]RelName(nil), direct[t.OID]...)
		for len(stack) > 0 {
			n := stack[len(stack)-1]
			stack = stack[:len(stack)-1]
			if seen[n] {
				continue
			}
			seen[n] = true
			if oid, ok := byName[n]; ok {
				stack = append(stack, direct[oid]...)
			}
		}
		t.Parents = nil
		for n := range seen {
			t.Parents = append(t.Parents, n)
		}
		slices.SortFunc(t.Parents, func(a, b RelName) int {
			return cmp.Or(strings.Compare(a.Schema, b.Schema), strings.Compare(a.Name, b.Name))
		})
	}
}

// SetViewReads records what the views read. direct maps a view's OID to
// the relations its body names; unknown holds the OIDs of views whose
// body could not be read. Reads becomes the closure through views (a
// name that is itself a view of this catalog contributes what that view
// reads, and stays listed), and a view reading an unknown view is
// unknown too. A catalog without views is left untouched.
func (c *Catalog) SetViewReads(direct map[uint32][]RelName, unknown map[uint32]bool) {
	byName := map[RelName]*Table{}
	views := false
	for i := range c.Tables {
		t := &c.Tables[i]
		byName[RelName{t.Schema, t.Name}] = t
		views = views || t.IsView
	}
	if !views {
		return
	}
	c.ViewReads = true
	for i := range c.Tables {
		t := &c.Tables[i]
		if !t.IsView {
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
			if v := byName[n]; v != nil && v.IsView && !visited[v.OID] {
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
