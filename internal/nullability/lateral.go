package nullability

import (
	"cmp"
	"slices"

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

// inside returns the scope of a derived table's body. A LATERAL body sees the
// relations before it. Aliases can repeat where a join alias hides one, so the
// last relation of the name is taken, which leaves out none.
func (l *level) inside(d dialect.SubRel) cteEnv {
	env := l.env
	if d.Lateral {
		before := *l
		for i, rel := range slices.Backward(l.rels) {
			if rel.Table == "" && rel.Alias == d.Alias {
				before.rels = l.rels[:i]
				break
			}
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
	for _, d := range l.derived {
		o.body(d.Tree, l.inside(d))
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
		if len(it.Origin) == 0 || slices.ContainsFunc(l.rels, func(rel dialect.RelRef) bool {
			_, must := o.supplies(rel, l, it.Origin)
			return must
		}) {
			continue
		}
		found := false
		for out := l.env.outer; out != nil && !found; out = out.env.outer {
			for _, rel := range out.rels {
				may, must := o.supplies(rel, out, it.Origin)
				if may {
					o.poison(rel, out)
				}
				found = found || must
			}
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
	for _, d := range l.derived {
		if d.Alias == rel.Alias {
			poison(d.Tree.DeepTables(), l.env, o.names, o.present)
			o.body(d.Tree, l.inside(d))
		}
	}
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
		named := false
		for _, d := range l.derived { // all of that alias: see inside
			if d.Alias == rel.Alias {
				if !o.lists(d.Tree, name) {
					return true, false
				}
				named = true
			}
		}
		return true, named
	}
	if ctes, hidden := k.ctes(l.env, rel); len(ctes) > 0 {
		return true, hidden && len(ctes) == 1 && len(ctes[0].def.Columns) == 0 && o.lists(ctes[0].def.Tree, name)
	}
	certain, tables := k.tables(rel.Schema, rel.Table)
	for _, t := range tables {
		if k.column(t, name) != nil {
			may, must = true, must || t == certain
		}
	}
	return may, must
}

// lists reports whether t's select list names an output column name.
func (o *outerReads) lists(t dialect.Tree, name string) bool {
	if t == nil {
		return false
	}
	return slices.ContainsFunc(t.TargetItems(), func(it dialect.TargetItem) bool {
		out := it.Name
		if out == "" && len(it.Column) > 0 {
			out = it.Column[len(it.Column)-1]
		}
		return o.names.col(out) == o.names.col(name)
	})
}
