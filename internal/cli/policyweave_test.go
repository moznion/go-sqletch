package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/moznion/go-sqletch/internal/ast"
	"github.com/moznion/go-sqletch/internal/config"
	"github.com/moznion/go-sqletch/internal/diagnostics"
	"github.com/moznion/go-sqletch/internal/dialect"
	"github.com/moznion/go-sqletch/internal/dialect/postgres"
	"github.com/moznion/go-sqletch/internal/policy"
	"github.com/moznion/go-sqletch/internal/template"
)

const policyProjectYAML = `version: 1
dialect: postgres
server_version: "16"
schema:
  files: [db/schema.sql]
targets:
  - queries: [queries/*.sql]
    output:
      package: gen
      path: gen
policies:
  - name: tenant_scope
    tables: [orders]
    predicate: "{}.tenant_id = :tenant_id"
    param:
      name: tenant_id
      type: bigint
`

// The OfflineChecker weaves exactly like the pipeline (§11.5: one
// shared scanChecks); the woven template and its renderings carry the
// policy conjunct.
func TestOffline_PolicyWeaves(t *testing.T) {
	cfg := writeOfflineProject(t, map[string]string{
		"sqletch.yaml":       policyProjectYAML,
		"db/schema.sql":      "CREATE TABLE orders (id bigint NOT NULL, tenant_id bigint NOT NULL, status text);",
		"queries/orders.sql": "-- name: ListOrders :many\nSELECT id FROM orders WHERE status = :status;\n",
	})
	c := NewOfflineChecker(cfg)
	res, err := c.Check(nil)
	if err != nil {
		t.Fatal(err)
	}
	path := cfg.Abs("queries/orders.sql")
	if diags := res.Diags[path]; len(diags) != 0 {
		t.Fatalf("unexpected diagnostics: %+v", diags)
	}
	m := c.memo[path]
	wq := m.wovenq["ListOrders"]
	if wq == nil {
		t.Fatal("no woven template memoized")
	}
	r, err := ast.Render(c.drv.profile, wq, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(r.SQL, "(orders.tenant_id = $1) AND") {
		t.Errorf("woven rendering lacks the policy conjunct:\n%s", r.SQL)
	}
	if rs := m.rends["ListOrders"]; len(rs) == 0 || rs[0].SQL != r.SQL {
		t.Errorf("memoized renderings are not of the woven template")
	}
}

// A set operation is woven branch by branch (design 14 §13) through
// the shared scanChecks, and the woven statement passes R1 like any
// other — on both dialects that admit top-level set operations.
func TestOffline_PolicyWeavesSetOperationBranches(t *testing.T) {
	for _, tc := range []struct {
		dialect, want string
	}{
		{"postgres", "SELECT id FROM orders WHERE (orders.tenant_id = $1) AND status = $2 UNION ALL SELECT id FROM u UNION ALL (SELECT o.id FROM orders o WHERE (o.tenant_id = $1) LIMIT 1)"},
		{"sqlite", "SELECT id FROM orders WHERE (orders.tenant_id = ?) AND status = ? UNION ALL SELECT id FROM u UNION ALL SELECT o.id FROM orders o WHERE (o.tenant_id = ?)"},
	} {
		t.Run(tc.dialect, func(t *testing.T) {
			q := "SELECT id FROM orders WHERE status = :status UNION ALL SELECT id FROM u UNION ALL (SELECT o.id FROM orders o LIMIT 1)"
			yaml := strings.Replace(policyProjectYAML, "dialect: postgres", "dialect: "+tc.dialect, 1)
			if tc.dialect == "sqlite" {
				// SQLite has no parenthesized compound operands.
				q = "SELECT id FROM orders WHERE status = :status UNION ALL SELECT id FROM u UNION ALL SELECT o.id FROM orders o"
				yaml = strings.Replace(yaml, `server_version: "16"`, `server_version: "3"`, 1)
				yaml = strings.Replace(yaml, "type: bigint", "type: integer", 1)
			}
			cfg := writeOfflineProject(t, map[string]string{
				"sqletch.yaml":       yaml,
				"db/schema.sql":      "CREATE TABLE orders (id bigint NOT NULL, tenant_id bigint NOT NULL, status text);\nCREATE TABLE u (id bigint NOT NULL);",
				"queries/orders.sql": "-- name: ListOrders :many\n-- @param status: text\n" + q + ";\n",
			})
			c := NewOfflineChecker(cfg)
			res, err := c.Check(nil)
			if err != nil {
				t.Fatal(err)
			}
			path := cfg.Abs("queries/orders.sql")
			if diags := res.Diags[path]; len(diags) != 0 {
				t.Fatalf("unexpected diagnostics: %+v", diags)
			}
			rs := c.memo[path].rends["ListOrders"]
			if len(rs) == 0 {
				t.Fatal("no renderings memoized")
			}
			if got := rs[0].SQL; !strings.Contains(got, tc.want+";") {
				t.Errorf("woven rendering:\n got: %s\nwant: %s;", got, tc.want)
			}
		})
	}
}

func TestOffline_PolicyUnweavableIsDiagnosed(t *testing.T) {
	// A USING join on the null-extended side has no ON expression to
	// extend (a plain ON join would be woven there, design 14 §D2(a)).
	cfg := writeOfflineProject(t, map[string]string{
		"sqletch.yaml": policyProjectYAML,
		"queries/leaky.sql": "-- name: Leaky :many\n" +
			"SELECT u.id FROM u LEFT JOIN orders USING (id) WHERE u.name = :name;\n",
	})
	res, err := NewOfflineChecker(cfg).Check(nil)
	if err != nil {
		t.Fatal(err)
	}
	path := cfg.Abs("queries/leaky.sql")
	found := false
	for _, d := range res.Diags[path] {
		if d.Code == diagnostics.CodePolicyUnweavable {
			found = true
		}
	}
	if !found {
		t.Errorf("no SQLETCH125 for the nullable-side USING join: %+v", res.Diags[path])
	}
}

// SQLite reads `x IN t()` as the table t, so a policy on t must refuse it
// exactly like `x IN t`; it used to generate the query unscoped.
func TestOffline_PolicyRefusesSQLiteInTableOperand(t *testing.T) {
	for _, operand := range []string{"orders", "orders()", "main.orders()"} {
		for _, op := range []string{"IN", "NOT IN"} {
			t.Run(op+" "+operand, func(t *testing.T) {
				cfg := writeOfflineProject(t, map[string]string{
					"sqletch.yaml": strings.NewReplacer("dialect: postgres", "dialect: sqlite", `"16"`, `"3"`).Replace(policyProjectYAML),
					"queries/q.sql": "-- name: Leaky :many\n" +
						"SELECT u.id FROM u WHERE u.id " + op + " " + operand + ";\n",
				})
				res, err := NewOfflineChecker(cfg).Check(nil)
				if err != nil {
					t.Fatal(err)
				}
				diags := res.Diags[cfg.Abs("queries/q.sql")]
				if !slices.ContainsFunc(diags, func(d diagnostics.Diagnostic) bool {
					return d.Code == diagnostics.CodePolicyUnweavable
				}) {
					t.Errorf("no SQLETCH125: %+v", diags)
				}
			})
		}
	}
}

// A broken policy degrades the checker to unwoven analysis and pins
// SQLETCH303 on the config file — never a crash, never half-woven
// output.
func TestOffline_BrokenPolicyDegrades(t *testing.T) {
	broken := strings.Replace(policyProjectYAML,
		`predicate: "{}.tenant_id = :tenant_id"`,
		`predicate: "ORDER BY oops"`, 1)
	cfg := writeOfflineProject(t, map[string]string{
		"sqletch.yaml":       broken,
		"queries/orders.sql": "-- name: ListOrders :many\nSELECT id FROM orders WHERE id = :id;\n",
	})
	c := NewOfflineChecker(cfg)
	res, err := c.Check(nil)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, d := range res.Diags[cfg.Path] {
		if d.Code == diagnostics.CodePolicyInvalid {
			found = true
		}
	}
	if !found {
		t.Fatalf("no SQLETCH303 against the config: %+v", res.Diags)
	}
	path := cfg.Abs("queries/orders.sql")
	m := c.memo[path]
	wq := m.wovenq["ListOrders"]
	r, err := ast.Render(c.drv.profile, wq, nil)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(r.SQL, "tenant_id") {
		t.Errorf("query was woven despite a broken policy set:\n%s", r.SQL)
	}
}

// Enforcement runs inside resolvedChecks — the single catalog-
// dependent pass shared by pipeline.Run and the LSP's OfflineChecker —
// so policy violations appear wherever that pass runs.
func TestResolvedChecks_PolicyEnforcement(t *testing.T) {
	drv := driverFor(config.Config{Dialect: "postgres"})
	pols, polDiags := compilePolicies(drv, config.Config{
		Path: "sqletch.yaml",
		Policies: []config.Policy{{
			Name: "user_scope", Tables: []string{"users"},
			Predicate: "{}.id = :self_id",
			Param:     config.PolicyParam{Name: "self_id", Type: "bigint"},
		}},
	})
	if len(polDiags) != 0 {
		t.Fatalf("policy set must validate: %+v", polDiags)
	}

	// An UNWOVEN template reaching the pass (the weaver-regression
	// stand-in) must be caught by SQLETCH124.
	src := "-- name: Q :many\nSELECT u.id FROM users AS u WHERE u.status = :status;\n"
	file, diags := template.NewScanner(drv.profile).ScanFile("t.sql", []byte(src))
	if diagnostics.HasErrors(diags) {
		t.Fatal(diags)
	}
	rs, err := ast.Renderings(drv.profile, file.Queries[0])
	if err != nil {
		t.Fatal(err)
	}
	descs := make([]dialect.Desc, len(rs))
	for i := range rs {
		descs[i] = dialect.Desc{
			Params:  []dialect.TypeRef{{OID: 1043, Name: "varchar"}},
			Columns: []dialect.ColumnDesc{{Name: "id", Type: dialect.TypeRef{OID: 20, Name: "int8"}, SrcRel: 101, SrcAtt: 1}},
		}
	}
	_, d, err := resolvedChecks(drv, "postgres", pols, file.Queries[0], rs, descs, policy.NewCatalogRelations(drv.profile, hintCatalog()), nil, false)
	if err != nil {
		t.Fatal(err)
	}
	if found := findCode(d, diagnostics.CodePolicyUnscoped); found == nil {
		t.Errorf("no SQLETCH124 from the shared pass: %+v", d)
	}
}

// An opt-out for a policy that applies only through a view is not in
// the weaver's record (the weaver has no catalog); the explain report
// must still list it, or a CI check of the opt-out set misses it.
func TestPolicyCoverageOf_ViewOptOut(t *testing.T) {
	cq := &compiledQuery{
		q: &template.QueryTemplate{PolicyOptOuts: []template.PolicyOptOut{
			{Policy: "soft_delete", Reason: "recorded by the weaver"},
			{Policy: "tenant_scope", Reason: "all-tenant report"},
		}},
		woven: []policy.WovenPolicy{{Policy: &policy.Policy{Name: "soft_delete"}, OptedOut: true, OptOutReason: "recorded by the weaver"}},
	}
	want := []policyCoverage{
		{Name: "soft_delete", Status: "opted_out", Reason: "recorded by the weaver"},
		{Name: "tenant_scope", Status: "opted_out", Reason: "all-tenant report"},
	}
	if got := policyCoverageOf(cq); !reflect.DeepEqual(got, want) {
		t.Errorf("coverage %+v, want %+v", got, want)
	}
}

// The explain report carries per-query policy coverage in both forms
// (§6.3): status and conjuncts for woven, reason for opted out.
func TestExplain_PolicyCoverage(t *testing.T) {
	d := explainData{
		Name:       "Q",
		ShapeCount: "1",
		Policies: []policyCoverage{
			{Name: "tenant_scope", Status: "woven", Conjuncts: []string{"o.tenant_id = :tenant_id"}},
			{Name: "soft_delete", Status: "opted_out", Reason: "backfill"},
		},
	}
	var b strings.Builder
	printExplain(&b, postgres.Profile{}, d)
	out := b.String()
	if !strings.Contains(out, "tenant_scope: woven (o.tenant_id = :tenant_id)") ||
		!strings.Contains(out, "soft_delete: opted out (backfill)") {
		t.Errorf("explain text lacks policy coverage:\n%s", out)
	}

	enc, err := json.Marshal(d)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(enc), `"policies":[{"name":"tenant_scope","status":"woven"`) {
		t.Errorf("explain JSON lacks the policies array:\n%s", enc)
	}
}

// R6 runs on the UNWOVEN template: a policy must never make an
// all-optional WHERE valid — template validity cannot depend on
// configuration (design 14 §4.2).
func TestOffline_AnchorRuleIsConfigIndependent(t *testing.T) {
	cfg := writeOfflineProject(t, map[string]string{
		"sqletch.yaml": policyProjectYAML,
		"queries/orders.sql": "-- name: Anchorless :many\n" +
			"SELECT id FROM orders WHERE\n@if-present(s)\nAND status = :s\n@endif\n;\n",
	})
	res, err := NewOfflineChecker(cfg).Check(nil)
	if err != nil {
		t.Fatal(err)
	}
	path := cfg.Abs("queries/orders.sql")
	found := false
	for _, d := range res.Diags[path] {
		if d.Code == diagnostics.CodeUnanchoredClause {
			found = true
		}
	}
	if !found {
		t.Errorf("SQLETCH113 suppressed by the policy: %+v", res.Diags[path])
	}
}

// `explain --enumerate` is downstream of the weave (design 14 §2), so
// every shape it prints must carry the policy conjunct. Printing the
// scanned template's rendering instead would show the unscoped form of
// a query the compiler scopes — the exact statement this surface
// exists to rule out.
func TestExplainEnumerate_WeavesPolicies(t *testing.T) {
	cfg := writeOfflineProject(t, map[string]string{
		"sqletch.yaml":  policyProjectYAML,
		"db/schema.sql": "CREATE TABLE u (id bigint NOT NULL);\nCREATE TABLE orders (id bigint NOT NULL, tenant_id bigint NOT NULL, status text);",
		"queries/orders.sql": "-- name: ListOrders :many\n" +
			"SELECT id FROM orders WHERE status = :status;\n\n" +
			"-- name: WithOrders :many\n" +
			"SELECT u.id FROM u LEFT JOIN orders AS o ON o.id = u.id;\n",
	})
	var out, errW bytes.Buffer
	if code := Explain(context.Background(), cfg.Path, nil, ExplainOptions{Enumerate: true}, &out, &errW); code != ExitOK {
		t.Fatalf("exit %d\n%s", code, errW.String())
	}
	got := out.String()
	// The WHERE-append form, and the ON-clause form for the
	// null-extended side (D2a): both are the weaver's output, so both
	// must reach the printed shape.
	for _, want := range []string{
		"(orders.tenant_id = $1) AND status = $2",
		"ON o.id = u.id AND (o.tenant_id = $1)",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("enumerated shape is not the woven SQL, missing %q:\n%s", want, got)
		}
	}
}

// A policy set that does not validate disables every policy for the
// run (design 14 §D4), so enumerating past it would print unscoped SQL
// with a warning attached. Refuse instead, as generate and check do.
func TestExplainEnumerate_BrokenPolicySetRefuses(t *testing.T) {
	broken := strings.Replace(policyProjectYAML,
		`predicate: "{}.tenant_id = :tenant_id"`,
		`predicate: "ORDER BY oops"`, 1)
	cfg := writeOfflineProject(t, map[string]string{
		"sqletch.yaml":       broken,
		"db/schema.sql":      "CREATE TABLE orders (id bigint NOT NULL, tenant_id bigint NOT NULL);",
		"queries/orders.sql": "-- name: ListOrders :many\nSELECT id FROM orders WHERE id = :id;\n",
	})
	var out, errW bytes.Buffer
	code := Explain(context.Background(), cfg.Path, nil, ExplainOptions{Enumerate: true}, &out, &errW)
	if code != ExitDiagnostics {
		t.Fatalf("exit %d, want %d\n%s", code, ExitDiagnostics, errW.String())
	}
	if !strings.Contains(errW.String(), string(diagnostics.CodePolicyInvalid)) {
		t.Errorf("no %s against the config:\n%s", diagnostics.CodePolicyInvalid, errW.String())
	}
	if out.Len() != 0 {
		t.Errorf("unscoped SQL printed despite a broken policy set:\n%s", out.String())
	}
}

// A query the weaver cannot scope (SQLETCH125) is a build failure, so
// the enumeration that shows its unscoped shapes must fail too — the
// shape cap stays a warning, this does not.
func TestExplainEnumerate_UnweavableFails(t *testing.T) {
	cfg := writeOfflineProject(t, map[string]string{
		"sqletch.yaml":  policyProjectYAML,
		"db/schema.sql": "CREATE TABLE u (id bigint NOT NULL);\nCREATE TABLE orders (id bigint NOT NULL, tenant_id bigint NOT NULL);",
		"queries/leaky.sql": "-- name: Leaky :many\n" +
			"SELECT u.id FROM u LEFT JOIN orders USING (id) WHERE u.id = :id;\n",
	})
	var out, errW bytes.Buffer
	code := Explain(context.Background(), cfg.Path, nil, ExplainOptions{Enumerate: true}, &out, &errW)
	if code != ExitDiagnostics {
		t.Fatalf("exit %d, want %d\n%s", code, ExitDiagnostics, errW.String())
	}
	if !strings.Contains(errW.String(), string(diagnostics.CodePolicyUnweavable)) {
		t.Errorf("no %s on stderr:\n%s", diagnostics.CodePolicyUnweavable, errW.String())
	}
}

// wovenTemplates is the seam `--enumerate` and `--analyze` share, so
// the plans `--analyze` prints come from the woven SQL too: a scoped
// query's plan is not its unscoped text's plan, and the unscoped text
// is never executed. (--analyze itself needs a live planner; the devdb
// suite runs it.)
func TestWovenTemplates_IsTheSharedAnalyzeSeam(t *testing.T) {
	cfg := writeOfflineProject(t, map[string]string{
		"sqletch.yaml":       policyProjectYAML,
		"db/schema.sql":      "CREATE TABLE orders (id bigint NOT NULL, tenant_id bigint NOT NULL, status text);",
		"queries/orders.sql": "-- name: ListOrders :many\nSELECT id FROM orders WHERE status = :status;\n",
	})
	var errW bytes.Buffer
	drv := driverFor(cfg)
	queries, res, code, ok := wovenTemplates(cfg, drv, []string{"ListOrders"}, true, &errW)
	if !ok || code != ExitOK {
		t.Fatalf("exit %d ok=%v\n%s", code, ok, errW.String())
	}
	if len(queries) != 1 {
		t.Fatalf("queries = %d, want the one named", len(queries))
	}
	if len(res.Diags) != 0 {
		t.Errorf("unexpected diagnostics: %+v", res.Diags)
	}
	r, err := ast.Render(drv.profile, queries[0], nil)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(r.SQL, "(orders.tenant_id = $1)") {
		t.Errorf("the shared seam returned an unwoven template:\n%s", r.SQL)
	}
}
