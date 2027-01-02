package mysql

import (
	"github.com/pingcap/tidb/pkg/parser/ast"
	"github.com/pingcap/tidb/pkg/parser/opcode"
	driver "github.com/pingcap/tidb/pkg/parser/test_driver"

	"github.com/moznion/go-sqletch/internal/dialect"
)

// ColumnFlow implements dialect.ColumnFlows.
func (t *tree) ColumnFlow() dialect.ColumnFlow {
	var f dialect.ColumnFlow
	n := t.first()
	if n == nil {
		return f
	}
	v := &flowVisitor{root: n, flow: &f}
	n.Accept(v)
	var where ast.ExprNode
	switch s := n.(type) {
	case *ast.SelectStmt:
		where = s.Where
		f.Distinct = s.Distinct
		if s.Fields != nil {
			f.Items = flowItems(s.Fields.Fields)
		}
		if s.OrderBy != nil {
			f.Ordinals = appendOrdinals(f.Ordinals, s.OrderBy.Items)
		}
		if s.GroupBy != nil {
			f.Ordinals = appendOrdinals(f.Ordinals, s.GroupBy.Items)
		}
	case *ast.InsertStmt:
		insertWrites(s, &f)
		for _, a := range s.OnDuplicate {
			f.Writes = append(f.Writes, columnWrite(a.Column, a.Expr, 0, true))
		}
	case *ast.UpdateStmt:
		where = s.Where
		for _, a := range s.List {
			f.Writes = append(f.Writes, columnWrite(a.Column, a.Expr, 0, false))
		}
	case *ast.DeleteStmt:
		where = s.Where
	}
	var conjuncts []ast.ExprNode
	flattenConjunctNodes(where, &conjuncts)
	for _, c := range conjuncts {
		if eq, ok := paramEquality(c); ok {
			f.Equalities = append(f.Equalities, eq)
		}
	}
	return f
}

// insertWrites reports the values of an INSERT or REPLACE. The parser turns
// INSERT … SET into a column list with one row.
func insertWrites(s *ast.InsertStmt, f *dialect.ColumnFlow) {
	if len(s.Columns) == 0 {
		// `INSERT INTO t () VALUES ()` stores defaults only.
		for _, row := range s.Lists {
			f.Unlisted = f.Unlisted || len(row) > 0
		}
		f.Unlisted = f.Unlisted || s.Select != nil
		return
	}
	rows := s.Lists
	if s.Select != nil || len(rows) == 0 {
		rows = [][]ast.ExprNode{nil}
	}
	for r, row := range rows {
		for i, c := range s.Columns {
			var val ast.ExprNode
			if len(row) == len(s.Columns) {
				val = row[i]
			}
			f.Writes = append(f.Writes, columnWrite(c, val, r, false))
		}
	}
}

func columnWrite(col *ast.ColumnName, val ast.ExprNode, row int, arm bool) dialect.ColumnWrite {
	w := dialect.ColumnWrite{Column: col.Name.O, Qualifier: col.Table.O, Row: row, Loc: -1, Arm: arm}
	switch v := unparen(val).(type) {
	case *driver.ParamMarkerExpr:
		w.Kind, w.Loc = dialect.WriteParam, v.Offset
	case *driver.ValueExpr:
		if v.Kind() == driver.KindNull {
			w.Kind = dialect.WriteNull
		}
	}
	return w
}

func unparen(e ast.ExprNode) ast.ExprNode {
	for {
		p, ok := e.(*ast.ParenthesesExpr)
		if !ok {
			return e
		}
		e = p.Expr
	}
}

func paramEquality(e ast.ExprNode) (dialect.ParamEquality, bool) {
	eq, ok := e.(*ast.BinaryOperationExpr)
	if !ok || eq.Op != opcode.EQ {
		return dialect.ParamEquality{}, false
	}
	l, r := unparen(eq.L), unparen(eq.R)
	if _, ok := l.(*driver.ParamMarkerExpr); ok {
		l, r = r, l
	}
	col, ok := l.(*ast.ColumnNameExpr)
	if !ok {
		return dialect.ParamEquality{}, false
	}
	p, ok := r.(*driver.ParamMarkerExpr)
	if !ok {
		return dialect.ParamEquality{}, false
	}
	return dialect.ParamEquality{Fields: fullColumnPath(col.Name), Loc: p.Offset}, true
}

// fullColumnPath is columnPath with the database name.
func fullColumnPath(n *ast.ColumnName) []string {
	if n.Schema.O != "" {
		return append([]string{n.Schema.O}, columnPath(n)...)
	}
	return columnPath(n)
}

func flowItems(fields []*ast.SelectField) []dialect.FlowItem {
	out := make([]dialect.FlowItem, len(fields))
	for i, f := range fields {
		out[i] = dialect.FlowItem{Name: f.AsName.O, Loc: -1}
		if w := f.WildCard; w != nil {
			out[i].Star, out[i].Loc = true, f.Offset
			for _, s := range []string{w.Schema.O, w.Table.O} {
				if s != "" {
					out[i].Qualifier = append(out[i].Qualifier, s)
				}
			}
			continue
		}
		if c, ok := unparen(f.Expr).(*ast.ColumnNameExpr); ok {
			out[i].Column, out[i].Loc = fullColumnPath(c.Name), c.OriginTextPosition()
		}
	}
	return out
}

// appendOrdinals appends the items that are positions. The parser makes a
// PositionExpr of a bare number only; the server also takes one in
// parentheses or behind a plus sign.
func appendOrdinals(out []int, items []*ast.ByItem) []int {
	for _, it := range items {
		e := unparen(it.Expr)
		for {
			u, ok := e.(*ast.UnaryOperationExpr)
			if !ok || u.Op != opcode.Plus {
				break
			}
			e = unparen(u.V)
		}
		switch v := e.(type) {
		case *ast.PositionExpr:
			out = append(out, v.N)
		case ast.ValueExpr:
			if n, ok := v.GetValue().(int64); ok {
				out = append(out, int(n))
			}
		}
	}
	return out
}

// flowVisitor finds the null tests and the stars of nested selects.
type flowVisitor struct {
	root ast.Node
	flow *dialect.ColumnFlow
}

func (v *flowVisitor) Enter(n ast.Node) (ast.Node, bool) {
	switch x := n.(type) {
	case *ast.IsNullExpr:
		if c, ok := unparen(x.Expr).(*ast.ColumnNameExpr); ok {
			v.flow.NullTests = append(v.flow.NullTests, c.OriginTextPosition())
		}
	case *ast.SelectStmt:
		if n != v.root && x.Fields != nil {
			for _, f := range x.Fields.Fields {
				v.flow.NestedStar = v.flow.NestedStar || f.WildCard != nil
			}
		}
	}
	return n, false
}

func (v *flowVisitor) Leave(n ast.Node) (ast.Node, bool) { return n, true }
