package codegen

import (
	"maps"
	"slices"
	"strings"
	"testing"

	"github.com/moznion/go-sqletch/internal/diagnostics"
	"github.com/moznion/go-sqletch/internal/dialect"
	"github.com/moznion/go-sqletch/internal/dialect/postgres"
)

// twoTreeQueries generates a package with two @filter-tree! queries
// whose predicate tables differ: Orders' predicate 0 is the tenant, and
// Audit's predicate 0 is a flag every row satisfies.
func twoTreeQueries(t *testing.T) map[string][]byte {
	t.Helper()
	var inputs []QueryInput
	for _, src := range []string{
		"-- name: Orders :many\nSELECT t.id FROM t\nWHERE TRUE\n  AND @filter-tree!(scope)\n@predicate(tenant)\nt.tenant_id = :scope_tenant_id\n@predicate(status)\nt.status = :scope_status\n@end;\n",
		"-- name: Audit :many\nSELECT t.id FROM t\nWHERE TRUE\n  AND @filter-tree!(scope)\n@predicate(visible)\nt.id >= :scope_min\n@end;\n",
		"-- name: Loose :many\nSELECT t.id FROM t\nWHERE TRUE\n  AND @filter-tree(criteria)\n@predicate(tenant)\nt.tenant_id = :criteria_tenant_id\n@end;\n",
	} {
		q := scanOne(t, src)
		inputs = append(inputs, QueryInput{
			Q: q, Frags: BuildFrags(postgres.Profile{}, q),
			Columns:  []dialect.ColumnDesc{{Name: "id", Type: dialect.TypeRef{OID: 20}}},
			Nullable: []bool{false},
			ParamTypes: map[string]dialect.TypeRef{
				"scope_tenant_id": {OID: 20}, "scope_status": {OID: 25}, "scope_min": {OID: 20}, "criteria_tenant_id": {OID: 20},
			},
		})
	}
	files, diags := Generate(Options{Package: "gen"}, postgres.TypeMap{}, inputs)
	if diagnostics.HasErrors(diags) {
		t.Fatalf("generate: %+v", diags)
	}
	return files
}

const treeUseHeader = "package gen\n\nimport (\n\t\"context\"\n\n\t\"github.com/moznion/go-sqletch/runtime\"\n)\n\nvar _ = runtime.Unscoped\n\n"

// A leaf is a predicate index, so a leaf built for another query would
// compose as whatever predicate has that index in this one. Each query
// therefore has its own tree type, and the compiler refuses the mix.
func TestGenerate_FilterTreeTypesArePerQuery(t *testing.T) {
	files := twoTreeQueries(t)

	for name, want := range map[string]string{
		"orders.sql.gen.go": "type OrdersScope struct {\n\t_    [0]*OrdersScope\n\ttree runtime.Tree\n}",
		"audit.sql.gen.go":  "func AuditVisible(scopeMin int64) AuditScope {",
		"loose.sql.gen.go":  "Criteria LooseCriteria // zero value renders TRUE",
	} {
		if !strings.Contains(string(files[name]), want) {
			t.Errorf("%s lacks %q\n----\n%s", name, want, files[name])
		}
	}

	// What a caller writes still compiles, with the types inferred.
	ok := treeUseHeader + `func use(ctx context.Context, q *Queries, ids []int64) error {
	scope := And(OrdersTenant(1), Or(OrdersStatus("a"), OrdersStatus("b")))
	var asType OrdersScope = scope
	leaves := make([]OrdersScope, 0, len(ids))
	for _, id := range ids {
		leaves = append(leaves, OrdersTenant(id))
	}
	if _, err := q.Orders(ctx, And(asType, Or(leaves...)), OrdersParams{}); err != nil {
		return err
	}
	if _, err := q.Audit(ctx, AuditUnscoped(), AuditParams{}); err != nil {
		return err
	}
	_, err := q.Loose(ctx, LooseParams{Criteria: Or(LooseTenant(1), LooseTenant(2))})
	if (OrdersScope{}).IsZero() && !scope.IsZero() {
		return err
	}
	return err
}
`
	withUse := maps.Clone(files)
	withUse["zz_use.go"] = []byte(ok)
	buildGenerated(t, map[string]map[string][]byte{"gen": withUse})

	for name, body := range map[string]string{
		"another query's leaf as the argument":    "_, _ = q.Orders(ctx, AuditVisible(0), OrdersParams{})",
		"another query's opt-out":                 "_, _ = q.Orders(ctx, AuditUnscoped(), OrdersParams{})",
		"leaves of two queries combined":          "_, _ = q.Orders(ctx, And(OrdersTenant(1), AuditVisible(0)), OrdersParams{})",
		"another query's subtree in Or":           "_, _ = q.Orders(ctx, And(OrdersTenant(1), Or(AuditVisible(0))), OrdersParams{})",
		"an optional tree of another query":       "_, _ = q.Loose(ctx, LooseParams{Criteria: OrdersTenant(1)})",
		"a conversion from another query's type":  "_, _ = q.Orders(ctx, OrdersScope(AuditVisible(0)), OrdersParams{})",
		"a raw runtime.Tree":                      "_, _ = q.Orders(ctx, runtime.NewLeaf(0, int64(1)), OrdersParams{})",
		"runtime.Unscoped instead of the opt-out": "_, _ = q.Orders(ctx, runtime.Unscoped(), OrdersParams{})",
		"runtime.And over generated leaves":       "_ = runtime.And(OrdersTenant(1))",
		"a combination without operands":          "_, _ = q.Orders(ctx, Or(), OrdersParams{})",
		"nil":                                     "_, _ = q.Orders(ctx, nil, OrdersParams{})",
	} {
		t.Run(name, func(t *testing.T) {
			bad := maps.Clone(files)
			bad["zz_use.go"] = []byte(treeUseHeader + "func use(ctx context.Context, q *Queries) {\n\t" + body + "\n}\n")
			out, err := buildGeneratedOutput(t, map[string]map[string][]byte{"gen": bad})
			if err == nil {
				t.Fatalf("the compiler accepted: %s", body)
			}
			if !strings.Contains(out, "zz_use.go") {
				t.Fatalf("the build failed somewhere else:\n%s", out)
			}
		})
	}
}

// The tree type's name is <Query><Param>; it is claimed like every other
// generated name, so a parameter that lands on the params struct, the row
// struct or a predicate constructor is a diagnostic, never a package
// that does not compile.
func TestGenerate_FilterTreeTypeNameCollision(t *testing.T) {
	for param, pred := range map[string]string{"params": "tenant", "row": "tenant", "unscoped": "tenant", "scope": "scope"} {
		t.Run(param+"/"+pred, func(t *testing.T) {
			q := scanOne(t, "-- name: Pick :many\nSELECT t.id FROM t\nWHERE TRUE\n  AND @filter-tree!("+param+")\n@predicate("+pred+")\nt.tenant_id = :tenant_id\n@end;\n")
			_, diags := Generate(Options{Package: "gen"}, postgres.TypeMap{}, []QueryInput{{
				Q: q, Frags: BuildFrags(postgres.Profile{}, q),
				Columns:    []dialect.ColumnDesc{{Name: "id", Type: dialect.TypeRef{OID: 20}}},
				Nullable:   []bool{false},
				ParamTypes: map[string]dialect.TypeRef{"tenant_id": {OID: 20}},
			}})
			for _, d := range diags {
				if d.Code == diagnostics.CodeNameCollision {
					return
				}
			}
			t.Fatalf("want %s, got %+v", diagnostics.CodeNameCollision, diags)
		})
	}
}

// A @choose case and an @order-by key become package-level constants
// named <Query><Param><Case>, the same space as the tree type
// <Query><Param>, the predicate constructors and <Query>Unscoped. A
// name both produce is SQLETCH310, in whichever order the constructs
// and the queries come; without the diagnostic the package would not
// compile ("redeclared in this block").
func TestGenerate_FilterTreeNameVsConstant(t *testing.T) {
	tree := func(query, mode, param, pred string) string {
		return "-- name: " + query + " :many\nSELECT t.id FROM t\nWHERE TRUE\n  AND @filter-tree" + mode + "(" + param + ")\n@predicate(" + pred + ")\nt.tenant_id = :tenant_id\n@end"
	}
	choose := func(param, kase string) string {
		return "\n@choose(" + param + ")\n@case(" + kase + ")\nORDER BY t.id ASC\n@default\nORDER BY t.id DESC\n@end"
	}
	orderBy := func(param, key string) string {
		return "\n@order-by(" + param + ")\n@key(" + key + ")\nt.id\n@default\nORDER BY t.id ASC\n@end"
	}
	plain := func(query string) string { return "-- name: " + query + " :many\nSELECT t.id FROM t" }

	for name, srcs := range map[string][]string{
		"tree type and @choose constant of one query":   {tree("Pick", "!", "sort_scope", "tenant") + choose("sort", "scope") + ";\n"},
		"optional tree type and @choose constant":       {tree("Pick", "", "sort_scope", "tenant") + choose("sort", "scope") + ";\n"},
		"tree type and @choose default constant":        {tree("Pick", "!", "sort_default", "tenant") + choose("sort", "scope") + ";\n"},
		"tree type and @order-by constant of one query": {tree("Pick", "!", "sort_id_asc", "tenant") + orderBy("sort", "id") + ";\n"},
		"predicate constructor and @choose constant":    {tree("Pick", "!", "scope", "sort_scope") + choose("sort", "scope") + ";\n"},
		"opt-out constructor and @choose constant":      {plain("Pic") + choose("k_sort", "unscoped") + ";\n", tree("PicKSort", "!", "scope", "tenant") + ";\n"},
		"tree type first, constant in a later query":    {tree("Pic", "!", "k_sort_scope", "tenant") + ";\n", plain("PicK") + choose("sort", "scope") + ";\n"},
		"constant first, tree type in a later query":    {plain("Pic") + choose("k_sort", "scope") + ";\n", tree("PicKSort", "!", "scope", "tenant") + ";\n"},
		"constant first, constructor in a later query":  {plain("Pic") + choose("k_sort", "tenant") + ";\n", tree("PicKSort", "!", "scope", "tenant") + ";\n"},
		"params struct of a later query and a constant": {plain("Pic") + choose("k_sort", "params") + ";\n", plain("PicKSort") + ";\n"},
		"two @choose constants of one query":            {plain("Pick") + choose("sort_a", "b") + choose("sort", "a_b") + ";\n"},
	} {
		for _, reversed := range []bool{false, true} {
			sub := name
			if reversed {
				if len(srcs) == 1 {
					continue
				}
				sub += " (inputs reversed)"
			}
			t.Run(sub, func(t *testing.T) {
				var inputs []QueryInput
				for _, src := range srcs {
					q := scanOne(t, src)
					inputs = append(inputs, QueryInput{
						Q: q, Frags: BuildFrags(postgres.Profile{}, q),
						Columns:    []dialect.ColumnDesc{{Name: "id", Type: dialect.TypeRef{OID: 20}}},
						Nullable:   []bool{false},
						ParamTypes: map[string]dialect.TypeRef{"tenant_id": {OID: 20}},
					})
				}
				if reversed {
					slices.Reverse(inputs)
				}
				files, diags := Generate(Options{Package: "gen"}, postgres.TypeMap{}, inputs)
				if hasCode(diags, diagnostics.CodeNameCollision) {
					return
				}
				if diagnostics.HasErrors(diags) {
					t.Fatalf("want %s, got %+v", diagnostics.CodeNameCollision, diags)
				}
				out, err := buildGeneratedOutput(t, map[string]map[string][]byte{"gen": files})
				t.Fatalf("want %s, got %+v; the generated package builds with: %v\n%s", diagnostics.CodeNameCollision, diags, err, out)
			})
		}
	}
}

// Names that only look alike stay accepted: the registry compares whole
// identifiers.
func TestGenerate_FilterTreeNameNextToConstants(t *testing.T) {
	src := "-- name: Pick :many\nSELECT t.id FROM t\nWHERE TRUE\n  AND @filter-tree!(scope)\n@predicate(tenant)\nt.tenant_id = :tenant_id\n@end" +
		"\n@choose(sort)\n@case(scope)\nORDER BY t.id ASC\n@default\nORDER BY t.id DESC\n@end;\n"
	q := scanOne(t, src)
	files, diags := Generate(Options{Package: "gen"}, postgres.TypeMap{}, []QueryInput{{
		Q: q, Frags: BuildFrags(postgres.Profile{}, q),
		Columns:    []dialect.ColumnDesc{{Name: "id", Type: dialect.TypeRef{OID: 20}}},
		Nullable:   []bool{false},
		ParamTypes: map[string]dialect.TypeRef{"tenant_id": {OID: 20}},
	}})
	if len(diags) != 0 {
		t.Fatalf("generate: %+v", diags)
	}
	buildGenerated(t, map[string]map[string][]byte{"gen": files})
}

// The manual's @filter-tree examples (docs/manual/02-template-language.md),
// the skill's and design 16's forced composition, compiled against the
// generated package: the documented spellings stay ones a caller can
// write, and the ones documented as refused stay refused.
func TestGenerate_FilterTreeDocExamplesCompile(t *testing.T) {
	var inputs []QueryInput
	for _, src := range []string{
		"-- name: ListOrders :many\nSELECT o.id FROM orders AS o\nWHERE TRUE\n  AND @filter-tree!(scope)\n@predicate(tenant)\no.tenant_id = :tenant_id\n@predicate(status_eq)\no.status = :status\n@predicate(created_in)\no.created_at >= :from AND o.created_at < :to\n@end\nORDER BY o.id DESC;\n",
		"-- name: SearchUsers :many\nSELECT o.id FROM orders AS o\nWHERE TRUE\n  AND @filter-tree(criteria)\n@predicate(status_eq)\no.status = :status\n@end\nLIMIT :limit;\n",
	} {
		q := scanOne(t, src)
		inputs = append(inputs, QueryInput{
			Q: q, Frags: BuildFrags(postgres.Profile{}, q),
			Columns:  []dialect.ColumnDesc{{Name: "id", Type: dialect.TypeRef{OID: 20}}},
			Nullable: []bool{false},
			ParamTypes: map[string]dialect.TypeRef{
				"tenant_id": {OID: 20}, "status": {OID: 25}, "from": {OID: 1184}, "to": {OID: 1184}, "limit": {OID: 20},
			},
		})
	}
	files, diags := Generate(Options{Package: "gen"}, postgres.TypeMap{}, inputs)
	if diagnostics.HasErrors(diags) {
		t.Fatalf("generate: %+v", diags)
	}
	const header = "package app\n\nimport (\n\t\"context\"\n\t\"time\"\n\n\t\"sqletchgen/gen\"\n)\n\nvar _ time.Time\n\n"
	ok := header + `type OrderRepo struct{ q *gen.Queries }

func (r *OrderRepo) List(ctx context.Context, scope gen.ListOrdersScope) ([]gen.ListOrdersRow, error) {
	return r.q.ListOrders(ctx, scope, gen.ListOrdersParams{})
}

func listForTenants(ctx context.Context, q *gen.Queries, tenantIDs []int64) ([]gen.ListOrdersRow, error) {
	if len(tenantIDs) == 0 {
		return nil, nil // nothing is visible
	}
	leaves := make([]gen.ListOrdersScope, len(tenantIDs))
	for i, id := range tenantIDs {
		leaves[i] = gen.ListOrdersTenant(id)
	}
	rows, err := q.ListOrders(ctx, gen.Or(leaves...), gen.ListOrdersParams{})
	return rows, err
}

func use(ctx context.Context, repo *OrderRepo, q *gen.Queries, tenantID int64, from, to time.Time) {
	var leaves []gen.ListOrdersScope // empty at run time
	_ = gen.Or(leaves...)
	_ = gen.And(leaves...)
	_ = gen.Or[gen.ListOrdersScope]()
	_ = gen.And[gen.ListOrdersScope]()
	_ = gen.And(gen.ListOrdersTenant(tenantID), gen.Or(leaves...))
	_ = gen.Or(gen.ListOrdersScope{})

	_, _ = repo.List(ctx, gen.ListOrdersTenant(tenantID))
	_, _ = repo.List(ctx, gen.And(
		gen.ListOrdersTenant(tenantID),
		gen.Or(
			gen.ListOrdersStatusEq("active"),
			gen.ListOrdersCreatedIn(from, to),
		),
	))
	_, _ = repo.List(ctx, gen.ListOrdersUnscoped())

	crit := gen.Or(gen.SearchUsersStatusEq("active"), gen.SearchUsersStatusEq("banned"))
	_, _ = q.SearchUsers(ctx, gen.SearchUsersParams{Criteria: crit, Limit: 50})
	_, _ = q.SearchUsers(ctx, gen.SearchUsersParams{Limit: 50})

	// Design 16: an optional extra filter under a forced leaf.
	var filter gen.ListOrdersScope
	_, _ = q.ListOrders(ctx, gen.And(gen.ListOrdersTenant(tenantID), filter), gen.ListOrdersParams{})
}
`
	buildGenerated(t, map[string]map[string][]byte{"gen": files, "app": {"app.go": []byte(ok)}})

	for name, body := range map[string]string{
		"a bare And":                 "_ = gen.And()",
		"a bare Or":                  "_ = gen.Or()",
		"nil for a required tree":    "_, _ = q.ListOrders(ctx, nil, gen.ListOrdersParams{})",
		"nil for an optional tree":   "_, _ = q.SearchUsers(ctx, gen.SearchUsersParams{Criteria: nil})",
		"a slice of runtime.Tree":    "_ = gen.Or(make([]runtime.Tree, 1)...)",
		"a pointer to the tree type": "var f *gen.ListOrdersScope\n\t_ = gen.And(gen.ListOrdersTenant(1), f)",
		"an omitted required tree":   "_, _ = q.ListOrders(ctx, gen.ListOrdersParams{})",
	} {
		t.Run(name, func(t *testing.T) {
			bad := "package app\n\nimport (\n\t\"context\"\n\n\t\"github.com/moznion/go-sqletch/runtime\"\n\t\"sqletchgen/gen\"\n)\n\nvar _ = runtime.Unscoped\n\nfunc use(ctx context.Context, q *gen.Queries) {\n\t" + body + "\n}\n"
			out, err := buildGeneratedOutput(t, map[string]map[string][]byte{"gen": files, "app": {"app.go": []byte(bad)}})
			if err == nil {
				t.Fatalf("the compiler accepted: %s", body)
			}
			if !strings.Contains(out, "app.go") {
				t.Fatalf("the build failed somewhere else:\n%s", out)
			}
		})
	}
}
