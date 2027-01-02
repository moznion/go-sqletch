package sqlite

import (
	"strconv"

	rsql "github.com/rqlite/sql"

	"github.com/moznion/go-sqletch/internal/dialect"
)

// ColumnFlow implements dialect.ColumnFlows.
func (t *tree) ColumnFlow() dialect.ColumnFlow {
	var f dialect.ColumnFlow
	var where rsql.Expr
	switch s := t.first().(type) {
	case *rsql.SelectStatement:
		where = s.WhereExpr
		f.Distinct = s.Distinct.IsValid()
		f.Items = t.flowItems(s.Columns)
		for _, o := range s.OrderingTerms {
			f.Ordinals = appendOrdinal(f.Ordinals, o.X)
		}
		for _, e := range s.GroupByExprs {
			f.Ordinals = appendOrdinal(f.Ordinals, e)
		}
	case *rsql.InsertStatement:
		t.insertWrites(s, &f)
		for _, u := range s.UpsertClauses {
			if u != nil {
				t.assignments(u.Assignments, true, &f)
			}
		}
		if s.ReturningClause != nil {
			f.Items = t.flowItems(s.ReturningClause.Columns)
		}
	case *rsql.UpdateStatement:
		where = s.WhereExpr
		t.assignments(s.Assignments, false, &f)
		if s.ReturningClause != nil {
			f.Items = t.flowItems(s.ReturningClause.Columns)
		}
	case *rsql.DeleteStatement:
		where = s.WhereExpr
		if s.ReturningClause != nil {
			f.Items = t.flowItems(s.ReturningClause.Columns)
		}
	}
	var conjuncts []rsql.Expr
	flattenConjunctNodes(where, &conjuncts)
	for _, c := range conjuncts {
		if eq, ok := t.paramEquality(c); ok {
			f.Equalities = append(f.Equalities, eq)
		}
	}
	w := &refWalker{ctes: map[string]bool{}}
	w.onNullTest = func(loc int) { f.NullTests = append(f.NullTests, t.b(loc)) }
	w.walkStatement(t.first())
	for _, r := range w.out {
		// A qualified star is a star item wherever it stands.
		f.NestedStar = f.NestedStar || r.Star && r.InSubquery
	}
	return f
}

func (t *tree) insertWrites(s *rsql.InsertStatement, f *dialect.ColumnFlow) {
	if s.DefaultValues.IsValid() {
		return
	}
	if len(s.Columns) == 0 {
		f.Unlisted = true
		return
	}
	rows := s.ValueLists
	if s.Select != nil || len(rows) == 0 {
		rows = []*rsql.ExprList{nil}
	}
	for r, row := range rows {
		for i, c := range s.Columns {
			var val rsql.Expr
			if row != nil && len(row.Exprs) == len(s.Columns) {
				val = row.Exprs[i]
			}
			f.Writes = append(f.Writes, t.columnWrite(c.Name, val, r, false))
		}
	}
}

func (t *tree) assignments(list []*rsql.Assignment, arm bool, f *dialect.ColumnFlow) {
	for _, a := range list {
		if a == nil {
			continue
		}
		val := a.Expr
		if a.Lparen.IsValid() || len(a.Columns) != 1 {
			val = nil // a row value
		}
		for _, c := range a.Columns {
			f.Writes = append(f.Writes, t.columnWrite(c.Name, val, 0, arm))
		}
	}
}

func (t *tree) columnWrite(col string, val rsql.Expr, row int, arm bool) dialect.ColumnWrite {
	w := dialect.ColumnWrite{Column: col, Row: row, Loc: -1, Arm: arm}
	switch v := unparen(val).(type) {
	case *rsql.BindExpr:
		w.Kind, w.Loc = dialect.WriteParam, t.b(v.NamePos.Offset)
	case *rsql.NullLit:
		w.Kind = dialect.WriteNull
	}
	return w
}

func unparen(e rsql.Expr) rsql.Expr {
	for {
		p, ok := e.(*rsql.ParenExpr)
		if !ok {
			return e
		}
		e = p.X
	}
}

func (t *tree) paramEquality(e rsql.Expr) (dialect.ParamEquality, bool) {
	eq, ok := e.(*rsql.BinaryExpr)
	if !ok || eq.Op != rsql.EQ {
		return dialect.ParamEquality{}, false
	}
	l, r := unparen(eq.X), unparen(eq.Y)
	if _, ok := l.(*rsql.BindExpr); ok {
		l, r = r, l
	}
	path := bareColumn(l)
	p, ok := r.(*rsql.BindExpr)
	if !ok || path == nil {
		return dialect.ParamEquality{}, false
	}
	return dialect.ParamEquality{Fields: path, Loc: t.b(p.NamePos.Offset)}, true
}

func (t *tree) flowItems(cols []*rsql.ResultColumn) []dialect.FlowItem {
	out := make([]dialect.FlowItem, len(cols))
	for i, rc := range cols {
		out[i].Loc = -1
		if rc.Alias != nil {
			out[i].Name = rc.Alias.Name
		}
		if rc.Star.IsValid() {
			out[i].Star, out[i].Loc = true, t.b(rc.Star.Offset)
			continue
		}
		e := unparen(rc.Expr)
		if q, ok := e.(*rsql.QualifiedRef); ok && q.Star.IsValid() {
			out[i].Star, out[i].Loc = true, t.b(exprPos(q))
			for _, id := range []*rsql.Ident{q.Schema, q.Table} {
				if id != nil {
					out[i].Qualifier = append(out[i].Qualifier, id.Name)
				}
			}
			continue
		}
		if path := bareColumn(e); path != nil {
			out[i].Column, out[i].Loc = path, t.b(exprPos(e))
		}
	}
	return out
}

// appendOrdinal appends the position that the item e is, if it is one. The
// engine takes every integer literal for one, also hexadecimal and behind
// signs (`+1`, `-(-1)`), but no other constant expression.
func appendOrdinal(out []int, e rsql.Expr) []int {
	e = unparen(e)
	if c, ok := e.(*rsql.CollateExpr); ok {
		e = unparen(c.X)
	}
	if n, ok := integerLiteral(e); ok {
		out = append(out, n)
	}
	return out
}

func integerLiteral(e rsql.Expr) (int, bool) {
	switch v := unparen(e).(type) {
	case *rsql.NumberLit:
		// Not base 0 for both: a leading 0 is decimal to the engine.
		digits, base := v.Value, 10
		if len(digits) > 2 && (digits[:2] == "0x" || digits[:2] == "0X") {
			digits, base = digits[2:], 16
		}
		n, err := strconv.ParseInt(digits, base, 32)
		return int(n), err == nil
	case *rsql.UnaryExpr:
		n, ok := integerLiteral(v.X)
		switch v.Op {
		case rsql.PLUS:
			return n, ok
		case rsql.MINUS:
			return -n, ok
		}
	}
	return 0, false
}

// nullTestOperand returns the operand of `x IS NULL`, `x IS NOT NULL`,
// `x ISNULL` and `x NOTNULL`, nil for every other expression.
func nullTestOperand(e rsql.Expr) rsql.Expr {
	switch v := e.(type) {
	case *rsql.Null:
		return v.X
	case *rsql.BinaryExpr:
		if v.Op == rsql.IS || v.Op == rsql.ISNOT {
			if _, ok := unparen(v.Y).(*rsql.NullLit); ok {
				return v.X
			}
		}
	}
	return nil
}
