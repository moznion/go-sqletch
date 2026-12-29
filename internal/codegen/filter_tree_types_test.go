package codegen

import (
	"maps"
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
