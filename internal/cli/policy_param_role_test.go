package cli

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/moznion/go-sqletch/internal/diagnostics"
)

const policyParamRoleYAML = sqliteDollarYAML + `policies:
  - name: tenant_scope
    tables: [orders]
    predicate: "{}.tenant_id = :tid"
    param:
      name: tid
      type: integer
`

const policyParamRoleSchema = "CREATE TABLE orders (id INTEGER PRIMARY KEY, tenant_id INTEGER NOT NULL, acc_id INTEGER);\n"

// R9 (SQLETCH120) judges the unwoven template, so it cannot see the
// scalar bind a policy weaves: an @in list named like the policy
// parameter would feed the whole slice to the woven conjunct. The
// weaver refuses the query (design 14 §11.4); without the policy the
// same shape is legal.
func TestRun_PolicyParamSharedWithInListIsRefused(t *testing.T) {
	query := "-- name: InTid :many\n-- @param tid: integer\nSELECT o.id FROM orders AS o WHERE o.id @in(:tid) ORDER BY o.id LIMIT 10;\n"
	for _, tc := range []struct {
		name, yaml string
		want       diagnostics.Code
	}{
		{"with the policy", policyParamRoleYAML, diagnostics.CodePolicyUnweavable},
		{"without the policy", sqliteDollarYAML, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := writeOfflineProject(t, map[string]string{
				"sqletch.yaml":  tc.yaml,
				"db/schema.sql": policyParamRoleSchema,
				"queries/q.sql": query,
			})
			res, err := Run(context.Background(), cfg, ModeGenerate, RunOptions{})
			if err != nil {
				t.Fatal(err)
			}
			if tc.want == "" {
				if diagnostics.HasErrors(res.Diags) {
					t.Fatalf("diagnostics: %+v", res.Diags)
				}
				return
			}
			if !hasCode(res.Diags, tc.want) {
				t.Fatalf("want %s, got %+v", tc.want, res.Diags)
			}
			if _, err := os.Stat(filepath.Join(cfg.Dir, "gen", "in_tid.sql.gen.go")); err == nil {
				t.Errorf("a refused query must not be generated")
			}
		})
	}
}

// A value parameter that writes a nullable column is Option[T] (design
// 20) only while no policy binds it: the tenant value is a required
// scalar, and None would compare the scoping column to NULL.
func TestRun_PolicyParamIsNeverNullable(t *testing.T) {
	query := "-- name: SetAcc :exec\n-- @param tid: integer\n-- @param id: integer\nUPDATE orders SET acc_id = :tid WHERE id = :id;\n"
	for _, tc := range []struct {
		name, yaml, want, not string
	}{
		{"with the policy", policyParamRoleYAML, "Tid int64", "optional.Option"},
		{"without the policy", sqliteDollarYAML, "Tid optional.Option[int64]", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := writeOfflineProject(t, map[string]string{
				"sqletch.yaml":  tc.yaml,
				"db/schema.sql": policyParamRoleSchema,
				"queries/q.sql": query,
			})
			res, err := Run(context.Background(), cfg, ModeGenerate, RunOptions{})
			if err != nil {
				t.Fatal(err)
			}
			if diagnostics.HasErrors(res.Diags) {
				t.Fatalf("diagnostics: %+v", res.Diags)
			}
			b, err := os.ReadFile(filepath.Join(cfg.Dir, "gen", "set_acc.sql.gen.go"))
			if err != nil {
				t.Fatal(err)
			}
			src := strings.Join(strings.Fields(string(b)), " ")
			if !strings.Contains(src, tc.want) {
				t.Errorf("generated code lacks %q:\n%s", tc.want, b)
			}
			if tc.not != "" && strings.Contains(src, tc.not) {
				t.Errorf("generated code must not contain %q:\n%s", tc.not, b)
			}
			if tc.not != "" && !strings.Contains(src, "(orders.tenant_id = :tid)") {
				t.Errorf("the policy conjunct was not woven:\n%s", b)
			}
		})
	}
}
