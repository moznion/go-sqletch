package postgres

import (
	pgquery "github.com/pganalyze/pg_query_go/v6"
)

// outputNames returns the names of a select list's output columns, but not
// those of a star. known is false when one of them is not known.
func outputNames(targets []*pgquery.Node) (names []string, known bool) {
	known = true
	for _, t := range targets {
		name, ok := outputName(t)
		if known = known && ok; ok && name != "" {
			names = append(names, name)
		}
	}
	return names, known
}

// outputName returns the name of one select item: its alias, or the name
// that PostgreSQL gives it (FigureColname). It is "" for a star. ok is
// false when it is not known.
func outputName(target *pgquery.Node) (name string, ok bool) {
	rt := target.GetResTarget()
	if rt.GetName() != "" {
		return rt.Name, true
	}
	if isStar(rt.GetVal()) {
		return "", true
	}
	name, _, ok = givenName(rt.GetVal())
	if name == "" {
		name = implicitParamName
	}
	return name, ok
}

func isStar(n *pgquery.Node) bool {
	path := n.GetColumnRef().GetFields()
	if ind := n.GetAIndirection().GetIndirection(); ind != nil {
		path = ind
	}
	return len(path) > 0 && path[len(path)-1].GetAStar() != nil
}

// givenName follows FigureColnameInternal. A weak name gives way to the
// type's name in a cast and to CASE; "" is no name. ok is false for an
// expression that is not listed here.
func givenName(n *pgquery.Node) (name string, strong, ok bool) {
	last := func(path []*pgquery.Node) string {
		for i := len(path) - 1; i >= 0; i-- {
			if s := path[i].GetString_(); s != nil {
				return s.Sval
			}
		}
		return ""
	}
	fixed := ""
	switch {
	case n == nil, n.GetAConst() != nil, n.GetParamRef() != nil, n.GetBoolExpr() != nil,
		n.GetNullTest() != nil, n.GetBooleanTest() != nil,
		n.GetAExpr() != nil && n.GetAExpr().Kind != pgquery.A_Expr_Kind_AEXPR_NULLIF:
		return "", false, true
	case n.GetColumnRef() != nil:
		fixed = last(n.GetColumnRef().Fields)
	case n.GetFuncCall() != nil:
		fixed = last(n.GetFuncCall().Funcname)
	case n.GetAIndirection() != nil:
		if fixed = last(n.GetAIndirection().Indirection); fixed == "" {
			return givenName(n.GetAIndirection().Arg)
		}
	case n.GetCollateClause() != nil:
		return givenName(n.GetCollateClause().Arg)
	case n.GetTypeCast() != nil:
		name, strong, ok = givenName(n.GetTypeCast().Arg)
		if typ := last(n.GetTypeCast().GetTypeName().GetNames()); ok && !strong && typ != "" {
			name = typ
		}
		return name, strong, ok
	case n.GetCaseExpr() != nil:
		name, strong, ok = givenName(n.GetCaseExpr().Defresult)
		if ok && !strong {
			name = "case"
		}
		return name, strong, ok
	case n.GetSubLink() != nil:
		switch n.GetSubLink().SubLinkType {
		case pgquery.SubLinkType_EXISTS_SUBLINK:
			fixed = "exists"
		case pgquery.SubLinkType_ARRAY_SUBLINK:
			fixed = "array"
		case pgquery.SubLinkType_EXPR_SUBLINK:
			sel := n.GetSubLink().GetSubselect().GetSelectStmt()
			if sel.GetOp() != pgquery.SetOperation_SETOP_NONE || len(sel.GetTargetList()) != 1 {
				return "", false, false
			}
			name, ok = outputName(sel.TargetList[0])
			return name, true, ok && name != ""
		case pgquery.SubLinkType_ANY_SUBLINK, pgquery.SubLinkType_ALL_SUBLINK:
			return "", false, true
		}
	case n.GetAExpr() != nil:
		fixed = "nullif"
	case n.GetAArrayExpr() != nil:
		fixed = "array"
	case n.GetRowExpr() != nil:
		fixed = "row"
	case n.GetCoalesceExpr() != nil:
		fixed = "coalesce"
	case n.GetMinMaxExpr() != nil:
		fixed = "greatest"
		if n.GetMinMaxExpr().Op == pgquery.MinMaxOp_IS_LEAST {
			fixed = "least"
		}
	case n.GetGroupingFunc() != nil:
		fixed = "grouping"
	}
	return fixed, true, fixed != ""
}
