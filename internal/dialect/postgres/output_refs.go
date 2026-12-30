package postgres

import (
	pgquery "github.com/pganalyze/pg_query_go/v6"

	"github.com/moznion/go-sqletch/internal/dialect"
)

// implicitParamName is the name PostgreSQL gives a result column that is
// a parameter without an alias (FigureColname); implicitParamAlias
// spells it as an identifier.
const (
	implicitParamName  = "?column?"
	implicitParamAlias = `"` + implicitParamName + `"`
)

// UntypedOutputRefs implements dialect.UntypedOutputReader. It follows
// findTargetlistEntrySQL92: an ORDER BY or GROUP BY item that is one
// unqualified name reads the result column of that name, and one that is
// an integer constant reads the column at that position. The parser drops
// parentheses, so `(v)` and `(1)` read them too; any other expression
// reads the FROM clause. GROUP BY takes its items out of grouping sets
// and out of rows written without ROW (flatten_grouping_sets), at any
// depth: `GROUP BY (v, u.id)` and `ROLLUP ((1, u.id))` read the column,
// `GROUP BY ROW(v, u.id)` and `ORDER BY (v, u.id)` do not.
// TestUntypedOutputRefs_AgreeWithServer compares this reading with the
// server's for every item of a small grammar.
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
		name     string
		param    int  // placeholder number when the item is a bare parameter
		implicit bool // name is the engine's, not an alias
		star     bool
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
			if tg.name == "" {
				tg.name, tg.implicit = implicitParamName, true
			}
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
	byName := func(name string) (param int, implicit bool) {
		for _, tg := range targets {
			if tg.param != 0 && tg.name == name {
				return tg.param, tg.implicit
			}
		}
		return 0, false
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
	var item func(n *pgquery.Node, grouping bool)
	item = func(n *pgquery.Node, grouping bool) {
		param, implicit := 0, false
		switch {
		case grouping && n.GetGroupingSet() != nil:
			for _, c := range n.GetGroupingSet().Content {
				item(c, true)
			}
			return
		case grouping && n.GetRowExpr().GetRowFormat() == pgquery.CoercionForm_COERCE_IMPLICIT_CAST:
			for _, c := range n.GetRowExpr().Args {
				item(c, true)
			}
			return
		case n.GetColumnRef() != nil:
			if f := n.GetColumnRef().Fields; len(f) == 1 && f[0].GetString_() != nil {
				param, implicit = byName(f[0].GetString_().Sval)
			}
		case n.GetAConst() != nil:
			if c := n.GetAConst(); !c.Isnull && c.GetIval() != nil {
				param = byPosition(int(c.GetIval().Ival))
			}
		}
		if param != 0 {
			ref := dialect.OutputRef{Loc: nodeLoc(n), Param: param}
			if implicit {
				ref.ImplicitName = implicitParamAlias
			}
			out = append(out, ref)
		}
	}
	for _, sb := range sel.SortClause {
		if s := sb.GetSortBy(); s != nil {
			item(s.Node, false)
		}
	}
	for _, g := range sel.GroupClause {
		item(g, true)
	}
	t.outputRefEnds(out)
	return out
}

// outputRefEnds sets each item's End from the server's scanner. A name
// is one token there, a Unicode-escaped identifier included (the lexer
// profile reads it as three), and so is a position. Two items are more:
// an escaped identifier with an escape character of its own
// (`U&"…" UESCAPE '!'`), and a position the grammar folded out of
// negations (`-(-1)` is the constant 1, located at its first sign).
// The item ends at its last token, never at a direction or comma behind
// it.
func (t *tree) outputRefEnds(refs []dialect.OutputRef) {
	if len(refs) == 0 || t.sql == "" {
		return
	}
	scan, err := pgquery.Scan(t.sql)
	if err != nil {
		return
	}
	toks := scan.GetTokens()
	at := map[int]int{}
	for i, tk := range toks {
		at[int(tk.GetStart())] = i
	}
	for i := range refs {
		first, ok := at[refs[i].Loc]
		if !ok {
			continue
		}
		last := first
		switch toks[first].GetToken() {
		case pgquery.Token_UIDENT:
			if first+2 < len(toks) && toks[first+1].GetToken() == pgquery.Token_UESCAPE &&
				toks[first+2].GetToken() == pgquery.Token_SCONST {
				last = first + 2
			}
		case pgquery.Token_ASCII_45:
			last = foldedConstEnd(toks, first)
		}
		if end := int(toks[last].GetEnd()); end > refs[i].Loc && end <= len(t.sql) {
			refs[i].End = end
		}
	}
}

// foldedConstEnd returns the index of the last token of a negated
// integer constant that starts at toks[first]: signs and opening
// parentheses, the integer, and the parentheses that close the opened
// ones. Any other sequence is not such a constant and ends at its first
// token.
func foldedConstEnd(toks []*pgquery.ScanToken, first int) int {
	depth := 0
	for i := first; i < len(toks); i++ {
		switch toks[i].GetToken() {
		case pgquery.Token_ASCII_45:
		case pgquery.Token_ASCII_40:
			depth++
		case pgquery.Token_ICONST:
			for ; depth > 0; depth-- {
				if i+1 >= len(toks) || toks[i+1].GetToken() != pgquery.Token_ASCII_41 {
					return first
				}
				i++
			}
			return i
		default:
			return first
		}
	}
	return first
}
