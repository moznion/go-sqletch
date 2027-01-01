package cli

import (
	"context"
	"strings"
	"testing"

	"github.com/moznion/go-sqletch/internal/diagnostics"
)

// A query scoped by two policies has one argument for a parameter name
// they share, so their declared types must have one Go type. Otherwise the
// second predicate would compare its column with a value of the first
// policy's type (MySQL then converts the column's strings to numbers).
func TestRun_PoliciesSharingAParameterNameMustAgreeOnItsType(t *testing.T) {
	const join = "SELECT o.id FROM orders AS o JOIN docs AS d ON d.id = o.id ORDER BY o.id LIMIT 10;\n"
	for _, tc := range []struct {
		name, first, second, query string
		want                       int
	}{
		{"other Go type", "integer", "text", join, 1},
		{"other Go type, other order", "text", "integer", join, 1},
		{"one Go type", "integer", "bigint", join, 0},
		{"second policy opted out", "integer", "text", "-- @policy-optout: docs_scope (shared)\n" + join, 0},
		{"one policy applies", "integer", "text", "SELECT o.id FROM orders AS o ORDER BY o.id LIMIT 10;\n", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pol := func(name, table, typ string) string {
				return "  - name: " + name + "\n    tables: [" + table + "]\n    predicate: \"{}.tenant_id = :tenant_id\"\n" +
					"    param:\n      name: tenant_id\n      type: " + typ + "\n"
			}
			cfg := writeOfflineProject(t, map[string]string{
				"sqletch.yaml": sqliteDollarYAML + "policies:\n" + pol("orders_scope", "orders", tc.first) + pol("docs_scope", "docs", tc.second),
				"db/schema.sql": "CREATE TABLE orders (id INTEGER PRIMARY KEY, tenant_id INTEGER NOT NULL);\n" +
					"CREATE TABLE docs (id INTEGER PRIMARY KEY, tenant_id TEXT NOT NULL);\n",
				"queries/q.sql": "-- name: ListOrders :many\n" + tc.query,
			})
			res, err := Run(context.Background(), cfg, ModeGenerate, RunOptions{})
			if err != nil {
				t.Fatal(err)
			}
			got := 0
			for _, d := range res.Diags {
				if d.Code == diagnostics.CodeNameCollision && strings.Contains(d.Message, `"docs_scope"`) {
					got++
				}
			}
			if got != tc.want || len(res.Diags) != tc.want {
				t.Errorf("want %d SQLETCH310 naming docs_scope, got %+v", tc.want, res.Diags)
			}
		})
	}
}
