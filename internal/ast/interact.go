package ast

import (
	"fmt"
	"slices"
	"strings"

	"github.com/moznion/go-sqletch/internal/dialect"
	"github.com/moznion/go-sqletch/internal/template"
)

// selection is one shape to render in addition to the maximal query and
// its single substitutions: which fragments are active, and what every
// @choose and @order-by block emits. @filter-tree stays maximal: its
// parameters occur nowhere else (R9).
type selection struct {
	guards []template.GuardAtom // atoms that hold; meaningless when allOn
	allOn  bool                 // every fragment is active
	cases  CaseSelection
	orders OrderSelection
	name   string // Rendering.Shape
	about  string // Rendering.About
}

func (s selection) active(v *template.IfPresent) bool {
	if s.allOn {
		return true
	}
	for _, g := range v.Guards {
		if !slices.Contains(s.guards, g) {
			return false
		}
	}
	return true
}

// interactions lists the shapes that single substitutions into the
// maximal query do not stand for, because two parts of a query decide
// something together:
//
//   - Alternatives of two blocks. A projection case may use a column
//     that only one GROUP BY case groups by; ORDER BY depends on GROUP BY
//     and on a DISTINCT projection the same way. Every pair of
//     alternatives is rendered once, with all fragments active.
//   - A parameter with several occurrences (servers that infer types,
//     i.e. numbered placeholders). PostgreSQL gives a parameter the type
//     that its first deciding occurrence asks for, so its type can depend
//     on which of them are present. sharedParamShapes covers those.
//
// It stops after limit selections; limit <= 0 means no limit.
func interactions(profile dialect.LexerProfile, q *template.QueryTemplate, limit int) ([]selection, error) {
	b := newBlocks(q)
	seen := map[string]bool{}
	var out []selection
	add := func(s selection) bool {
		if k := b.key(s); !seen[k] {
			seen[k] = true
			out = append(out, s)
		}
		return limit <= 0 || len(out) <= limit
	}

	// The maximal query and its single substitutions are rendered anyway.
	for _, s := range b.single() {
		seen[b.key(s)] = true
	}
	if !b.pairs(add) {
		return out, nil
	}
	if dialect.StyleOf(profile) == dialect.PlaceholderDollar {
		units, err := presenceUnits(profile, q)
		if err != nil {
			return nil, err
		}
		b.sharedParamShapes(units, add)
	}
	return out, nil
}

// blocks indexes a query's constructs in template order, the order the
// selection types count in.
type blocks struct {
	fragments []*template.IfPresent
	chooses   []*template.Choose
	leaders   []int // of chooses; only a leader has a choice of its own
	orders    []*template.OrderBy
	whens     []whenParam
}

func newBlocks(q *template.QueryTemplate) *blocks {
	b := &blocks{whens: whenParams(q), leaders: template.ChooseLeaders(q)}
	for _, it := range q.Items {
		switch v := it.(type) {
		case *template.IfPresent:
			b.fragments = append(b.fragments, v)
		case *template.Choose:
			b.chooses = append(b.chooses, v)
		case *template.OrderBy:
			b.orders = append(b.orders, v)
		}
	}
	return b
}

// key identifies what a selection emits, so that two routes to one shape
// render it once.
func (b *blocks) key(s selection) string {
	var k strings.Builder
	for _, f := range b.fragments {
		fmt.Fprintf(&k, "%t,", s.active(f))
	}
	for _, i := range b.leaders {
		fmt.Fprintf(&k, "c%d,", s.cases[i])
	}
	for i := range b.orders {
		switch {
		case i >= len(s.orders) || s.orders[i] == nil:
			k.WriteString("o*,")
		default:
			fmt.Fprintf(&k, "o%v,", s.orders[i])
		}
	}
	return k.String()
}

// single lists the maximal query and the substitutions of one block.
func (b *blocks) single() []selection {
	out := []selection{{allOn: true}}
	for i, c := range b.chooses {
		for ord := 1; ord < maxOrdinal(c) && b.leaders[i] == i; ord++ {
			out = append(out, selection{allOn: true, cases: CaseSelection{i: ord}})
		}
	}
	for i, o := range b.orders {
		if o.Default != nil {
			orders := make(OrderSelection, len(b.orders))
			orders[i] = []uint8{}
			out = append(out, selection{allOn: true, orders: orders})
		}
	}
	return out
}

func (b *blocks) caseName(block, ord int) string {
	c := b.chooses[block]
	if ord < len(c.Cases) {
		return c.Cases[ord].Name
	}
	return "default"
}

// pairs adds every combination of one non-maximal alternative from each
// of two blocks. It reports false when add asked it to stop.
func (b *blocks) pairs(add func(selection) bool) bool {
	type alternative struct {
		block, ord  int // ord < 0: the @default of @order-by block
		name, about string
	}
	var perBlock [][]alternative
	for i, c := range b.chooses {
		var alts []alternative
		for ord := 1; ord < maxOrdinal(c) && b.leaders[i] == i; ord++ {
			n := b.caseName(i, ord)
			alts = append(alts, alternative{i, ord, "case-" + c.Param + "-" + n,
				fmt.Sprintf("case %s of @choose(%s)", n, c.Param)})
		}
		perBlock = append(perBlock, alts)
	}
	for i, o := range b.orders {
		if o.Default != nil {
			perBlock = append(perBlock, []alternative{{i, -1, "order-default-" + o.Param,
				fmt.Sprintf("the @default of @order-by(%s)", o.Param)}})
		}
	}
	for i, first := range perBlock {
		for _, second := range perBlock[i+1:] {
			for _, x := range first {
				for _, y := range second {
					s := selection{allOn: true, cases: CaseSelection{},
						name:  x.name + "-with-" + y.name,
						about: "the shape combining " + x.about + " and " + y.about}
					for _, a := range []alternative{x, y} {
						if a.ord >= 0 {
							s.cases[a.block] = a.ord
							continue
						}
						s.orders = make(OrderSelection, len(b.orders))
						s.orders[a.block] = []uint8{}
					}
					if !add(s) {
						return false
					}
				}
			}
		}
	}
	return true
}

type unitKind int

const (
	unitSkeleton unitKind = iota
	unitFragment
	unitCase
	unitOrderKey
	unitOrderDefault
)

// unit is one part of a query that is present or absent as a whole.
type unit struct {
	kind       unitKind
	guards     []template.GuardAtom // unitFragment
	block, ord int                  // ord: case ordinal or key index
	params     []string
}

// presence identifies when the unit is present; units with one presence
// always appear together.
func (u unit) presence() string {
	if u.kind == unitFragment {
		return "f:" + guardsName(u.guards)
	}
	return fmt.Sprintf("%d:%d:%d", u.kind, u.block, u.ord)
}

// presenceUnits lists the parts of q with the parameters each binds. The
// parameters come from the emission itself, so they are the ones a
// rendering binds.
func presenceUnits(profile dialect.LexerProfile, q *template.QueryTemplate) ([]unit, error) {
	var units []unit
	add := func(u unit, text string) error {
		r := &renderer{profile: profile, paramNum: map[string]int{}}
		if err := r.emitVerbatim(text, 0); err != nil {
			return err
		}
		u.params = append(u.params, r.paramSeq...)
		units = append(units, u)
		return nil
	}
	chooseIdx, orderIdx := 0, 0
	leaders := template.ChooseLeaders(q)
	for _, it := range q.Items {
		var err error
		switch v := it.(type) {
		case *template.Skeleton:
			err = add(unit{kind: unitSkeleton}, v.Text)
		case *template.InExpr:
			err = add(unit{kind: unitSkeleton, params: []string{v.Param}}, "")
		case *template.IfPresent:
			err = add(unit{kind: unitFragment, guards: v.Guards}, v.Body)
		case *template.Choose:
			for ord := range maxOrdinal(v) {
				body, _ := caseBody(v, ord)
				if err = add(unit{kind: unitCase, block: leaders[chooseIdx], ord: ord}, body); err != nil {
					break
				}
			}
			chooseIdx++
		case *template.OrderBy:
			for i, k := range v.Keys {
				if err = add(unit{kind: unitOrderKey, block: orderIdx, ord: i}, k.Body); err != nil {
					break
				}
			}
			if err == nil && v.Default != nil {
				err = add(unit{kind: unitOrderDefault, block: orderIdx}, v.Default.Body)
			}
			orderIdx++
		}
		if err != nil {
			return nil, err
		}
	}
	return units, nil
}

// sharedParamShapes adds, for every parameter bound by parts of the
// query that are not always present together, one shape per part: that
// part, whatever must accompany it, and as few other occurrences of the
// parameter as possible.
//
// These stand for all shapes. The type is decided by the first
// occurrence, in the order the server analyzes the query, that asks for
// one. Whatever shape is taken, the part holding that occurrence has its
// own shape here, which contains nothing that the taken shape lacks, so
// the same occurrence is first there too. If all these shapes give the
// parameter one type, every shape does.
//
// Where every alternative of a @choose block binds the parameter, each is
// tried with the part, and likewise for the values of a @when parameter:
// with f = true and f = false one of the two fragments is always there.
// Several such choices are varied one at a time. An @order-by block whose
// every key and @default bind the parameter is tried with the @default
// only.
func (b *blocks) sharedParamShapes(units []unit, add func(selection) bool) {
	var params []string
	binding := map[string][]unit{}
	for _, u := range units {
		for _, p := range u.params {
			if len(binding[p]) == 0 {
				params = append(params, p)
			}
			known := slices.ContainsFunc(binding[p], func(o unit) bool { return o.presence() == u.presence() })
			if !known {
				binding[p] = append(binding[p], u)
			}
		}
	}
	for _, p := range params {
		if len(binding[p]) < 2 {
			continue
		}
		for _, u := range binding[p] {
			for _, s := range b.shapesWith(u, binding[p]) {
				if !add(s) {
					return
				}
			}
		}
	}
}

// shapesWith returns the shapes that contain u and otherwise avoid the
// units in binding.
func (b *blocks) shapesWith(u unit, binding []unit) []selection {
	binds := func(kind unitKind, block, ord int) bool {
		return slices.ContainsFunc(binding, func(o unit) bool {
			return o.kind == kind && o.block == block && o.ord == ord
		})
	}

	// One entry per choice a shape has to make. One alternative is enough
	// if it avoids the parameter; several mean that none does.
	var varied [][]func(*selection)
	s := selection{
		guards: slices.Clone(u.guards),
		cases:  CaseSelection{},
		orders: make(OrderSelection, len(b.orders)),
	}

	// A @when parameter has a value in every shape, so some of its
	// fragments may be unavoidable too.
	for _, w := range b.whens {
		outcomes := b.whenAlternatives(w, u, binding)
		if len(outcomes) == 1 {
			s.guards = appendAtoms(s.guards, outcomes[0])
			continue
		}
		var alts []func(*selection)
		for _, held := range outcomes {
			alts = append(alts, func(v *selection) { v.guards = appendAtoms(v.guards, held) })
		}
		varied = append(varied, alts)
	}
	for i, c := range b.chooses {
		if b.leaders[i] != i {
			continue
		}
		var alts []func(*selection)
		for ord := range maxOrdinal(c) {
			pick := func(v *selection) { v.cases[i] = ord }
			if u.kind == unitCase && u.block == i {
				if u.ord == ord {
					alts = []func(*selection){pick}
				}
				continue
			}
			if !binds(unitCase, i, ord) {
				alts = []func(*selection){pick}
				break
			}
			alts = append(alts, pick)
		}
		varied = append(varied, alts)
	}
	for i, o := range b.orders {
		s.orders[i] = []uint8{} // the @default, or no clause
		switch {
		case u.kind == unitOrderKey && u.block == i:
			s.orders[i] = []uint8{uint8(u.ord) << 1}
		case u.kind != unitOrderDefault && binds(unitOrderDefault, i, 0):
			for k := range o.Keys {
				if !binds(unitOrderKey, i, k) {
					s.orders[i] = []uint8{uint8(k) << 1}
					break
				}
			}
		}
	}

	// Every choice at its first alternative, then each of the others in
	// turn.
	build := func(choice, alternative int) selection {
		v := s
		v.guards, v.cases = slices.Clone(s.guards), CaseSelection{}
		for i, alts := range varied {
			if i == choice {
				alts[alternative](&v)
			} else {
				alts[0](&v)
			}
		}
		b.describe(&v, binding)
		return v
	}
	out := []selection{build(-1, 0)}
	for i, alts := range varied {
		for j := 1; j < len(alts); j++ {
			out = append(out, build(i, j))
		}
	}
	return out
}

// whenAlternatives returns the sets of atoms of w that can hold together
// with u, leaving out those that activate more fragments of binding than
// another one does.
func (b *blocks) whenAlternatives(w whenParam, u unit, binding []unit) [][]template.GuardAtom {
	extra := func(held []template.GuardAtom) (atoms []template.GuardAtom) {
		for _, a := range held {
			if !slices.Contains(u.guards, a) && slices.ContainsFunc(binding, func(o unit) bool { return slices.Contains(o.guards, a) }) {
				atoms = append(atoms, a)
			}
		}
		return atoms
	}
	contains := func(all, some []template.GuardAtom) bool {
		return !slices.ContainsFunc(some, func(a template.GuardAtom) bool { return !slices.Contains(all, a) })
	}
	var out [][]template.GuardAtom
	for _, held := range w.outcomes {
		if slices.ContainsFunc(u.guards, func(a template.GuardAtom) bool {
			return a.IsValue() && a.Param == w.param && !slices.Contains(held, a)
		}) {
			continue
		}
		if slices.ContainsFunc(out, func(o []template.GuardAtom) bool { return contains(extra(held), extra(o)) }) {
			continue
		}
		out = slices.DeleteFunc(out, func(o []template.GuardAtom) bool { return contains(extra(o), extra(held)) })
		out = append(out, held)
	}
	return out
}

func appendAtoms(to, atoms []template.GuardAtom) []template.GuardAtom {
	for _, a := range atoms {
		if !slices.Contains(to, a) {
			to = append(to, a)
		}
	}
	return to
}

// describe names s by the conditions that hold and by what the blocks
// that bind the parameter emit. The other blocks are at their first case
// or @default, so two shapes never get the same name.
func (b *blocks) describe(s *selection, binding []unit) {
	involved := func(block int, kinds ...unitKind) bool {
		return slices.ContainsFunc(binding, func(o unit) bool { return o.block == block && slices.Contains(kinds, o.kind) })
	}
	parts, about := []string{"guards-none"}, []string{"the shape without optional fragments"}
	if len(s.guards) > 0 {
		n := guardsName(s.guards)
		parts, about = []string{"guards-" + n}, []string{"the shape with only the fragments that " + n + " enables"}
	}
	for i, c := range b.chooses {
		if b.leaders[i] == i && involved(i, unitCase) {
			n := b.caseName(i, s.cases[i])
			parts, about = append(parts, "case-"+c.Param+"-"+n), append(about, fmt.Sprintf("case %s of @choose(%s)", n, c.Param))
		}
	}
	for i, o := range b.orders {
		if !involved(i, unitOrderKey, unitOrderDefault) {
			continue
		}
		if len(s.orders[i]) > 0 {
			n := o.Keys[s.orders[i][0]>>1].Name
			parts, about = append(parts, "order-key-"+o.Param+"-"+n), append(about, fmt.Sprintf("key %s of @order-by(%s)", n, o.Param))
		} else if o.Default != nil {
			parts, about = append(parts, "order-default-"+o.Param), append(about, fmt.Sprintf("the @default of @order-by(%s)", o.Param))
		}
	}
	s.name, s.about = strings.Join(parts, "-"), strings.Join(about, ", ")
}

// guardsName spells a guard set for shape names: the parameter names,
// plus the comparison for @when atoms. Shape names end up in file names,
// so a literal's other bytes become '_'.
func guardsName(guards []template.GuardAtom) string {
	names := make([]string, len(guards))
	for i, g := range guards {
		names[i] = g.Param
		if !g.IsValue() {
			continue
		}
		op := "is"
		if g.Op != "=" {
			op = "not"
		}
		names[i] += "-" + op + "-" + strings.Map(func(r rune) rune {
			if r == '-' || r == '_' || r >= '0' && r <= '9' || r >= 'A' && r <= 'Z' || r >= 'a' && r <= 'z' {
				return r
			}
			return '_'
		}, g.Value)
	}
	slices.Sort(names)
	return strings.Join(names, "-")
}
