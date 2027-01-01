package policy

import (
	"strings"
	"testing"

	"github.com/moznion/go-sqletch/internal/diagnostics"
)

// On MySQL the weaver finds a null-extended relation's ON through the
// location the facade reads from the text. Each statement holds another
// word spelled like orders, or a form that hides the true one: the
// conjunct must still land in the ON that scopes orders. In the other ON
// it would only decide whether that join matches, and orders would return
// every tenant's rows.
func TestWeaveON_MySQLRelationLocation(t *testing.T) {
	cases := []struct{ name, from string }{ // <C> marks where the conjunct belongs
		{"swapped RIGHT JOIN", "acc x CROSS JOIN (orders o RIGHT JOIN acc p ON o.acc_id = p.id<C>) LEFT JOIN orders.items i ON i.acc_id = p.id"},
		{"column named from", "m RIGHT JOIN (b LEFT JOIN orders ON orders.b_id = b.id<C>) ON b.m_id = m.id"},
		{"derived table that starts with an operand", "users u JOIN ((SELECT 1 AS id, 1 AS n) UNION SELECT o.from, orders FROM stats o JOIN regions r ON r.id = o.region_id) d ON d.id = u.id LEFT JOIN orders o ON o.user_id = u.id<C>"},
		{"USE INDEX FOR ORDER BY", "tasks t USE INDEX FOR ORDER BY (ix), (products p LEFT JOIN orders o ON o.product_id = p.id<C>) LEFT JOIN products s ON s.id = p.id LEFT JOIN orders.items i ON i.product_id = p.id WHERE t.product_id = p.id"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			name := "o"
			if !strings.Contains(tc.from, "orders o ") {
				name = "orders"
			}
			body := "SELECT m.from, b.id, orders.secret FROM "
			conjunct := " AND (" + name + ".tenant_id = 1)"
			q := mysqlKit.scan(t, body+strings.ReplaceAll(tc.from, "<C>", ""))
			if ds := mysqlKit.enforce(t, q, literalTenant()); len(ds) != 1 || ds[0].Code != diagnostics.CodePolicyUnscoped {
				t.Errorf("unwoven: want exactly one SQLETCH124, got %+v", ds)
			}
			res := Weave(mysqlKit.profile, mysqlKit.fe, []Policy{literalTenant()}, q)
			if len(res.Diags) != 0 {
				t.Fatalf("diagnostics: %+v", res.Diags)
			}
			got, _ := mysqlKit.render(t, res.Query)
			if want := body + strings.ReplaceAll(tc.from, "<C>", conjunct); strings.TrimSpace(got) != want {
				t.Errorf("woven\n got: %s\nwant: %s", got, want)
			}
			if ds := mysqlKit.enforce(t, res.Query, literalTenant()); len(ds) != 0 {
				t.Errorf("enforcement rejects the woven output: %+v", ds)
			}
		})
	}
}

// The ON that scopes orders ends at the brace of the ODBC join. The ON
// reader refuses that (design 14 §11.13), and the weaver must not fall
// back on a later join.
func TestWeaveON_MySQLRelationLocation_ODBCJoin(t *testing.T) {
	q := mysqlKit.scan(t, "SELECT o.secret FROM acc p LEFT JOIN ({ OJ orders o LEFT JOIN acc y ON y.id = o.acc_id }, acc z) ON o.acc_id = p.id AND z.id = p.id LEFT JOIN orders.items i ON i.acc_id = p.id")
	res := Weave(mysqlKit.profile, mysqlKit.fe, []Policy{literalTenant()}, q)
	if len(res.Diags) != 1 || res.Diags[0].Code != diagnostics.CodePolicyUnweavable {
		got, _ := mysqlKit.render(t, res.Query)
		t.Errorf("want exactly one SQLETCH125, got %+v\nwoven: %s", res.Diags, got)
	}
	if ds := mysqlKit.enforce(t, q, literalTenant()); len(ds) != 1 || ds[0].Code != diagnostics.CodePolicyUnscoped {
		t.Errorf("want exactly one SQLETCH124, got %+v", ds)
	}
}
