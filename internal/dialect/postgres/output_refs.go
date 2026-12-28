package postgres

import (
	pgquery "github.com/pganalyze/pg_query_go/v6"

	"github.com/moznion/go-sqletch/internal/dialect"
)

// UntypedOutputRefs implements dialect.UntypedOutputReader. It follows
// findTargetlistEntrySQL92: an ORDER BY or GROUP BY item that is one
// unqualified name reads the result column of that name, and one that is
// an integer constant reads the column at that position. The parser drops
// parentheses, so `(v)` and `(1)` read them too; any other expression
// reads the FROM clause.
func (t *tree) UntypedOutputRefs() []dialect.OutputRef {
	sel := t.sel()
	if sel == nil {
		// INSERT … SELECT analyzes its query the same way.
		sel = t.stmt().GetInsertStmt().GetSelectStmt().GetSelectStmt()
	}
	if sel == nil {
		return nil
	}
	// A set operation has no select list of its own, so nothing below
	// finds a parameter in it.
	type target struct {
		name  string
		param int // placeholder number when the item is a bare parameter
		star  bool
	}
	var targets []target
	untyped := false
	for _, n := range sel.TargetList {
		rt := n.GetResTarget()
		if rt == nil {
			continue
		}
		tg := target{name: rt.Name}
		if p := rt.Val.GetParamRef(); p != nil {
			tg.param = int(p.Number)
			untyped = true
		}
		if cr := rt.Val.GetColumnRef(); cr != nil {
			for _, f := range cr.Fields {
				tg.star = tg.star || f.GetAStar() != nil
			}
		}
		if ind := rt.Val.GetAIndirection().GetIndirection(); len(ind) > 0 && ind[len(ind)-1].GetAStar() != nil {
			tg.star = true
		}
		targets = append(targets, tg)
	}
	if !untyped {
		return nil
	}
	byName := func(name string) int {
		for _, tg := range targets {
			if tg.param != 0 && tg.name == name {
				return tg.param
			}
		}
		return 0
	}
	// A star stands for a number of columns that only the catalog knows,
	// so behind one every position may be any of the later items.
	byPosition := func(pos int) int {
		for i, tg := range targets {
			if tg.star {
				for _, later := range targets[i:] {
					if later.param != 0 {
						return later.param
					}
				}
				return 0
			}
			if i+1 == pos {
				return tg.param
			}
		}
		return 0
	}

	var out []dialect.OutputRef
	var item func(n *pgquery.Node)
	item = func(n *pgquery.Node) {
		param := 0
		switch {
		case n.GetGroupingSet() != nil:
			for _, c := range n.GetGroupingSet().Content {
				item(c)
			}
			return
		case n.GetColumnRef() != nil:
			if f := n.GetColumnRef().Fields; len(f) == 1 && f[0].GetString_() != nil {
				param = byName(f[0].GetString_().Sval)
			}
		case n.GetAConst() != nil:
			if c := n.GetAConst(); !c.Isnull && c.GetIval() != nil {
				param = byPosition(int(c.GetIval().Ival))
			}
		}
		if param != 0 {
			out = append(out, dialect.OutputRef{Loc: nodeLoc(n), Param: param})
		}
	}
	for _, sb := range sel.SortClause {
		if s := sb.GetSortBy(); s != nil {
			item(s.Node)
		}
	}
	for _, g := range sel.GroupClause {
		item(g)
	}
	return out
}
