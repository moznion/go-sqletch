package policy

import (
	"fmt"

	"github.com/moznion/go-sqletch/internal/diagnostics"
	"github.com/moznion/go-sqletch/internal/dialect"
	"github.com/moznion/go-sqletch/internal/template"
)

// replaceWhy says how certain it is that a constraint deletes rows.
type replaceWhy int

const (
	replaceStated   replaceWhy = iota // the table's definition says so
	replaceUnknown                    // the definition could not be read
	replaceOutdated                   // the snapshot did not look
)

// constraintReplaces reports that the statement writes a table policy p
// designates and leaves a collision to a constraint that deletes the
// colliding row, or may (cache.Table.ConflictReplace). The row can be
// another tenant's, as with INSERT OR REPLACE and UPDATE OR REPLACE, and
// the same kinds govern it (conflictArm). The weaver has no catalog, so
// this check alone sees it (design 14 §11.53).
func constraintReplaces(p *Policy, may func(string) string, relationsVersion int, rel *CatalogRelations, tree dialect.Tree, rels []topRel) (table string, why replaceWhy, ok bool) {
	cc, isCC := tree.(dialect.ConstraintConflicts)
	if rel == nil || !isCC || !cc.ConstraintsResolveConflicts() || len(rels) == 0 ||
		!p.designates(may, rels[0].Table) || !(conflictArm{update: true, del: true}).governedBy(p) {
		return "", 0, false
	}
	table = rels[0].Table // the target comes first
	if rel.cat.Inheritance < relationsVersion {
		return table, replaceOutdated, true
	}
	rel.read()
	for _, c := range rel.named[may(table)] {
		switch {
		case c.tbl == nil:
		case c.tbl.ConflictReplace:
			return table, replaceStated, true
		case c.tbl.ConflictUnknown:
			return table, replaceUnknown, true
		}
	}
	return "", 0, false
}

func constraintRefusal(q *template.QueryTemplate, p *Policy, kind dialect.StmtKind, table string, why replaceWhy) diagnostics.Diagnostic {
	verb := "INSERT"
	if kind == dialect.StmtUpdate {
		verb = "UPDATE"
	}
	says := map[replaceWhy]string{
		replaceStated:   "has a UNIQUE or PRIMARY KEY constraint with ON CONFLICT REPLACE, which deletes whichever row the new values collide with",
		replaceUnknown:  "has an ON CONFLICT REPLACE clause that sqletch cannot attribute to a constraint, so a collision may delete a row",
		replaceOutdated: "may have a constraint with ON CONFLICT REPLACE: an older sqletch took the schema snapshot and did not look",
	}[why]
	d := diagnostics.Errorf(diagnostics.CodePolicyUnweavable, q.HeaderSpan,
		"policy %q applies to this query but cannot be woven: table %q %s, and no scoping conjunct reaches that row", p.Name, table, says)
	hint := fmt.Sprintf("state the resolution in the statement (`%s OR ABORT`, or OR FAIL, OR IGNORE, OR ROLLBACK), or opt out with `-- @policy-optout: %s (reason)`", verb, p.Name)
	if why == replaceOutdated {
		hint = "run `sqletch generate` against the dev database to take the snapshot again; or " + hint
	}
	return d.WithHint("%s", hint)
}
