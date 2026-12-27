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
	orders    []*template.OrderBy
}

func newBlocks(q *template.QueryTemplate) *blocks {
	b := &blocks{}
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
	for i := range b.chooses {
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
		for ord := 1; ord < maxOrdinal(c); ord++ {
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
		for ord := 1; ord < maxOrdinal(c); ord++ {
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
				if err = add(unit{kind: unitCase, block: chooseIdx, ord: ord}, body); err != nil {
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
// A block whose every alternative binds the parameter cannot be left
// out, so each of its alternatives is tried with the part. Three or more
// such blocks are covered two at a time.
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

	s := selection{
		cases:  CaseSelection{},
		orders: make(OrderSelection, len(b.orders)),
	}
	parts, about := []string{"guards-none"}, []string{"the shape without optional fragments"}
	if u.kind == unitFragment {
		s.guards = u.guards
		n := guardsName(u.guards)
		parts, about = []string{"guards-" + n}, []string{"the shape with only the fragments that " + n + " enables"}
	}

	var unavoidable []int
	for i, c := range b.chooses {
		if u.kind == unitCase && u.block == i {
			s.cases[i] = u.ord
			n := b.caseName(i, u.ord)
			parts, about = append(parts, "case-"+c.Param+"-"+n), append(about, fmt.Sprintf("case %s of @choose(%s)", n, c.Param))
			continue
		}
		s.cases[i] = 0
		free := -1
		for ord := range maxOrdinal(c) {
			if !binds(unitCase, i, ord) {
				free = ord
				break
			}
		}
		if free >= 0 {
			s.cases[i] = free
		} else {
			unavoidable = append(unavoidable, i)
		}
	}
	for i, o := range b.orders {
		s.orders[i] = []uint8{} // the @default, or no clause
		switch {
		case u.kind == unitOrderKey && u.block == i:
			s.orders[i] = []uint8{uint8(u.ord) << 1}
			n := o.Keys[u.ord].Name
			parts, about = append(parts, "order-key-"+o.Param+"-"+n), append(about, fmt.Sprintf("key %s of @order-by(%s)", n, o.Param))
		case u.kind != unitOrderDefault && binds(unitOrderDefault, i, 0):
			for k := range o.Keys {
				if !binds(unitOrderKey, i, k) {
					s.orders[i] = []uint8{uint8(k) << 1}
					break
				}
			}
		}
	}
	s.name, s.about = strings.Join(parts, "-"), strings.Join(about, ", ")
	if len(unavoidable) == 0 {
		return []selection{s}
	}

	var out []selection
	for _, i := range unavoidable {
		for ord := range maxOrdinal(b.chooses[i]) {
			v := s
			v.cases = CaseSelection{}
			for block, o := range s.cases {
				v.cases[block] = o
			}
			v.cases[i] = ord
			n, param := b.caseName(i, ord), b.chooses[i].Param
			v.name += "-with-case-" + param + "-" + n
			v.about += fmt.Sprintf(", case %s of @choose(%s)", n, param)
			out = append(out, v)
		}
	}
	return out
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
