package nullability

import (
	"cmp"
	"slices"

	"github.com/moznion/go-sqletch/internal/ast"
	"github.com/moznion/go-sqletch/internal/dialect"
)

// Where the engine reports a column's source by names the query chose
// (dialect.NamedProvenance), the report alone does not say which column
// supplies the value: `SELECT DISTINCT r AS n FROM t` read through a
// derived table is reported as t.n. This file follows each result column's
// name through the derived tables and CTEs of the parse tree instead; a
// report that this does not confirm never makes a column non-null.

// output is one column a relation exposes. from holds the table columns
// that may supply its value, empty when none is known. star marks a name
// that only a star's expansion proves to exist: the catalog also lists
// columns a star omits (INVISIBLE).
type output struct {
	name string // nameKeys.col key, "" for an unnamed expression
	from []srcKey
	star bool
}

// outputs are the columns a relation exposes. complete: every name is
// known. ordered: cols are exactly the relation's columns, in order.
type outputs struct {
	cols              []output
	complete, ordered bool
}

// lookup finds the column name denotes. Where names are missing, any name
// may exist, with an unknown source.
func (o outputs) lookup(name string) (output, bool) {
	for _, c := range o.cols {
		if c.name == name {
			return c, true
		}
	}
	return output{name: name}, !o.complete
}

// source is one FROM relation; nested is false only for a base table.
type source struct {
	outputs
	name   string
	loc    int
	nested bool
}

// candidate is a column that a reference may read.
type candidate struct {
	output
	nested, guarded bool
}

// tracer computes outputs. A CTE's are computed once: following each
// reference anew is exponential for chained CTEs.
type tracer struct {
	names nameKeys
	ctes  map[*cteBinding]outputs
}

// namedSources reports, per result column, whether following names confirms
// the engine's report.
func namedSources(t dialect.Tree, maxR ast.Rendering, desc dialect.Desc, names nameKeys) []bool {
	tr := &tracer{names: names, ctes: map[*cteBinding]outputs{}}
	confirmed := make([]bool, len(desc.Columns))
	srcs := tr.sources(t, names.scope(t, cteEnv{}))
	if !slices.ContainsFunc(srcs, func(s source) bool { return s.nested }) {
		// A column of a base table is reported as itself.
		for i := range confirmed {
			confirmed[i] = true
		}
		return confirmed
	}
	items := t.TargetItems()
	slots, positional := tr.slots(items, srcs, maxR)
	positional = positional && len(slots) == len(desc.Columns)
	for i, col := range desc.Columns {
		var possible []slot
		if positional {
			possible = slots[i : i+1]
		} else {
			// Columns cannot be counted off (USING merges a star's columns,
			// or names are missing), so every item that may have this
			// column's name must confirm the report.
			possible = tr.slotsNamed(names.col(col.Name), items, srcs, maxR)
		}
		reported := srcKey{rel: col.SrcRel, att: col.SrcAtt}
		confirmed[i] = len(possible) > 0 &&
			!slices.ContainsFunc(possible, func(s slot) bool { return !s.confirms(reported) })
	}
	return confirmed
}

// slot is one column of the statement's select list.
type slot struct {
	name string
	from []candidate // empty for an expression
	bare bool        // written without a qualifier
}

// confirms reports whether the slot's value is non-null whenever reported
// is a NOT NULL column that nothing null-extends. A base table's column is
// reported as itself, so only nested candidates must trace to it. For a
// bare name several relations have, see merged.
func (s slot) confirms(reported srcKey) bool {
	traced := func(c candidate) bool { return slices.Contains(c.from, reported) }
	if s.bare && slices.ContainsFunc(s.from, func(c candidate) bool { return !c.star && !c.guarded && traced(c) }) {
		return true
	}
	return len(s.from) > 0 && !slices.ContainsFunc(s.from, func(c candidate) bool { return c.nested && !traced(c) })
}

// slots expands the select list. positional is false when a star's columns
// are not known one by one.
func (tr *tracer) slots(items []dialect.TargetItem, srcs []source, maxR ast.Rendering) (out []slot, positional bool) {
	positional = true
	for _, it := range items {
		if !it.Star {
			out = append(out, tr.itemSlot(it, srcs, maxR))
			continue
		}
		for _, s := range tr.qualified(srcs, it.Qualifier, tr.names.relMay) {
			positional = positional && s.ordered
			for _, c := range s.cols {
				out = append(out, slot{name: c.name, from: []candidate{{output: c, nested: s.nested}}})
			}
		}
	}
	return out, positional
}

// slotsNamed returns every slot that may have the name.
func (tr *tracer) slotsNamed(name string, items []dialect.TargetItem, srcs []source, maxR ast.Rendering) []slot {
	var out []slot
	for _, it := range items {
		if !it.Star {
			if s := tr.itemSlot(it, srcs, maxR); s.name == name {
				out = append(out, s)
			}
			continue
		}
		for _, s := range tr.qualified(srcs, it.Qualifier, tr.names.relMay) {
			if c, ok := s.lookup(name); ok {
				out = append(out, slot{name: name, from: []candidate{{output: c, nested: s.nested}}})
			}
		}
	}
	return out
}

func (tr *tracer) itemSlot(it dialect.TargetItem, srcs []source, maxR ast.Rendering) slot {
	return slot{name: tr.itemName(it), bare: len(it.Column) == 1,
		from: tr.candidates(it.Column, srcs, tr.names.relMay, maxR)}
}

func (tr *tracer) itemName(it dialect.TargetItem) string {
	name := it.Name
	if name == "" && len(it.Column) > 0 {
		name = it.Column[len(it.Column)-1]
	}
	return tr.names.col(name)
}

// qualified returns the relations a star or a column qualifier names, all
// of them for an empty one.
func (tr *tracer) qualified(srcs []source, qualifier string, key func(string) string) []source {
	if qualifier == "" {
		return srcs
	}
	var out []source
	for _, s := range srcs {
		if key(s.name) == key(qualifier) {
			out = append(out, s)
		}
	}
	return out
}

// candidates returns the columns a reference may read.
func (tr *tracer) candidates(path []string, srcs []source, key func(string) string, maxR ast.Rendering) []candidate {
	if len(path) == 0 {
		return nil
	}
	qualifier := ""
	if len(path) > 1 {
		qualifier = path[0]
	}
	name := tr.names.col(path[len(path)-1])
	var out []candidate
	for _, s := range tr.qualified(srcs, qualifier, key) {
		if c, ok := s.lookup(name); ok {
			// The MySQL facade does not locate derived tables.
			guarded := isGuarded(maxR, s.loc) || s.loc < 0 && len(maxR.Frags) > 0
			out = append(out, candidate{output: c, nested: s.nested, guarded: guarded})
		}
	}
	return out
}

// merged returns the sources of a name that several relations have. That is
// legal only for a column USING or NATURAL merges, whose value is the one
// of the join's preserved side, and in an inner join equals the other. So if
// any of the merged columns is NOT NULL and not null-extended, the value is
// non-null: a source of any of them is a source of the name. Names known
// from a star alone may not exist, so those must agree.
func merged(cands []candidate) []srcKey {
	var out []srcKey
	for _, c := range cands {
		for _, k := range c.from {
			certain := !c.star ||
				!slices.ContainsFunc(cands, func(o candidate) bool { return !slices.Contains(o.from, k) })
			if certain && !slices.Contains(out, k) {
				out = append(out, k)
			}
		}
	}
	return out
}

// sources lists the FROM relations of one statement level. env includes the
// level's own WITH list.
func (tr *tracer) sources(t dialect.Tree, env cteEnv) []source {
	derived := t.DerivedRels()
	var out []source
	for _, rel := range t.Relations() {
		s := source{name: cmp.Or(rel.Alias, rel.Table), loc: rel.Loc, nested: true}
		ctes, hidden := tr.names.ctes(env, rel)
		switch {
		case rel.Table == "":
			if i := slices.IndexFunc(derived, func(d dialect.SubRel) bool { return d.Alias == rel.Alias }); i >= 0 {
				s.outputs = tr.body(derived[i].Tree, derived[i].Columns, env)
			}
		case len(ctes) == 0:
			s.outputs, s.nested = tr.table(rel), false
		case hidden && len(ctes) == 1 && !tr.names.rebound(ctes[0], env):
			s.outputs = tr.cte(ctes[0])
		}
		out = append(out, s)
	}
	return out
}

func (tr *tracer) table(rel dialect.RelRef) outputs {
	tbl, may := tr.names.tables(rel.Schema, rel.Table)
	if tbl == nil {
		if len(may) != 1 {
			return outputs{}
		}
		tbl = may[0] // the only table the query can run against
	}
	out := outputs{complete: true, ordered: true}
	for _, c := range tbl.Cols {
		out.cols = append(out.cols, output{name: tr.names.col(c.Name), from: []srcKey{{rel: tbl.OID, att: c.Att}}})
	}
	return out
}

func (tr *tracer) cte(b *cteBinding) outputs {
	out, ok := tr.ctes[b]
	if !ok {
		out = tr.body(b.def.Tree, b.def.Columns, b.bodyEnv)
		tr.ctes[b] = out
	}
	return out
}

// body computes what a derived table or CTE body exposes under its column
// list. A set operation has its first branch's names; what the branches
// supply does not matter, because descend poisons their tables, like those
// of every other hazardous body.
func (tr *tracer) body(t dialect.Tree, list []string, env cteEnv) outputs {
	env = tr.names.scope(t, env)
	var out outputs
	if branches := t.SetOpBranches(); len(branches) > 0 {
		out = tr.body(branches[0], nil, env)
	} else {
		out = tr.selected(t, env)
	}
	if len(list) == 0 {
		return out
	}
	renamed := outputs{complete: true, ordered: true}
	for i, name := range list {
		c := output{name: tr.names.col(name)}
		if out.ordered && len(out.cols) == len(list) {
			c.from = out.cols[i].from
		}
		renamed.cols = append(renamed.cols, c)
	}
	return renamed
}

// selected computes the outputs of one SELECT. Names resolve in its own FROM
// only: a LATERAL body's outer columns have no source here.
func (tr *tracer) selected(t dialect.Tree, env cteEnv) outputs {
	srcs := tr.sources(t, env)
	out := outputs{complete: true, ordered: true}
	add := func(c output) {
		for i := range out.cols {
			if o := &out.cols[i]; c.name != "" && o.name == c.name {
				o.from = merged([]candidate{{output: *o}, {output: c}})
				out.ordered = false
				return
			}
		}
		out.cols = append(out.cols, c)
	}
	for _, it := range t.TargetItems() {
		if !it.Star {
			add(output{name: tr.itemName(it), from: merged(tr.candidates(it.Column, srcs, tr.names.relMust, ast.Rendering{}))})
			continue
		}
		from := tr.qualified(srcs, it.Qualifier, tr.names.relMust)
		if len(from) == 0 { // VALUES ROW(…)
			out.complete, out.ordered = false, false
		}
		for _, s := range from {
			out.complete, out.ordered = out.complete && s.complete, out.ordered && s.ordered
			for _, c := range s.cols {
				c.star = true
				add(c)
			}
		}
	}
	return out
}
