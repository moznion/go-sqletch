package policy

import (
	"slices"

	"github.com/moznion/go-sqletch/internal/ast"
	"github.com/moznion/go-sqletch/internal/cache"
	"github.com/moznion/go-sqletch/internal/dialect"
)

// contentJoined reports that every row of table t the query reads is joined
// to the row it comes from (cache.Table.ContentRowid), at an occurrence of
// that table the weaver scopes: the query then returns rows of t for the
// scoped rows alone, whatever else it asks of t (design 14 §11.28). It is
// true only for a plain SELECT whose relations are all named in its own
// FROM clause, joined without an outer join, each under its own name.
func contentJoined(profile dialect.LexerProfile, tree dialect.Tree, maxR ast.Rendering, rels []topRel, deep []dialect.TableRef, over map[string]bool, t *cache.Table) bool {
	eqs, ok := tree.(dialect.ColumnEqualities)
	if t.ContentRowid == nil || !ok || tree.Kind() != dialect.StmtSelect || tree.HasSetOperation() ||
		len(tree.CTEs()) > 0 || len(deep) != len(rels) || len(over) > 0 {
		return false
	}
	may, _ := dialect.RelationFolds(profile)
	col := dialect.ColumnFold(profile)
	// A virtual table can have a hidden column of its own name: in a table
	// named rowid the word is not the rowid.
	if col(t.Name) == "rowid" || slices.ContainsFunc(t.Cols, func(c cache.Column) bool { return col(c.Name) == "rowid" }) {
		return false
	}
	byName := map[string]topRel{}
	reads := 0
	for _, r := range rels {
		name := may(r.Alias)
		if name == "" {
			name = may(r.Table)
		}
		if _, twice := byName[name]; twice || r.Table == "" || r.NullableSide || r.JoinAliased || r.branch >= 0 ||
			r.Schema != "" && may(r.Schema) != may(t.Schema) {
			return false
		}
		byName[name] = r
		if may(r.Table) == may(t.Name) {
			reads++
		}
	}
	if reads != 1 {
		return false
	}
	rowidOf := func(ref dialect.ColRef) (content, self bool, loc int) {
		r, found := byName[may(ref.Fields[0])]
		if !found {
			return false, false, 0
		}
		switch may(r.Table) {
		case may(t.Name):
			return false, col(ref.Fields[1]) == "rowid", r.Loc
		case may(t.ContentRowid.Table.Name):
			for _, c := range t.ContentRowid.Columns {
				if col(ref.Fields[1]) == col(c) {
					return true, false, r.Loc
				}
			}
		}
		return false, false, 0
	}
	// with reports that text at loc is in every shape that holds other.
	with := func(loc, other int) bool {
		if loc < 0 || other < 0 {
			return false
		}
		for _, fr := range maxR.Frags {
			if loc >= fr.Start && loc < fr.End && (other < fr.Start || other >= fr.End) {
				return false
			}
		}
		return true
	}
	for _, eq := range eqs.ColumnEqualities() {
		for _, side := range [2][2]dialect.ColRef{{eq.Left, eq.Right}, {eq.Right, eq.Left}} {
			_, self, selfLoc := rowidOf(side[0])
			content, _, contentLoc := rowidOf(side[1])
			if self && content && with(eq.Left.Loc, selfLoc) && with(eq.Right.Loc, selfLoc) && with(contentLoc, selfLoc) {
				return true
			}
		}
	}
	return false
}
