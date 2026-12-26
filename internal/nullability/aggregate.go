package nullability

import (
	"cmp"
	"slices"

	"github.com/moznion/go-sqletch/internal/ast"
	"github.com/moznion/go-sqletch/internal/dialect"
)

// aggregates reports whether t may aggregate. Without a GROUP BY it then
// returns a row even when no input row matches, and a column outside the
// aggregates is NULL in that row. env includes t's WITH list.
//
// An aggregate in a subquery belongs to the innermost query whose columns its
// arguments read, and without any column to the subquery (for the exception,
// see dialect.StrayAggregator). It is therefore not t's if it reads no column
// at all, or if one of them certainly belongs to a query between the two.
func (k nameKeys) aggregates(t dialect.Tree, env cteEnv) bool {
	return slices.ContainsFunc(t.Aggregates(), func(a dialect.AggregateCall) bool {
		switch {
		case len(a.Scopes) == 0:
			return true
		case len(a.Columns) == 0:
			return a.Subquery
		}
		return !k.readsAny(t, a.Columns, a.Scopes, env)
	})
}

// readsAny reports whether one of the columns certainly belongs to one of the
// scopes, which are nested in t and env. Certainty is a grant (see nameKeys).
func (k nameKeys) readsAny(t dialect.Tree, columns [][]string, scopes []dialect.Tree, env cteEnv) bool {
	tr := &tracer{names: k, ctes: map[*cteBinding]outputs{}}
	// foreign: t's FROM clause cannot have the qualifier, so a scope that has
	// it also has the column. In a LATERAL body the column may be one of a
	// query around t instead, which says nothing about t.
	foreign := func(path []string) bool {
		return len(path) == 2 && !env.lateral && !slices.ContainsFunc(t.Relations(), func(rel dialect.RelRef) bool {
			name := cmp.Or(rel.Alias, rel.Table)
			return name == "" || rel.JoinAliased || k.relMay(name) == k.relMay(path[0])
		})
	}
	for _, scope := range scopes {
		env = k.scope(scope, env)
		srcs := tr.from(scope, ast.Rendering{}, env).srcs
		for i, rel := range scope.Relations() {
			later := len(k.later(env, rel)) > 0 // the name may denote that CTE
			if slices.ContainsFunc(columns, func(path []string) bool {
				if len(path) == 2 && (rel.JoinAliased || k.relMust(srcs[i].name) != k.relMust(path[0])) {
					return false
				}
				return foreign(path) || !later && tr.certainlyHas(srcs[i], path)
			}) {
				return true
			}
		}
	}
	return false
}

// certainlyHas reports whether s has the column, given that its qualifier, if
// any, names s.
func (tr *tracer) certainlyHas(s source, path []string) bool {
	if len(path) > 2 {
		return false
	}
	name := tr.names.col(path[len(path)-1])
	return slices.ContainsFunc(s.cols, func(c output) bool { return c.name == name && !c.star })
}
