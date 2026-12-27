package mysql

import (
	"slices"

	"github.com/pingcap/tidb/pkg/parser/ast"

	"github.com/moznion/go-sqletch/internal/dialect"
)

// isAggregate reports whether a node is an aggregate call. ST_COLLECT is one
// that the TiDB parser does not know. A loadable function may be another
// (CREATE AGGREGATE FUNCTION); nothing in the statement tells it from a
// stored function, so it is not recognized.
func isAggregate(n ast.Node) bool {
	switch v := n.(type) {
	case *ast.AggregateFuncExpr:
		return true
	case *ast.FuncCallExpr:
		return v.Schema.O == "" && dialect.ASCIILower(v.FnName.O) == "st_collect"
	}
	return false
}

func (t *tree) Aggregates() []dialect.AggregateCall {
	s := t.sel()
	if s == nil {
		return nil
	}
	v := &aggregateVisitor{}
	v.output(s)
	out := make([]dialect.AggregateCall, len(v.out))
	for i, c := range v.out {
		out[i] = *c
	}
	return out
}

// HasStrayAggregate implements dialect.StrayAggregator.
func (t *tree) HasStrayAggregate() bool {
	s := t.sel()
	if s == nil {
		return false
	}
	v := &aggregateVisitor{}
	s.Accept(v)
	return v.stray
}

// aggregateVisitor collects the aggregate calls below a node. It walks
// queries itself, to give each part of one its scopes.
type aggregateVisitor struct {
	out []*dialect.AggregateCall
	// call is the aggregate whose arguments are being walked, nil outside
	// one and in a subquery.
	call *dialect.AggregateCall
	// scopes are those of the current position, and on those of an ON
	// condition in the FROM clause being walked.
	scopes, on []dialect.Tree
	// barred: the current position is WHERE, ON or VALUES, where the query
	// around it cannot aggregate. stray: see HasStrayAggregate.
	barred, stray bool
}

func (v *aggregateVisitor) Enter(n ast.Node) (ast.Node, bool) {
	switch x := n.(type) {
	case *ast.ColumnName:
		v.column(x)
	case *ast.DefaultExpr:
		v.column(x.Name) // the parser does not visit it
	case *ast.OnCondition:
		v.within(v.on, true, func() { x.Expr.Accept(v) })
		return n, true
	case *ast.SubqueryExpr:
		call := v.call
		if call != nil {
			call.Subquery = true
		}
		v.call = nil
		x.Query.Accept(v)
		v.call = call
		return n, true
	case *ast.SelectStmt:
		v.query(x.With, func() { v.core(x) })
		return n, true
	case *ast.SetOprStmt:
		v.query(x.With, func() {
			x.SelectList.Accept(v)
			v.orderBy(x.OrderBy)
		})
		return n, true
	case *ast.SetOprSelectList:
		v.query(x.With, func() {
			for _, s := range x.Selects {
				s.Accept(v)
			}
			v.orderBy(x.OrderBy)
		})
		return n, true
	}
	if isAggregate(n) {
		call := v.call
		v.call = &dialect.AggregateCall{Scopes: v.scopes}
		v.out = append(v.out, v.call)
		v.arguments(n)
		v.stray = v.stray || v.barred && len(v.call.Columns) == 0
		v.call = call
		return n, true
	}
	return n, false
}

func (v *aggregateVisitor) Leave(n ast.Node) (ast.Node, bool) { return n, true }

func (v *aggregateVisitor) column(n *ast.ColumnName) {
	if v.call == nil || n == nil {
		return
	}
	path := columnPath(n)
	if n.Schema.O != "" {
		path = append([]string{n.Schema.O}, path...)
	}
	v.call.Columns = append(v.call.Columns, path)
}

func (v *aggregateVisitor) arguments(n ast.Node) {
	switch x := n.(type) {
	case *ast.AggregateFuncExpr:
		for _, a := range x.Args {
			a.Accept(v)
		}
		v.orderBy(x.Order)
	case *ast.FuncCallExpr:
		for _, a := range x.Args {
			a.Accept(v)
		}
	}
}

func (v *aggregateVisitor) orderBy(by *ast.OrderByClause) {
	if by != nil {
		by.Accept(v)
	}
}

func (v *aggregateVisitor) within(scopes []dialect.Tree, barred bool, walk func()) {
	outerScopes, outerBarred := v.scopes, v.barred
	v.scopes, v.barred = scopes, barred
	walk()
	v.scopes, v.barred = outerScopes, outerBarred
}

// inside returns the current scopes with s added. Scope lists share prefixes,
// so they are never appended to in place.
func (v *aggregateVisitor) inside(s ast.SelectStmt) []dialect.Tree {
	return append(slices.Clip(v.scopes), subTree(&s))
}

// query walks a WITH list and, inside it, the query it belongs to. A CTE body
// sees the definitions before it, or all of them in a recursive list.
func (v *aggregateVisitor) query(with *ast.WithClause, walk func()) {
	if with == nil {
		walk()
		return
	}
	for i, c := range with.CTEs {
		visible := *with
		if !with.IsRecursive {
			visible.CTEs = with.CTEs[:i]
		}
		v.within(v.inside(ast.SelectStmt{With: &visible}), v.barred, func() { c.Query.Accept(v) })
	}
	v.within(v.inside(ast.SelectStmt{With: with}), v.barred, walk)
}

// core walks a nested query without its WITH list. What stands in its FROM
// clause sees only the scopes around the query, except for ON conditions.
// A LATERAL derived table sees more; leaving that out only makes an
// aggregate count for the statement that does not. LIMIT holds no expression.
func (v *aggregateVisitor) core(s *ast.SelectStmt) {
	core := *s
	core.With = nil
	own := v.inside(core)
	if s.From != nil {
		on := v.on
		v.on = own
		s.From.Accept(v)
		v.on = on
	}
	v.within(own, true, func() {
		if s.Where != nil {
			s.Where.Accept(v)
		}
		for _, row := range s.Lists {
			row.Accept(v)
		}
	})
	v.within(own, false, func() {
		v.output(s)
		if s.GroupBy != nil {
			s.GroupBy.Accept(v)
		}
	})
}

// output walks the clauses that are evaluated after grouping.
func (v *aggregateVisitor) output(s *ast.SelectStmt) {
	if s.Fields != nil {
		s.Fields.Accept(v)
	}
	if s.Having != nil {
		s.Having.Accept(v)
	}
	for i := range s.WindowSpecs {
		s.WindowSpecs[i].Accept(v)
	}
	v.orderBy(s.OrderBy)
}
