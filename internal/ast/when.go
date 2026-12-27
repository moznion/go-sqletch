package ast

import (
	"slices"

	"github.com/moznion/go-sqletch/internal/template"
)

// GuardsPossible reports whether some call produces guardMask (bit order
// = q.GuardAtoms). Presence atoms are independent, but a @when parameter
// always has exactly one value, which decides all of its atoms at once:
// with mode = 'a' and mode = 'b' at most one holds, and with f = true and
// f = false exactly one does.
func GuardsPossible(q *template.QueryTemplate, guardMask uint64) bool {
	for _, w := range whenParams(q) {
		var held []template.GuardAtom
		for i, g := range q.GuardAtoms {
			if g.IsValue() && g.Param == w.param && guardMask&(1<<uint(i)) != 0 {
				held = append(held, g)
			}
		}
		if !slices.ContainsFunc(w.outcomes, func(o []template.GuardAtom) bool { return slices.Equal(o, held) }) {
			return false
		}
	}
	return true
}

// whenParam is a @when parameter with the sets of atoms its values make
// true, each in q.GuardAtoms order.
type whenParam struct {
	param    string
	outcomes [][]template.GuardAtom
}

// whenParams lists q's @when parameters in the order they first occur.
// The outcomes of one parameter come from every value that no literal
// names (a boolean has none), then from each literal.
func whenParams(q *template.QueryTemplate) []whenParam {
	var out []whenParam
	for _, g := range q.GuardAtoms {
		if !g.IsValue() || slices.ContainsFunc(out, func(w whenParam) bool { return w.param == g.Param }) {
			continue
		}
		var atoms []template.GuardAtom
		for _, a := range q.GuardAtoms {
			if a.IsValue() && a.Param == g.Param {
				atoms = append(atoms, a)
			}
		}
		w := whenParam{param: g.Param}
		add := func(equals func(a template.GuardAtom) bool) {
			var held []template.GuardAtom
			for _, a := range atoms {
				if equals(a) == (a.Op == "=") {
					held = append(held, a)
				}
			}
			if !slices.ContainsFunc(w.outcomes, func(o []template.GuardAtom) bool { return slices.Equal(o, held) }) {
				w.outcomes = append(w.outcomes, held)
			}
		}
		if g.Kind == template.ValueBool {
			for _, v := range []string{"true", "false"} {
				add(func(a template.GuardAtom) bool { return a.Value == v })
			}
		} else {
			add(func(template.GuardAtom) bool { return false })
			for _, v := range atoms {
				add(func(a template.GuardAtom) bool { return a.Value == v.Value })
			}
		}
		out = append(out, w)
	}
	return out
}
