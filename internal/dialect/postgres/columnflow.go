package postgres

import (
	pgquery "github.com/pganalyze/pg_query_go/v6"
	"google.golang.org/protobuf/reflect/protoreflect"

	"github.com/moznion/go-sqletch/internal/dialect"
)

// ColumnFlow implements dialect.ColumnFlows.
func (t *tree) ColumnFlow() dialect.ColumnFlow {
	var f dialect.ColumnFlow
	n := t.stmt()
	if n == nil {
		return f
	}
	collectNullTests(n.ProtoReflect(), &f.NullTests)
	f.NestedStar = hasNestedStar(n.ProtoReflect(), true)
	var where *pgquery.Node
	switch {
	case n.GetSelectStmt() != nil:
		sel := n.GetSelectStmt()
		where = sel.WhereClause
		f.Items = flowItems(sel.TargetList)
		// DISTINCT without ON is a list of one empty node.
		f.Distinct = len(sel.DistinctClause) > 0 && !t.HasDistinctOn()
		for _, s := range sel.SortClause {
			f.Ordinals = appendOrdinal(f.Ordinals, s.GetSortBy().GetNode())
		}
		for _, g := range sel.GroupClause {
			f.Ordinals = appendOrdinal(f.Ordinals, g)
		}
	case n.GetInsertStmt() != nil:
		ins := n.GetInsertStmt()
		f.Items = flowItems(ins.ReturningList)
		insertWrites(ins, &f)
		for _, item := range ins.GetOnConflictClause().GetTargetList() {
			if rt := item.GetResTarget(); rt != nil {
				f.Writes = append(f.Writes, columnWrite(rt, rt.Val, 0, true))
			}
		}
	case n.GetUpdateStmt() != nil:
		up := n.GetUpdateStmt()
		where = up.WhereClause
		f.Items = flowItems(up.ReturningList)
		for _, item := range up.TargetList {
			if rt := item.GetResTarget(); rt != nil {
				f.Writes = append(f.Writes, columnWrite(rt, rt.Val, 0, false))
			}
		}
	case n.GetDeleteStmt() != nil:
		where = n.GetDeleteStmt().WhereClause
		f.Items = flowItems(n.GetDeleteStmt().ReturningList)
	}
	var conjuncts []*pgquery.Node
	flattenConjunctNodes(where, &conjuncts)
	for _, c := range conjuncts {
		if eq, ok := paramEquality(c.GetAExpr()); ok {
			f.Equalities = append(f.Equalities, eq)
		}
	}
	return f
}

// insertWrites reports the values of an INSERT. VALUES is a SelectStmt with
// ValuesLists; a query's columns are WriteOther.
func insertWrites(ins *pgquery.InsertStmt, f *dialect.ColumnFlow) {
	sel := ins.GetSelectStmt().GetSelectStmt()
	if sel == nil {
		return // DEFAULT VALUES
	}
	if len(ins.Cols) == 0 {
		f.Unlisted = true
		return
	}
	rows := sel.ValuesLists
	if sel.Op != pgquery.SetOperation_SETOP_NONE || len(rows) == 0 {
		rows = []*pgquery.Node{nil}
	}
	for r, row := range rows {
		items := row.GetList().GetItems()
		for i, c := range ins.Cols {
			rt := c.GetResTarget()
			if rt == nil {
				continue
			}
			var val *pgquery.Node
			if len(items) == len(ins.Cols) {
				val = items[i]
			}
			f.Writes = append(f.Writes, columnWrite(rt, val, r, false))
		}
	}
}

func columnWrite(rt *pgquery.ResTarget, val *pgquery.Node, row int, arm bool) dialect.ColumnWrite {
	w := dialect.ColumnWrite{Column: rt.Name, Row: row, Loc: -1, Arm: arm}
	if len(rt.Indirection) != 0 { // a subfield or an array element
		return w
	}
	if p := val.GetParamRef(); p != nil {
		w.Kind, w.Loc = dialect.WriteParam, int(p.Location)
	} else if val.GetAConst().GetIsnull() {
		w.Kind = dialect.WriteNull
	}
	return w
}

func paramEquality(e *pgquery.A_Expr) (dialect.ParamEquality, bool) {
	// A schema-qualified OPERATOR(s.=) has two names.
	if e == nil || e.Kind != pgquery.A_Expr_Kind_AEXPR_OP || len(e.Name) != 1 || e.Name[0].GetString_().GetSval() != "=" {
		return dialect.ParamEquality{}, false
	}
	col, p := e.Lexpr.GetColumnRef(), e.Rexpr.GetParamRef()
	if col == nil {
		col, p = e.Rexpr.GetColumnRef(), e.Lexpr.GetParamRef()
	}
	path, star := columnRefPath(col)
	if p == nil || len(path) == 0 || star {
		return dialect.ParamEquality{}, false
	}
	return dialect.ParamEquality{Fields: path, Loc: int(p.Location)}, true
}

func columnRefPath(cr *pgquery.ColumnRef) (path []string, star bool) {
	for _, f := range cr.GetFields() {
		if s := f.GetString_(); s != nil {
			path = append(path, s.Sval)
		}
		star = star || f.GetAStar() != nil
	}
	return path, star
}

func flowItems(list []*pgquery.Node) []dialect.FlowItem {
	out := make([]dialect.FlowItem, len(list))
	for i, n := range list {
		rt := n.GetResTarget()
		out[i] = dialect.FlowItem{Name: rt.GetName(), Loc: -1, Star: isStarItem(rt.GetVal())}
		if cr := rt.GetVal().GetColumnRef(); cr != nil {
			path, star := columnRefPath(cr)
			if star {
				out[i].Qualifier = path
			} else {
				out[i].Column = path
			}
			out[i].Loc = int(cr.Location)
		}
	}
	return out
}

// appendOrdinal appends the position that the item n is, if it is one. The
// parser keeps the sign of `-1` outside the constant.
func appendOrdinal(out []int, n *pgquery.Node) []int {
	if c := n.GetAConst(); c != nil && c.GetIval() != nil {
		out = append(out, int(c.GetIval().Ival))
	}
	for _, g := range n.GetGroupingSet().GetContent() {
		out = appendOrdinal(out, g)
	}
	if r := n.GetRowExpr(); r.GetRowFormat() == pgquery.CoercionForm_COERCE_IMPLICIT_CAST {
		for _, a := range r.GetArgs() {
			out = appendOrdinal(out, a)
		}
	}
	return out
}

func collectNullTests(m protoreflect.Message, out *[]int) {
	if nt, ok := m.Interface().(*pgquery.NullTest); ok {
		if cr := nt.Arg.GetColumnRef(); cr != nil {
			*out = append(*out, int(cr.Location))
			return
		}
	}
	eachChild(m, func(_ string, child protoreflect.Message) { collectNullTests(child, out) })
}

// hasNestedStar looks for a star item in every SELECT except the root one.
func hasNestedStar(m protoreflect.Message, root bool) bool {
	if sel, ok := m.Interface().(*pgquery.SelectStmt); ok {
		if !root {
			for _, n := range sel.TargetList {
				if isStarItem(n.GetResTarget().GetVal()) {
					return true
				}
			}
		}
		root = false
	}
	switch m.Interface().(type) {
	case *pgquery.InsertStmt, *pgquery.UpdateStmt, *pgquery.DeleteStmt:
		root = false
	}
	found := false
	eachChild(m, func(_ string, child protoreflect.Message) {
		found = found || hasNestedStar(child, root)
	})
	return found
}
