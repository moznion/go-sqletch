package policy

import (
	"slices"
	"strings"
	"testing"

	"github.com/moznion/go-sqletch/internal/diagnostics"
	"github.com/moznion/go-sqletch/internal/dialect/postgres"
)

// orgPolicy is a second policy over another table, so a test can tell
// whether Enforce judged each policy or stopped at the first.
func orgPolicy() Policy {
	return Policy{
		Name:      "org_scope",
		Tables:    []string{"users"},
		Predicate: "{}.org_id = :org_id",
		ParamName: "org_id",
		ParamType: "bigint",
	}
}

func countCode(diags []diagnostics.Diagnostic, code diagnostics.Code) int {
	n := 0
	for _, d := range diags {
		if d.Code == code {
			n++
		}
	}
	return n
}

func unscopedFor(diags []diagnostics.Diagnostic, policy string) bool {
	for _, d := range diags {
		if d.Code == diagnostics.CodePolicyUnscoped && strings.Contains(d.Message, `"`+policy+`"`) {
			return true
		}
	}
	return false
}

// Every policy is judged on its own: what Enforce decides for one policy
// (exempt, not applicable, refused) never ends the pass for the policies
// declared after it. Each case puts the policy that ends its own check
// early FIRST and requires the SQLETCH124 of the one after it.
func TestEnforce_LaterPolicyStillJudged(t *testing.T) {
	cases := []struct {
		name string
		src  string
		pols []Policy
		want string // the policy whose SQLETCH124 must be reported
	}{
		{
			name: "after an opted-out policy",
			src: "-- name: Q :many\n-- @policy-optout: tenant_scope (report)\n" +
				"SELECT o.id FROM orders o JOIN users u ON u.id = o.user_id\n",
			pols: []Policy{tenantPolicy(), orgPolicy()},
			want: "org_scope",
		},
		{
			name: "after a policy that does not apply",
			src:  "-- name: Q :many\nSELECT o.id FROM orders o\n",
			pols: []Policy{orgPolicy(), tenantPolicy()},
			want: "tenant_scope",
		},
		{
			name: "after a policy refused for a data-modifying CTE",
			src: "-- name: Q :many\nWITH d AS (DELETE FROM orders RETURNING id), " +
				"e AS (DELETE FROM users RETURNING id) SELECT id FROM d\n",
			pols: []Policy{tenantPolicy(), orgPolicy()},
			want: "org_scope",
		},
		{
			name: "after a policy with nothing to say about an upsert",
			src: "-- name: Q :exec\nINSERT INTO orders (id) VALUES (1) " +
				"ON CONFLICT (id) DO UPDATE SET id = 2\n",
			pols: []Policy{orgPolicy(), tenantPolicy()},
			want: "tenant_scope",
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			diags := enforceOn(t, scanOne(t, c.src), c.pols...)
			if !unscopedFor(diags, c.want) {
				t.Fatalf("policy %q must be reported unscoped (SQLETCH124), got %+v", c.want, diags)
			}
		})
	}
}

// One bad annotation never hides the next: every `@policy-optout` and
// every `@policy-apply` gets its own SQLETCH126, at its own line. The
// lines are compared, not counted: two reports for one annotation must
// not stand in for a missing report on another.
func TestEnforce_EveryAnnotationIsChecked(t *testing.T) {
	cases := []struct {
		name string
		src  string
		want []string // the annotation line of each SQLETCH126, in order
	}{
		{
			name: "two unknown opt-outs",
			src: "-- name: Q :many\n-- @policy-optout: gone_one (a)\n-- @policy-optout: gone_two (b)\n" +
				"SELECT u.id FROM accounts u\n",
			want: []string{"-- @policy-optout: gone_one (a)", "-- @policy-optout: gone_two (b)"},
		},
		{
			name: "two unknown acknowledgments",
			src: "-- name: Q :many\n-- @policy-apply: gone_one\n-- @policy-apply: gone_two\n" +
				"SELECT u.id FROM accounts u\n",
			want: []string{"-- @policy-apply: gone_one", "-- @policy-apply: gone_two"},
		},
		{
			name: "acknowledged and exempted, then an unknown acknowledgment",
			src: "-- name: Q :many\n-- @policy-optout: tenant_scope (report)\n" +
				"-- @policy-apply: tenant_scope\n-- @policy-apply: gone_one\n" +
				"SELECT o.id FROM orders o\n",
			want: []string{"-- @policy-apply: tenant_scope", "-- @policy-apply: gone_one"},
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			var got []string
			for _, d := range enforceOn(t, scanOne(t, c.src), tenantPolicy()) {
				if d.Code != diagnostics.CodePolicyBadOptOut {
					continue
				}
				if d.Span.Start < 0 || d.Span.Start >= len(c.src) {
					t.Fatalf("SQLETCH126 outside the source: %+v", d)
				}
				start := strings.LastIndexByte(c.src[:d.Span.Start], '\n') + 1
				end := start + strings.IndexByte(c.src[start:], '\n')
				got = append(got, c.src[start:end])
			}
			if !slices.Equal(got, c.want) {
				t.Fatalf("SQLETCH126 reported at\n%q\nwant\n%q", got, c.want)
			}
		})
	}
}

// The probe wraps a predicate in parentheses, so one that closes the
// wrapper and opens another (`a) OR (b`) would parse as a complete
// expression and weave as `(a) OR (b)`: an OR that switches the scoping
// off. The parenthesis check refuses it before the probe.
func TestValidate_PredicateCannotCloseTheProbeWrapper(t *testing.T) {
	for _, pred := range []string{
		"{}.tenant_id = :tenant_id) OR (true",
		"{}.tenant_id = :tenant_id) OR ({}.id > 0",
	} {
		p := tenantPolicy()
		p.Predicate = pred
		diags := Validate(postgres.Profile{}, postgres.Frontend{}, []Policy{p}, "sqletch.yaml")
		if len(diags) != 1 || diags[0].Code != diagnostics.CodePolicyInvalid ||
			!strings.Contains(diags[0].Message, "unbalanced parentheses") {
			t.Errorf("predicate %q: want one SQLETCH303 naming unbalanced parentheses, got %+v", pred, diags)
		}
	}
}

// A policy without a predicate is reported and the pass goes on: the
// defects of the policies after it are reported in the same run, each
// under its own name (an unnamed one by its position).
func TestValidate_EveryPolicyIsChecked(t *testing.T) {
	empty := tenantPolicy()
	empty.Predicate = " "
	unnamed := orgPolicy()
	unnamed.Name = ""
	unnamed.Tables = nil
	diags := Validate(postgres.Profile{}, postgres.Frontend{}, []Policy{empty, unnamed}, "sqletch.yaml")
	var first, second bool
	for _, d := range diags {
		if d.Code != diagnostics.CodePolicyInvalid {
			t.Fatalf("unexpected code: %+v", d)
		}
		if strings.HasPrefix(d.Message, "tenant_scope: a policy needs a predicate") {
			first = true
		}
		if strings.HasPrefix(d.Message, "policies[1]: a policy needs at least one designated table") {
			second = true
		}
	}
	if !first || !second {
		t.Fatalf("want the first policy's defect under its name and the second's under its position, got %+v", diags)
	}
}

// The same holds for the refusals that need another harness: a view
// read (SQLETCH134, catalog), a read in a non-maximal rendering, and
// SQLite's UPDATE OR REPLACE.
func TestEnforce_LaterPolicyStillJudged_OtherRefusals(t *testing.T) {
	t.Run("after a policy refused for a view read", func(t *testing.T) {
		q := scanOne(t, "-- name: Q :many\nSELECT r.id FROM recent_orders r JOIN users u ON u.id = r.id\n")
		diags := enforceViewsOn(t, q, viewCatalog(), tenantPolicy(), orgPolicy())
		if countCode(diags, diagnostics.CodePolicyViewRead) != 1 || !unscopedFor(diags, "org_scope") {
			t.Fatalf("want SQLETCH134 for tenant_scope and SQLETCH124 for org_scope, got %+v", diags)
		}
	})
	t.Run("after a policy refused for a non-maximal rendering", func(t *testing.T) {
		q := scanOne(t, "-- name: Q :many\nSELECT u.id FROM users u WHERE u.active\n"+
			"@choose(sort)\n@case(by_id)\nORDER BY u.id\n@case(by_orders)\n"+
			"ORDER BY (SELECT count(*) FROM orders o2 WHERE o2.user_id = u.id) DESC\n@end\n")
		diags := enforceOn(t, q, tenantPolicy(), orgPolicy())
		if !unscopedFor(diags, "tenant_scope") || !unscopedFor(diags, "org_scope") {
			t.Fatalf("want SQLETCH124 for both policies, got %+v", diags)
		}
	})
	t.Run("after a policy refused for UPDATE OR REPLACE", func(t *testing.T) {
		org := Policy{Name: "org", Tables: []string{"users"}, Predicate: "{}.org_id = 1"}
		q := sqliteKit.scan(t, "UPDATE OR REPLACE orders SET slug = :slug FROM users AS u WHERE u.id = orders.id AND orders.tenant_id = 1")
		diags := sqliteKit.enforce(t, q, literalTenant(), org)
		if !unscopedFor(diags, "tenant") || !unscopedFor(diags, "org") {
			t.Fatalf("want SQLETCH124 for both policies, got %+v", diags)
		}
	})
}
