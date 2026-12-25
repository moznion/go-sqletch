package nullability

import (
	"slices"

	"github.com/moznion/go-sqletch/internal/ast"
	"github.com/moznion/go-sqletch/internal/dialect"
)

// aggregates reports whether t may aggregate. Without a GROUP BY it then
// returns a row even when no input row matches, and a column outside the
// aggregates is NULL in that row. env includes t's WITH list.
//
// An aggregate in a subquery belongs to the innermost query whose columns its
// arguments read. It is therefore not t's if it reads no column at all, or if
// one of them certainly belongs to a query between the two.
func (k nameKeys) aggregates(t dialect.Tree, env cteEnv) bool {
	return slices.ContainsFunc(t.Aggregates(), func(a dialect.AggregateCall) bool {
		switch {
		case len(a.Scopes) == 0:
			return true
		case len(a.Columns) == 0:
			return a.Subquery
		}
		return !k.readsAny(a.Columns, a.Scopes, env)
	})
}

// readsAny reports whether one of the columns certainly belongs to one of the
// scopes, which are nested in env. Certainty is a grant (see nameKeys).
func (k nameKeys) readsAny(columns [][]string, scopes []dialect.Tree, env cteEnv) bool {
	tr := &tracer{names: k, ctes: map[*cteBinding]outputs{}}
	for _, scope := range scopes {
		env = k.scope(scope, env)
		srcs := tr.from(scope, ast.Rendering{}, env).srcs
		for i, rel := range scope.Relations() {
			if len(k.later(env, rel)) > 0 {
				continue // the name may denote that CTE
			}
			if slices.ContainsFunc(columns, func(path []string) bool { return tr.certainlyHas(srcs[i], path) }) {
				return true
			}
		}
	}
	return false
}

func (tr *tracer) certainlyHas(s source, path []string) bool {
	switch len(path) {
	case 1:
	case 2:
		if tr.names.relMust(s.name) != tr.names.relMust(path[0]) {
			return false
		}
	default:
		return false
	}
	name := tr.names.col(path[len(path)-1])
	return slices.ContainsFunc(s.cols, func(c output) bool { return c.name == name && !c.star })
}
