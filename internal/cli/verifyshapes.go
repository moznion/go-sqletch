package cli

import (
	"context"
	"slices"

	"github.com/moznion/go-sqletch/internal/ast"
	"github.com/moznion/go-sqletch/internal/diagnostics"
	"github.com/moznion/go-sqletch/internal/dialect"
	"github.com/moznion/go-sqletch/internal/rules"
	"github.com/moznion/go-sqletch/internal/shape"
	"github.com/moznion/go-sqletch/internal/template"
)

// verifyShapes prepares and plans every shape in keys and compares its
// types with those of the verification renderings rs. It returns how
// many shapes passed all three. The enumeration treats @when conditions
// as independent; combinations that no value satisfies are skipped.
//
// rs is described again rather than read from the cache: the dev
// database behind o may have been reset since the entries were written,
// which changes the OIDs of user-defined types.
func verifyShapes(ctx context.Context, drv driver, o dialect.Oracle, q *template.QueryTemplate,
	rs []ast.Rendering, keys []shape.Key) (verified int, diags []diagnostics.Diagnostic, err error) {

	// The interactions are among keys, so describing them here as well
	// would only repeat work.
	if i := slices.IndexFunc(rs, func(r ast.Rendering) bool { return r.Kind == ast.RenderInteraction }); i >= 0 {
		rs = rs[:i]
	}
	pinned := make([]dialect.Desc, len(rs))
	for i, r := range rs {
		if pinned[i], err = o.Describe(ctx, r.SQL); err != nil {
			return 0, []diagnostics.Diagnostic{oracleDiag(q, r, err)}, nil
		}
	}
	types := rules.NewShapeTypes(q, rs, pinned, sameShapeType(drv))

	for _, k := range keys {
		if !ast.GuardsPossible(q, k.Guards) {
			continue // no call composes it, so its types do not matter
		}
		r, err := ast.RenderShape(drv.profile, q, k.Guards, k.Selection(), k.OrderSelection(), k.InSelection())
		if err != nil {
			return verified, diags, err
		}
		desc, err := o.Describe(ctx, r.SQL)
		if err != nil {
			diags = append(diags, oracleDiag(q, r, err))
			continue
		}
		d, ok := types.Check("shape "+k.String(), r, desc)
		diags = append(diags, d...)
		if !ok {
			continue
		}
		if err := o.Plan(ctx, r.SQL); err != nil {
			diags = append(diags, oracleDiag(q, r, err))
			continue
		}
		verified++
	}
	return verified, diags, nil
}

// sameShapeType is the comparison of result columns and parameters between
// shapes. Tier 1 pins exact types. Tier 2 takes parameter types from annotations and reports no
// type (OID 0) for what it cannot type, and its column types carry wire
// details (CHAR or VARCHAR) that generated code does not depend on, so
// there only a different Go type is a disagreement. A NULL literal
// (`@default NULL`) agrees with every type.
func sameShapeType(drv driver) func(a, b dialect.TypeRef) bool {
	if !drv.annotationsRequired {
		return nil
	}
	return func(a, b dialect.TypeRef) bool {
		if a.OID == b.OID || a.OID == 0 || b.OID == 0 {
			return true
		}
		if drv.nullType != nil && (drv.nullType(a.OID) || drv.nullType(b.OID)) {
			return true
		}
		ga, okA := drv.typemap.GoType(a.OID)
		gb, okB := drv.typemap.GoType(b.OID)
		return okA && okB && ga == gb
	}
}
