package rules

import (
	"github.com/moznion/go-sqletch/internal/ast"
	"github.com/moznion/go-sqletch/internal/diagnostics"
	"github.com/moznion/go-sqletch/internal/dialect"
	"github.com/moznion/go-sqletch/internal/template"
)

// checkUntypedOutputRefs upholds premise P1 where no rendering can: a
// sort or grouping item of an @order-by or @choose block that reads a
// result column which is a parameter without a cast (SQLETCH135).
// PostgreSQL types such a parameter as text when the item is there and
// from the clauses it analyzes later (LIMIT, OFFSET) when it is not, and
// the item binds no parameter, so the shapes that verify the parameter's
// occurrences do not tell the two apart.
//
// Any such item is refused, whether or not the parameter occurs again:
// the cast always makes the type the same in every shape, and a list of
// the clauses that are analyzed after ORDER BY would have to be
// complete. The cast fixes the type for the whole statement, so an
// occurrence that needs another one (LIMIT) takes its own cast; the hint
// says so. seen holds the template
// offsets already reported, so that an item is reported once for all
// renderings.
func checkUntypedOutputRefs(profile dialect.LexerProfile, tree dialect.Tree, r ast.Rendering,
	seen map[int]bool) []diagnostics.Diagnostic {

	reader, ok := tree.(dialect.UntypedOutputReader)
	if !ok {
		return nil
	}
	var diags []diagnostics.Diagnostic
	for _, ref := range reader.UntypedOutputRefs() {
		var owner template.Item
		for _, fr := range r.Frags {
			if ref.Loc < fr.Start || ref.Loc >= fr.End {
				continue
			}
			switch fr.Item.(type) {
			case *template.OrderBy, *template.Choose:
				owner = fr.Item
			}
		}
		if owner == nil || ref.Param < 1 || ref.Param > len(r.ParamsSeq) {
			continue // skeleton text is in every shape
		}
		span := owner.Raw()
		if tOff, synth := r.Map.ToTemplate(ref.Loc); !synth {
			span.Start, span.End = tOff, tOff+1
			// The facade knows where the item ends; the profile's token
			// is the fallback (it reads `U&"…"` as three tokens).
			if ref.End > ref.Loc && ref.End <= len(r.SQL) {
				span.End = tOff + ref.End - ref.Loc
			} else if tok, err := profile.NextToken([]byte(r.SQL), ref.Loc); err == nil && tok.End > tok.Start {
				span.End = tOff + tok.End - tok.Start
			}
		}
		if seen[span.Start] {
			continue
		}
		seen[span.Start] = true
		name := r.ParamsSeq[ref.Param-1]
		d := diagnostics.Errorf(diagnostics.CodeUntypedOutputRef, span,
			"this item reads the result column that is the parameter %q without a cast: PostgreSQL types the parameter as text when a sort or grouping item reads its column and from the rest of the query otherwise, so its type would depend on whether this part is selected (premise P1)",
			":"+name)
		if ref.ImplicitName != "" {
			// A cast alone renames the column, and the item would name
			// nothing. The alias is the name the item already reads, so the
			// item stays as it is: a name made from the parameter can be a
			// reserved word (`limit`), which no item reads unquoted. The
			// facade spells it; the item's first token need not be a name
			// (`U&"…"`).
			d = d.WithHint("cast the parameter in the select list and keep the column's name, which a cast alone would change: `:%s::text AS %s`; an occurrence that needs another type then takes a cast of its own (`LIMIT :%s::bigint`). If the query returns the column, also replace that alias, here and in the item, with a name that is a Go identifier (SQLETCH307 otherwise)", name, ref.ImplicitName, name)
		} else {
			d = d.WithHint("cast the parameter in the select list: `:%s::text`; an occurrence that needs another type then takes a cast of its own (`LIMIT :%s::bigint`)", name, name)
		}
		diags = append(diags, d)
	}
	return diags
}
