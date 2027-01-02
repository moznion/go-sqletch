package rules

import (
	"fmt"
	"math"
	"slices"
	"strconv"

	"github.com/moznion/go-sqletch/internal/ast"
	"github.com/moznion/go-sqletch/internal/diagnostics"
	"github.com/moznion/go-sqletch/internal/dialect"
	"github.com/moznion/go-sqletch/internal/template"
)

// ParamType is one template parameter's pinned type (premise P1),
// ordered like q.ParamOrder.
type ParamType struct {
	Name string
	Type dialect.TypeRef
}

// CheckTypeAgreement verifies the cross-rendering obligations of
// design 04 §5: every rendering agrees with the maximal one on result
// columns (SQLETCH210) and every template parameter has a single type
// across all renderings that bind it (SQLETCH211). descs[i] must
// correspond to rs[i]. The @when literal agreement, which also holds
// where no oracle types parameters, is CheckWhenLiterals.
func CheckTypeAgreement(q *template.QueryTemplate, rs []ast.Rendering,
	descs []dialect.Desc) []diagnostics.Diagnostic {

	if len(rs) == 0 || len(rs) != len(descs) {
		return nil
	}
	n := substitutions(rs)
	diags := substitutionColumns(q, rs, descs)

	_, paramDiags := ResolveParamTypes(q, rs, descs)
	diags = append(diags, paramDiags...)

	shapes := NewShapeTypes(q, rs, descs, nil)
	for i := n; i < len(rs) && len(diags) == 0; i++ {
		d, _ := shapes.Check(rs[i].About, rs[i], descs[i])
		diags = append(diags, d...)
	}

	return diags
}

// CheckColumnAgreement is the result-column half of CheckTypeAgreement,
// for the dialects whose parameter types come from annotations (R2). The
// caller fills the columns without a declared type from their
// annotations first; a column that is still untyped is not compared.
func CheckColumnAgreement(q *template.QueryTemplate, rs []ast.Rendering,
	descs []dialect.Desc) []diagnostics.Diagnostic {

	if len(rs) == 0 || len(rs) != len(descs) {
		return nil
	}
	diags := substitutionColumns(q, rs, descs)
	shapes := NewShapeTypes(q, nil, descs, func(a, b dialect.TypeRef) bool {
		return a.OID == b.OID || a.OID == 0 || b.OID == 0
	})
	for i := substitutions(rs); i < len(rs) && len(diags) == 0; i++ {
		diags, _ = shapes.Check(rs[i].About, rs[i], descs[i])
	}
	return diags
}

// substitutionColumns verifies that each substitution rendering has the
// result columns of the maximal one, in number, order, name and type.
func substitutionColumns(q *template.QueryTemplate, rs []ast.Rendering,
	descs []dialect.Desc) []diagnostics.Diagnostic {

	var diags []diagnostics.Diagnostic
	if len(rs) == 0 || len(rs) != len(descs) {
		return nil
	}
	base := descs[0]
	n := substitutions(rs)

	for i := 1; i < n; i++ {
		d := descs[i]
		if len(d.Columns) != len(base.Columns) {
			diags = append(diags, diagnostics.Errorf(diagnostics.CodeColumnAgreement,
				caseSpan(q, rs[i]),
				"this @choose case yields %d result columns; the maximal rendering yields %d (R2)",
				len(d.Columns), len(base.Columns)))
			continue
		}
		for c := range d.Columns {
			if d.Columns[c].Type.OID == 0 || base.Columns[c].Type.OID == 0 {
				continue // untyped: the missing annotation is reported
			}
			if d.Columns[c].Name != base.Columns[c].Name || d.Columns[c].Type.OID != base.Columns[c].Type.OID {
				diags = append(diags, diagnostics.Errorf(diagnostics.CodeColumnAgreement,
					caseSpan(q, rs[i]),
					"result column %d is %q %s here but %q %s in the maximal rendering; all cases must agree (R2)",
					c+1, d.Columns[c].Name, d.Columns[c].Type.Name,
					base.Columns[c].Name, base.Columns[c].Type.Name))
			}
		}
	}

	return diags
}

// CheckWhenLiterals verifies the @when agreement of the spec: a
// parameter compared in @when takes its Go type from its SQL type when
// it has one, and the generated guard compares that field with the
// literal, so the literal's kind must agree with the Go type
// (SQLETCH211). types holds every parameter with a resolved SQL type:
// the oracle's on Tier 1, and the `-- @param` annotations on both
// tiers, which type a parameter even when it never binds in SQL. A
// parameter absent from it (not bound, not annotated) is typed by its
// literal. tm is the TypeMap code generation resolves parameter types
// through, so the check cannot disagree with the emitted field type.
// expandIn says the dialect expands @in lists, where an @in parameter
// is a slice of its annotated element type.
func CheckWhenLiterals(q *template.QueryTemplate, tm dialect.TypeMap,
	types map[string]dialect.TypeRef, expandIn bool) []diagnostics.Diagnostic {

	var diags []diagnostics.Diagnostic
	for _, g := range q.GuardAtoms {
		if !g.IsValue() {
			continue
		}
		tr, bound := types[g.Param]
		if !bound {
			continue
		}
		goType := ""
		if ref, ok := tm.GoType(tr.OID); ok {
			goType = ref.Name
			if expandIn && inListParam(q, g.Param) {
				goType = "[]" + goType
			}
		}
		if WhenLiteralAgrees(goType, g) {
			continue
		}
		diags = append(diags, whenLiteralDiag(q, g, tr, goType))
	}
	return diags
}

// WhenLiteralAgrees reports whether the generated guard
// `arg.<Param> == <literal>` compiles when the parameter's field has Go
// type goType: a string literal needs a string, a boolean literal a
// bool, and an integer literal a numeric type that can represent the
// value (an out-of-range constant is a compile error too). The empty
// goType — a SQL type without a TypeMap entry — agrees with nothing.
func WhenLiteralAgrees(goType string, g template.GuardAtom) bool {
	switch g.Kind {
	case template.ValueString:
		return goType == "string"
	case template.ValueBool:
		return goType == "bool"
	case template.ValueInt:
		limit, numeric := goIntLimits[goType]
		if !numeric {
			return false
		}
		// The scanner admits only non-negative decimal runs that fit
		// int64 (SQLETCH014), so one unsigned comparison decides.
		v, err := strconv.ParseUint(g.Value, 10, 64)
		return err == nil && v <= limit
	}
	return false
}

// goIntLimits maps each Go numeric type a TypeMap can return to the
// largest non-negative integer constant it accepts. A float takes any
// int64 constant (rounded, never overflowing).
var goIntLimits = map[string]uint64{
	"int8": math.MaxInt8, "int16": math.MaxInt16, "int32": math.MaxInt32, "int64": math.MaxInt64,
	"uint8": math.MaxUint8, "uint16": math.MaxUint16, "uint32": math.MaxUint32, "uint64": math.MaxUint64,
	"float32": math.MaxUint64, "float64": math.MaxUint64,
}

func whenLiteralDiag(q *template.QueryTemplate, g template.GuardAtom, tr dialect.TypeRef, goType string) diagnostics.Diagnostic {
	const rule = "the generated guard compares the parameter's Go value with the literal, so the two must agree (premise P1)"
	// The way out that needs no literal of the parameter's type. A
	// parameter that binds in SQL keeps its bind and hands the condition
	// to another parameter; one that is only annotated has no bind to
	// keep, and without the annotation the literal types it.
	span := paramSpan(q, g.Param)
	source := "SQL type " + tr.Name
	other := fmt.Sprintf("compare a separate control parameter in @when and keep %s for the SQL", ":"+g.Param)
	if p := q.Params[g.Param]; p == nil || len(p.Occurrences) == 0 {
		if hint, annotated := q.TypeHints[g.Param]; annotated {
			span = hint.Span
			source = "annotated " + tr.Name
			other = fmt.Sprintf("remove the `-- @param %s` annotation (a parameter that does not bind in SQL is then typed by the literal)", g.Param)
		}
	}
	_, numeric := goIntLimits[goType]
	switch {
	case goType == "":
		return diagnostics.Errorf(diagnostics.CodeParamAgreement, span,
			"@when compares %q (%s) against %s, but only string, integer and boolean parameters can be compared; %s",
			g.Param, source, literalPhrase(g.Kind), rule).WithHint("%s", other)
	case numeric && g.Kind == template.ValueInt:
		return diagnostics.Errorf(diagnostics.CodeParamAgreement, span,
			"@when compares %q (%s, Go %s) against %s, which does not fit %s; %s",
			g.Param, source, goType, g.Value, goType, rule).
			WithHint("use a literal %s can hold (at most %d), or %s", goType, goIntLimits[goType], other)
	}
	d := diagnostics.Errorf(diagnostics.CodeParamAgreement, span,
		"@when compares %q (%s, Go %s) against %s; %s",
		g.Param, source, goType, literalPhrase(g.Kind), rule)
	switch {
	case goType == "string":
		return d.WithHint("write a string literal (`@when(%s %s '…')`), or %s", g.Param, g.Op, other)
	case goType == "bool":
		return d.WithHint("write a boolean literal (`@when(%s %s true)`), or %s", g.Param, g.Op, other)
	case numeric:
		return d.WithHint("write an integer literal (`@when(%s %s 1)`), or %s", g.Param, g.Op, other)
	}
	return d.WithHint("a %s parameter cannot be compared in @when; %s", goType, other)
}

// literalPhrase names a literal kind with its article.
func literalPhrase(k template.ValueKind) string {
	if k == template.ValueInt {
		return "an integer literal"
	}
	return "a " + kindName(k) + " literal"
}

// inListParam reports whether name is the list parameter of an @in.
func inListParam(q *template.QueryTemplate, name string) bool {
	for _, it := range q.Items {
		if in, ok := it.(*template.InExpr); ok && in.Param == name {
			return true
		}
	}
	return false
}

func kindName(k template.ValueKind) string {
	switch k {
	case template.ValueString:
		return "string"
	case template.ValueInt:
		return "integer"
	case template.ValueBool:
		return "boolean"
	}
	return "unknown"
}

// ResolveParamTypes unifies each template parameter's type across all
// renderings (they must agree — SQLETCH211) and returns the pinned
// types in q.ParamOrder. Interaction renderings bind no parameter the
// others lack, so they never decide a type; CheckTypeAgreement compares
// them with the result.
func ResolveParamTypes(q *template.QueryTemplate, rs []ast.Rendering,
	descs []dialect.Desc) ([]ParamType, []diagnostics.Diagnostic) {

	var diags []diagnostics.Diagnostic
	types := map[string]dialect.TypeRef{}
	for i, r := range rs[:substitutions(rs)] {
		if i >= len(descs) {
			break
		}
		for pos, name := range r.ParamsSeq {
			if pos >= len(descs[i].Params) {
				continue
			}
			tr := descs[i].Params[pos]
			prev, seen := types[name]
			if !seen {
				types[name] = tr
				continue
			}
			if prev.OID != tr.OID {
				d := diagnostics.Errorf(diagnostics.CodeParamAgreement,
					alwaysPresentSpan(q, name),
					"parameter %q is typed %s in one place and %s in another; all its uses must agree, in every rendering (premise P1)",
					":"+name, prev.Name, tr.Name).
					WithHint("%s", castHint(name, prev))
				if !slices.Contains(diags, d) { // another rendering's finding
					diags = append(diags, d)
				}
				break
			}
		}
	}

	var out []ParamType
	for _, name := range q.ParamOrder {
		if tr, ok := types[name]; ok {
			out = append(out, ParamType{Name: name, Type: tr})
		}
	}
	return out, diags
}

// substitutions returns how many of rs are the maximal query and its
// single substitutions; the interactions follow them.
func substitutions(rs []ast.Rendering) int {
	if i := slices.IndexFunc(rs, func(r ast.Rendering) bool { return r.Kind == ast.RenderInteraction }); i >= 0 {
		return i
	}
	return len(rs)
}

func caseSpan(q *template.QueryTemplate, r ast.Rendering) diagnostics.Span {
	if r.Kind == ast.RenderOrderDefault {
		idx := 0
		for _, it := range q.Items {
			if o, ok := it.(*template.OrderBy); ok {
				if idx == r.OrderIdx && o.Default != nil {
					return o.Default.Span
				}
				idx++
			}
		}
		return q.HeaderSpan
	}
	if r.Kind != ast.RenderCase {
		return q.HeaderSpan
	}
	idx := 0
	for _, it := range q.Items {
		c, ok := it.(*template.Choose)
		if !ok {
			continue
		}
		if idx == r.ChooseIdx {
			if r.CaseIdx < len(c.Cases) {
				return c.Cases[r.CaseIdx].Span
			}
			if c.Default != nil {
				return c.Default.Span
			}
			return c.Span
		}
		idx++
	}
	return q.HeaderSpan
}

func paramSpan(q *template.QueryTemplate, name string) diagnostics.Span {
	if p := q.Params[name]; p != nil && len(p.Occurrences) > 0 {
		return p.Occurrences[0].Span
	}
	return q.HeaderSpan
}
