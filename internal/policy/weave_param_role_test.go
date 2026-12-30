package policy

import (
	"strings"
	"testing"

	"github.com/moznion/go-sqletch/internal/diagnostics"
	"github.com/moznion/go-sqletch/internal/dialect/postgres"
)

// A policy binds its parameter as a plain required scalar value (D3a,
// design 14 §11.4). A query that uses the same name in any other role
// has a different Go type or binding for it, so weaving is refused.
var paramRoleConflicts = []struct {
	name string
	// body follows a FROM orders o WHERE o.ok skeleton.
	body string
}{
	{"@in list", "AND o.id @in(:tenant_id)\n"},
	{"@if-present guard", "@if-present(tenant_id)\nAND o.owner_id = :tenant_id\n@endif\n"},
	{"pure presence guard", "@if-present(tenant_id)\nAND o.archived\n@endif\n"},
	{"@when value", "@when(tenant_id = 1)\nAND o.archived\n@end\n"},
	{"@choose control", "@choose(tenant_id)\n@case(a)\nORDER BY o.id\n@case(b)\nORDER BY o.id DESC\n@end\n"},
	{"@order-by control", "@order-by(tenant_id)\n@key(id)\no.id\n@default\nORDER BY o.id\n@end\n"},
	{"@filter-tree control", "AND @filter-tree(tenant_id)\n@predicate(st)\no.status = :status\n@end\n"},
	{"@filter-tree predicate argument", "AND @filter-tree(scope)\n@predicate(tenant)\no.owner_id = :tenant_id\n@end\n"},
}

func TestWeave_RejectsPolicyParamInAnotherRole(t *testing.T) {
	for _, tc := range paramRoleConflicts {
		t.Run(tc.name, func(t *testing.T) {
			src := "-- name: Q :many\nSELECT o.id FROM orders o WHERE o.ok\n" + tc.body
			q := scanOne(t, src)
			res := Weave(postgres.Profile{}, postgres.Frontend{}, []Policy{tenantPolicy()}, q)
			if len(res.Diags) != 1 || res.Diags[0].Code != diagnostics.CodePolicyUnweavable {
				t.Fatalf("want exactly one SQLETCH125, got %+v", res.Diags)
			}
			if !strings.Contains(res.Diags[0].Message, "tenant_id") {
				t.Errorf("message should name the parameter: %q", res.Diags[0].Message)
			}
			if res.Query != q {
				t.Errorf("a refused query must be returned unwoven")
			}
		})
	}
}

// Enforce re-derives the same rule: a hand-written conjunct does not
// vouch for a query whose policy parameter is also bound in another
// role, because the value that conjunct receives is not the required
// scalar the policy declares.
func TestEnforce_NeverCreditsPolicyParamInAnotherRole(t *testing.T) {
	for _, tc := range paramRoleConflicts {
		t.Run(tc.name, func(t *testing.T) {
			src := "-- name: Q :many\nSELECT o.id FROM orders o WHERE o.tenant_id = :tenant_id AND o.ok\n" + tc.body
			diags := enforceOn(t, scanOne(t, src), tenantPolicy())
			if len(diags) != 1 || diags[0].Code != diagnostics.CodePolicyUnscoped {
				t.Fatalf("want exactly one SQLETCH124, got %+v", diags)
			}
		})
	}
}

// An opted-out query is not judged: the policy binds nothing there.
func TestPolicyParamRole_OptOutIsNotJudged(t *testing.T) {
	src := "-- name: Q :many\n-- @policy-optout: tenant_scope (admin listing)\nSELECT o.id FROM orders o WHERE o.ok\nAND o.id @in(:tenant_id)\n"
	q := scanOne(t, src)
	noDiags(t, Weave(postgres.Profile{}, postgres.Frontend{}, []Policy{tenantPolicy()}, q))
	if diags := enforceOn(t, q, tenantPolicy()); len(diags) != 0 {
		t.Errorf("unexpected diagnostics: %+v", diags)
	}
}

// A query that does not touch a designated table may use the name
// freely.
func TestPolicyParamRole_InapplicablePolicyIsNotJudged(t *testing.T) {
	src := "-- name: Q :many\nSELECT u.id FROM users u WHERE u.ok\nAND u.id @in(:tenant_id)\n"
	q := scanOne(t, src)
	noDiags(t, Weave(postgres.Profile{}, postgres.Frontend{}, []Policy{tenantPolicy()}, q))
	if diags := enforceOn(t, q, tenantPolicy()); len(diags) != 0 {
		t.Errorf("unexpected diagnostics: %+v", diags)
	}
}

// A plain value parameter of the policy's name stays shareable, but the
// woven template records that the policy binds it too: the nullable
// derivation (design 20) reads the author's occurrences only, and the
// woven conjunct is not one of them.
func TestWeave_SharedParamIsMarkedPolicyBound(t *testing.T) {
	src := "-- name: Q :exec\nUPDATE orders SET owner_id = :tenant_id WHERE id = :id\n"
	q := scanOne(t, src)
	res := Weave(postgres.Profile{}, postgres.Frontend{}, []Policy{tenantPolicy()}, q)
	noDiags(t, res)
	if res.Query == q {
		t.Fatal("query was not woven")
	}
	wp := res.Query.Params["tenant_id"]
	if wp == nil || wp.PolicyBound != "tenant_scope" {
		t.Fatalf("woven template must mark the shared parameter as policy-bound: %+v", wp)
	}
	if wp.Policy != "" {
		t.Errorf("an author-written parameter must stay a params-struct field, got Policy=%q", wp.Policy)
	}
	if q.Params["tenant_id"].PolicyBound != "" {
		t.Errorf("weaving must not modify the unwoven template's parameter")
	}
	if other := res.Query.Params["id"]; other.PolicyBound != "" {
		t.Errorf("an unrelated parameter must not be marked: %+v", other)
	}
}
