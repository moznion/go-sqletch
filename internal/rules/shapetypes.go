package rules

import (
	"slices"

	"github.com/moznion/go-sqletch/internal/ast"
	"github.com/moznion/go-sqletch/internal/diagnostics"
	"github.com/moznion/go-sqletch/internal/dialect"
	"github.com/moznion/go-sqletch/internal/template"
)

// ShapeTypes compares concrete shapes with the types the verification
// renderings pinned (design 04 §6). Generated code binds and scans with
// the pinned types in every shape, so a shape the server types
// differently fails at run time, or silently compares under another
// type.
type ShapeTypes struct {
	q        *template.QueryTemplate
	columns  []dialect.ColumnDesc
	params   map[string]dialect.TypeRef
	same     func(a, b dialect.TypeRef) bool
	reported map[string]bool
}

// NewShapeTypes pins the types of descs (descs[i] describes rs[i]).
// Both sides of a comparison must come from one connection: the OIDs of
// user-defined types change when the dev database is reset. same
// decides whether two types are interchangeable for generated code; nil
// means equal OIDs.
func NewShapeTypes(q *template.QueryTemplate, rs []ast.Rendering, descs []dialect.Desc,
	same func(a, b dialect.TypeRef) bool) *ShapeTypes {

	if same == nil {
		same = sameOID
	}
	s := &ShapeTypes{q: q, params: map[string]dialect.TypeRef{}, same: same, reported: map[string]bool{}}
	if len(descs) > 0 {
		s.columns = descs[0].Columns
	}
	pinned, _ := ResolveParamTypes(q, rs, descs)
	for _, p := range pinned {
		s.params[p.Name] = p.Type
	}
	return s
}

func sameOID(a, b dialect.TypeRef) bool { return a.OID == b.OID }

// Check reports how the description of one shape departs from the pinned
// types: SQLETCH210 for result columns, SQLETCH211 for parameters. about
// names the shape in messages ("shape g=1"). ok is false for every
// departing shape, but each column and parameter is reported only for the
// first one, since the others repeat it.
func (s *ShapeTypes) Check(about string, r ast.Rendering, desc dialect.Desc) (diags []diagnostics.Diagnostic, ok bool) {
	ok = true
	report := func(id string, d diagnostics.Diagnostic) {
		ok = false
		if !s.reported[id] {
			s.reported[id] = true
			diags = append(diags, d)
		}
	}

	if len(desc.Columns) != len(s.columns) {
		report("columns", diagnostics.Errorf(diagnostics.CodeColumnAgreement, s.q.HeaderSpan,
			"%s yields %d result columns; the maximal rendering yields %d (R2)",
			about, len(desc.Columns), len(s.columns)))
	} else {
		for i, got := range desc.Columns {
			want := s.columns[i]
			if got.Name == want.Name && s.same(got.Type, want.Type) {
				continue
			}
			report("column "+want.Name, diagnostics.Errorf(diagnostics.CodeColumnAgreement, s.q.HeaderSpan,
				"result column %d is %q %s in %s but %q %s in the maximal rendering; generated code scans the latter in every shape (R2)",
				i+1, got.Name, got.Type.Name, about, want.Name, want.Type.Name).
				WithHint("add an explicit cast to the column's expression so that no optional fragment decides its type"))
		}
	}

	for i, name := range r.ParamsSeq {
		if i >= len(desc.Params) {
			break
		}
		want, pinned := s.params[name]
		if !pinned || s.same(desc.Params[i], want) {
			continue
		}
		report("param "+name, diagnostics.Errorf(diagnostics.CodeParamAgreement, alwaysPresentSpan(s.q, name),
			"parameter %q is typed %s in %s but %s in the verified renderings; the server infers the type from the fragments that are present (premise P1)",
			":"+name, desc.Params[i].Name, about, want.Name).
			WithHint("%s", castHint(name, want)))
	}
	return diags, ok
}

func castHint(name string, t dialect.TypeRef) string {
	return "write the same explicit cast at every occurrence (e.g. :" + name + "::" + t.Name + ") to pin the type"
}

// alwaysPresentSpan points at the occurrence to cast: one that stays
// when the optional fragments are gone, since that is the one the
// server types differently.
func alwaysPresentSpan(q *template.QueryTemplate, name string) diagnostics.Span {
	if p := q.Params[name]; p != nil {
		i := slices.IndexFunc(p.Occurrences, func(o template.Occurrence) bool {
			return len(o.Guards) == 0 && !o.InChooseCase
		})
		if i >= 0 {
			return p.Occurrences[i].Span
		}
	}
	return paramSpan(q, name)
}
