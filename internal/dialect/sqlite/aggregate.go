package sqlite

import (
	"slices"

	rsql "github.com/rqlite/sql"

	"github.com/moznion/go-sqletch/internal/dialect"
)

// aggregateFuncs are the aggregate functions of the bundled engine, except
// min and max, which are scalar functions with more than one argument. A
// function the engine does not have fails the oracle, so the list needs no
// fallback (TestAggregateFuncs_MatchEngine).
var aggregateFuncs = map[string]bool{
	"avg": true, "count": true, "decimal_sum": true, "group_concat": true,
	"json_group_array": true, "json_group_object": true,
	"jsonb_group_array": true, "jsonb_group_object": true,
	"string_agg": true, "sum": true, "total": true,
}

// isAggregate reports whether a call is an aggregate and not a window
// function.
func isAggregate(c *rsql.Call) bool {
	if c.Over != nil || c.Name == nil {
		return false
	}
	name := dialect.ASCIILower(c.Name.Name)
	return aggregateFuncs[name] || (name == "min" || name == "max") && len(c.Args) == 1
}

// Aggregates walks by hand: rqlite's own Walk skips some expression kinds.
func (t *tree) Aggregates() []dialect.AggregateCall {
	s := t.sel()
	if s == nil || s.Compound != nil {
		return nil
	}
	w := &aggregateWalker{r2b: t.r2b}
	w.walkOutput(s, nil)
	out := make([]dialect.AggregateCall, len(w.out))
	for i, c := range w.out {
		out[i] = *c
	}
	return out
}

type aggregateWalker struct {
	r2b []int
	out []*dialect.AggregateCall
	// call is the aggregate whose arguments are being walked, nil outside
	// one and in a subquery.
	call *dialect.AggregateCall
}

// inside returns scopes with s added. Scope lists share prefixes, so they are
// never appended to in place.
func (w *aggregateWalker) inside(scopes []dialect.Tree, s rsql.SelectStatement) []dialect.Tree {
	return append(slices.Clip(scopes), subTree(&s, w.r2b))
}

// walkOutput walks the clauses that are evaluated after grouping.
func (w *aggregateWalker) walkOutput(s *rsql.SelectStatement, scopes []dialect.Tree) {
	for _, rc := range s.Columns {
		if rc != nil {
			w.walkExpr(rc.Expr, scopes)
		}
	}
	w.walkExpr(s.HavingExpr, scopes)
	w.walkTerms(s.OrderingTerms, scopes)
	for _, win := range s.Windows {
		if win != nil {
			w.walkWindowDef(win.Definition, scopes)
		}
	}
}

// walkQuery walks a nested query. SQLite shows a whole WITH list to each of
// its bodies.
func (w *aggregateWalker) walkQuery(s *rsql.SelectStatement, scopes []dialect.Tree) {
	call := w.call
	if call != nil {
		call.Subquery = true
	}
	w.call = nil
	if s.WithClause != nil {
		scopes = w.inside(scopes, rsql.SelectStatement{WithClause: s.WithClause})
		for _, cte := range s.WithClause.CTEs {
			w.walkQuery(cte.Select, scopes)
		}
	}
	for ; s != nil; s = s.Compound {
		core := *s
		core.WithClause = nil
		own := w.inside(scopes, core)
		w.walkSource(s.Source, scopes, own)
		w.walkOutput(s, own)
		for _, row := range s.ValueLists {
			w.walkExpr(row, own)
		}
		w.walkExpr(s.WhereExpr, own)
		for _, e := range s.GroupByExprs {
			w.walkExpr(e, own)
		}
		w.walkExpr(s.LimitExpr, own)
		w.walkExpr(s.OffsetExpr, own)
	}
	w.call = call
}

// walkSource walks a FROM clause: a derived table sees only the scopes
// around the query, an ON condition also the query's own.
func (w *aggregateWalker) walkSource(src rsql.Source, scopes, own []dialect.Tree) {
	switch v := src.(type) {
	case *rsql.JoinClause:
		w.walkSource(v.X, scopes, own)
		w.walkSource(v.Y, scopes, own)
		if on, ok := v.Constraint.(*rsql.OnConstraint); ok {
			w.walkExpr(on.X, own)
		}
	case *rsql.ParenSource:
		w.walkSource(v.X, scopes, own)
	case *rsql.QualifiedTableFunctionName:
		for _, a := range v.Args {
			w.walkExpr(a, scopes)
		}
	case *rsql.SelectStatement:
		w.walkQuery(v, scopes)
	}
}

func (w *aggregateWalker) walkTerms(terms []*rsql.OrderingTerm, scopes []dialect.Tree) {
	for _, ot := range terms {
		if ot != nil {
			w.walkExpr(ot.X, scopes)
		}
	}
}

func (w *aggregateWalker) walkWindowDef(d *rsql.WindowDefinition, scopes []dialect.Tree) {
	if d == nil {
		return
	}
	for _, p := range d.Partitions {
		w.walkExpr(p, scopes)
	}
	w.walkTerms(d.OrderingTerms, scopes)
	if d.Frame != nil {
		w.walkExpr(d.Frame.X, scopes)
		w.walkExpr(d.Frame.Y, scopes)
	}
}

func (w *aggregateWalker) walkExpr(e rsql.Expr, scopes []dialect.Tree) {
	switch v := e.(type) {
	case nil:
	case *rsql.Ident:
		w.column([]string{v.Name})
	case *rsql.QualifiedRef:
		w.column(columnPath(v))
	case *rsql.BinaryExpr:
		w.walkExpr(v.X, scopes)
		if v.Op == rsql.IN || v.Op == rsql.NOTIN {
			switch v.Y.(type) {
			case *rsql.Ident, *rsql.QualifiedRef: // a table name
				return
			}
		}
		w.walkExpr(v.Y, scopes)
		w.walkExpr(v.EscapeExpr, scopes)
	case *rsql.UnaryExpr:
		w.walkExpr(v.X, scopes)
	case *rsql.ParenExpr:
		w.walkExpr(v.X, scopes)
	case *rsql.ExprList:
		for _, x := range v.Exprs {
			w.walkExpr(x, scopes)
		}
	case *rsql.Call:
		w.walkCall(v, scopes)
	case *rsql.CaseExpr:
		w.walkExpr(v.Operand, scopes)
		for _, b := range v.Blocks {
			w.walkExpr(b.Condition, scopes)
			w.walkExpr(b.Body, scopes)
		}
		w.walkExpr(v.ElseExpr, scopes)
	case *rsql.CastExpr:
		w.walkExpr(v.X, scopes)
	case *rsql.CollateExpr:
		w.walkExpr(v.X, scopes)
	case *rsql.Null:
		w.walkExpr(v.X, scopes)
	case *rsql.Range:
		w.walkExpr(v.X, scopes)
		w.walkExpr(v.Y, scopes)
	case *rsql.Exists:
		w.walkQuery(v.Select, scopes)
	case rsql.SelectExpr:
		w.walkQuery(v.SelectStatement, scopes)
	}
	// BindExpr, literals, Raise: no operands.
}

func (w *aggregateWalker) walkCall(c *rsql.Call, scopes []dialect.Tree) {
	call := w.call
	if isAggregate(c) {
		w.call = &dialect.AggregateCall{Scopes: scopes}
		w.out = append(w.out, w.call)
	}
	for _, a := range c.Args {
		w.walkExpr(a, scopes)
	}
	if c.Filter != nil {
		w.walkExpr(c.Filter.X, scopes)
	}
	w.call = call
	if c.Over != nil {
		w.walkWindowDef(c.Over.Definition, scopes)
	}
}

func (w *aggregateWalker) column(path []string) {
	if w.call != nil {
		w.call.Columns = append(w.call.Columns, path)
	}
}
