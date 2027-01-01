package nullability

import (
	"cmp"
	"slices"
	"strings"

	"github.com/moznion/go-sqletch/internal/cache"
	"github.com/moznion/go-sqletch/internal/dialect"
)

// A LATERAL body can select a column of an outer relation, and PostgreSQL
// attributes the result to the table that relation reads. A null extension of
// the LATERAL item, or grouping sets in its body, then nulls a column of a
// table that the body does not mention. This file finds the outer relations a
// body's output comes from, so that those hazards reach them.

// level is one FROM clause as a LATERAL body in it sees it. env is the scope
// of the statement the clause belongs to; env.outer is the next level out.
type level struct {
	env     cteEnv
	rels    []dialect.RelRef
	derived []dialect.SubRel
}

// inside returns the scope of the body of derived[i]. A LATERAL body sees the
// relations before its own item. The item is found by RelRef.Derived, never by
// its alias, which can be missing or repeated: a later relation would then
// hide the one the body really reads.
func (l *level) inside(i int) cteEnv {
	env := l.env
	if l.derived[i].Lateral {
		before := *l
		if at := slices.IndexFunc(l.rels, func(rel dialect.RelRef) bool { return rel.Derived == i+1 }); at >= 0 {
			before.rels = l.rels[:at]
		}
		env.lateral, env.outer = true, &before
	}
	return env
}

// outerReads poisons the tables behind the outer columns that bodies return.
type outerReads struct {
	names   nameKeys
	present map[uint32]*presence
	seen    map[dialect.Tree]bool
}

func newOuterReads(names nameKeys, present map[uint32]*presence) *outerReads {
	return &outerReads{names: names, present: present, seen: map[dialect.Tree]bool{}}
}

// body follows the outer columns of t and of every derived table and CTE it
// reads. env is the scope around t.
func (o *outerReads) body(t dialect.Tree, env cteEnv) {
	if t == nil || env.outer == nil || o.seen[t] {
		return
	}
	o.seen[t] = true
	l := &level{env: o.names.scope(t, env), rels: t.Relations(), derived: t.DerivedRels()}
	o.selected(t, l)
	for i, d := range l.derived {
		o.body(d.Tree, l.inside(i))
	}
	for _, rel := range l.rels {
		o.ctes(rel, l.env)
	}
}

// ctes follows the CTEs a relation may denote, whatever their position in the
// WITH list (see cteEnv.named).
func (o *outerReads) ctes(rel dialect.RelRef, env cteEnv) {
	if rel.Schema != "" {
		return
	}
	for _, b := range env.named[o.names.relMay(rel.Table)] {
		o.body(b.def.Tree, b.bodyEnv)
	}
}

// selected follows the outer columns in t's own select list; l is t's FROM
// clause. A name belongs to the innermost level that has it. A level where
// that is not certain gives its candidates, and the search goes on. Guards
// need no check: a nested body has none, and outside it an extra candidate
// only costs an Option.
func (o *outerReads) selected(t dialect.Tree, l *level) {
	for _, it := range t.TargetItems() {
		for _, origin := range it.Origins {
			if !slices.ContainsFunc(origin.Casts, func(name string) bool { return !o.names.columnType(name) }) {
				o.follow(origin.Path, l)
			}
		}
	}
}

// follow poisons the tables behind path when it names an outer column.
func (o *outerReads) follow(path []string, l *level) {
	if slices.ContainsFunc(l.rels, func(rel dialect.RelRef) bool {
		_, must := o.supplies(rel, l, path)
		return must
	}) {
		return
	}
	found := false
	for out := l.env.outer; out != nil && !found; out = out.env.outer {
		for _, rel := range out.rels {
			may, must := o.supplies(rel, out, path)
			if may {
				o.poison(rel, out)
			}
			found = found || must
		}
	}
}

// poison marks every table that a column of rel may come from.
func (o *outerReads) poison(rel dialect.RelRef, l *level) {
	if rel.Table != "" {
		poison([]dialect.TableRef{{Name: rel.Table, Schema: rel.Schema}}, l.env, o.names, o.present)
		o.ctes(rel, l.env)
		return
	}
	if i := rel.Derived - 1; i >= 0 {
		body := l.derived[i].Tree
		poison(body.DeepTables(), l.env, o.names, o.present)
		o.body(body, l.inside(i))
	}
}

// columnType reports whether a column of the catalog has a type of this name. A
// call named after no such type is no cast that keeps a column's type: a source
// column is trusted only if the catalog has it.
func (k nameKeys) columnType(name string) bool {
	return slices.ContainsFunc(k.cat.Tables, func(t cache.Table) bool {
		return slices.ContainsFunc(t.Cols, func(c cache.Column) bool { return c.TypeName == name })
	})
}

// supplies reports whether path may, and whether it must, name a column of
// rel. A relation with names the facade does not list may have any name.
func (o *outerReads) supplies(rel dialect.RelRef, l *level, path []string) (may, must bool) {
	k := o.names
	switch len(path) {
	case 1:
		return o.exposes(rel, l, path[0])
	case 2:
		name := cmp.Or(rel.Alias, rel.Table)
		must = !rel.JoinAliasHidden && k.relMust(name) == k.relMust(path[0])
		return must || rel.Renamed || k.relMay(name) == k.relMay(path[0]), must
	default: // qualified by a schema, which the alias of a relation hides
		return k.relMay(rel.Table) == k.relMay(path[len(path)-2]), false
	}
}

// exposes is supplies for a bare name.
func (o *outerReads) exposes(rel dialect.RelRef, l *level, name string) (may, must bool) {
	k := o.names
	if rel.Renamed {
		return true, false
	}
	if rel.Table == "" {
		if rel.Derived == 0 {
			return true, false
		}
		return o.outputs(l.derived[rel.Derived-1].Tree, nil, name)
	}
	if len(k.later(l.env, rel)) > 0 { // WITH RECURSIVE makes it visible
		return true, false
	}
	if ctes, hidden := k.ctes(l.env, rel); len(ctes) > 0 {
		if !hidden || len(ctes) > 1 {
			return true, false
		}
		return o.outputs(ctes[0].def.Tree, ctes[0].def.Columns, name)
	}
	oneOf, tables := k.tables(rel.Schema, rel.Table)
	for _, t := range tables {
		if k.column(t, name) != nil {
			may, must = true, must || slices.Contains(oneOf, t)
		}
	}
	return may, must && (rel.Schema != "" || k.anySchema(rel.Table, name))
}

// anySchema reports whether the relation that table names without a schema has
// the column under every search_path. That path decides which one the server
// reads, not the preference of Catalog.Lookup. It starts with pg_catalog,
// whose relations the catalog lacks; all their names start with pg_.
func (k nameKeys) anySchema(table, column string) bool {
	return !strings.HasPrefix(table, "pg_") && !slices.ContainsFunc(k.cat.Tables, func(t cache.Table) bool {
		return k.relMay(t.Name) == k.relMay(table) && k.column(&t, column) == nil
	})
}

// outputs is exposes for the body t of a derived table or CTE; list is the
// column list after its name, which renames the first outputs. The body may
// have any name when it is a data-modifying CTE or a set operation, or when an
// item says none: the server names an expression and expands a star.
func (o *outerReads) outputs(t dialect.Tree, list []string, name string) (may, must bool) {
	k := o.names
	if slices.ContainsFunc(list, func(c string) bool { return k.col(c) == k.col(name) }) {
		return true, true
	}
	if t == nil {
		return true, false
	}
	items := t.TargetItems()
	may = len(items) == 0
	for i, it := range items {
		out := it.Name
		if out == "" && len(it.Column) > 0 {
			out = it.Column[len(it.Column)-1]
		}
		switch {
		case out == "" && len(list) > 0:
			return true, false // a star moves the outputs that list renames
		case out == "":
			may = true
		case i >= len(list) && k.col(out) == k.col(name):
			return true, true
		}
	}
	return may, false
}
