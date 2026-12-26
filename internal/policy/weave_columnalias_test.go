package policy

import (
	"strings"
	"testing"

	"github.com/moznion/go-sqletch/internal/diagnostics"
	"github.com/moznion/go-sqletch/internal/dialect"
	"github.com/moznion/go-sqletch/internal/dialect/mysql"
	"github.com/moznion/go-sqletch/internal/dialect/sqlite"
)

// barePolicy has no `{}` placeholder: its column resolves by name alone.
func barePolicy() Policy {
	p := tenantPolicy()
	p.Predicate = "tenant_id = :tenant_id"
	return p
}

// columnAliasCases are designated occurrences whose columns a list
// renames. <C> is the slot of the scoping conjunct.
var columnAliasCases = []struct {
	name, body string
	bare       bool // judged under barePolicy
}{
	{name: "statement", body: "SELECT o.s FROM orders AS o(tenant_id, r, s) WHERE <C>"},
	{name: "statement, alias without AS", body: "SELECT o.s FROM orders o(tenant_id, r, s) WHERE <C>"},
	{name: "short list", body: "SELECT o.id FROM orders AS o(tenant_id) WHERE <C>"},
	{name: "list that keeps the policy column", body: "SELECT o.id FROM orders AS o(id, tenant_id) WHERE <C>"},
	{name: "quoted names", body: "SELECT o.s FROM orders AS o(\"tenant_id\", \"R\", s) WHERE <C>"},
	{name: "FROM ONLY", body: "SELECT o.s FROM ONLY orders AS o(tenant_id, r, s) WHERE <C>"},
	{name: "TABLESAMPLE", body: "SELECT o.s FROM orders AS o(tenant_id, r, s) TABLESAMPLE SYSTEM (50) WHERE <C>"},
	{name: "second relation of a join", body: "SELECT o.id FROM users u JOIN orders AS o(tenant_id, r, s) ON o.r = u.id WHERE <C>"},
	{name: "second designated relation of a self join", body: "SELECT o.r FROM orders AS x JOIN orders AS o(tenant_id, r, s) ON o.r = x.id WHERE x.tenant_id = :tenant_id AND <C>"},
	{name: "ON clause of a LEFT JOIN", body: "SELECT o.s FROM users u LEFT JOIN orders AS o(tenant_id, r, s) ON o.r = u.id AND <C>"},
	{name: "ON clause of a RIGHT JOIN", body: "SELECT o.s FROM orders AS o(tenant_id, r, s) RIGHT JOIN users u ON o.r = u.id AND <C>"},
	{name: "set-operation branch", body: "SELECT u.id FROM users u UNION ALL SELECT o.r FROM orders AS o(tenant_id, r, s) WHERE <C>"},
	{name: "CTE body", body: "WITH c AS (SELECT o.s FROM orders AS o(tenant_id, r, s) WHERE <C>) SELECT c.s FROM c"},
	{name: "FROM subquery", body: "SELECT d.s FROM (SELECT o.s FROM orders AS o(tenant_id, r, s) WHERE <C>) AS d"},
	{name: "LATERAL subquery", body: "SELECT d.s FROM users u, LATERAL (SELECT o.s FROM orders AS o(tenant_id, r, s) WHERE <C>) AS d"},
	{name: "EXISTS", body: "SELECT u.id FROM users u WHERE EXISTS (SELECT 1 FROM orders AS o(tenant_id, r, s) WHERE <C>)"},
	{name: "HAVING sublink", body: "SELECT count(*) FROM users u HAVING count(*) > (SELECT count(*) FROM orders AS o(tenant_id, r, s) WHERE <C>)"},
	{name: "UPDATE FROM", body: "UPDATE users AS u SET v = 1 FROM orders AS o(tenant_id, r, s) WHERE <C>"},
	{name: "DELETE USING", body: "DELETE FROM users AS u USING orders AS o(tenant_id, r, s) WHERE <C>"},
	{name: "join group with a list", body: "SELECT j.s FROM (orders AS o CROSS JOIN users AS u) AS j(tenant_id, r, s) WHERE <C>"},
	{name: "list on a group around the group", body: "SELECT j.s FROM ((orders AS o CROSS JOIN users AS u) AS g CROSS JOIN acc AS a) AS j(tenant_id, r, s) WHERE <C>"},
	{name: "reference to a CTE named like the table", body: "WITH orders AS (SELECT u.id, u.tenant_id FROM users AS u) SELECT o.r FROM orders AS o(tenant_id, r) WHERE <C>"},
	{name: "no placeholder, table list", body: "SELECT o.s FROM orders AS o(tenant_id, r, s) WHERE <C>", bare: true},
	{name: "no placeholder, join group list", body: "SELECT j.s FROM (orders AS o CROSS JOIN users AS u) AS j(tenant_id, r, s) WHERE <C>", bare: true},
}

// A column alias list renames the designated table's columns in order,
// so the predicate's column name may name another column (design 14
// §11.12). Weave refuses at every level and slot, and Enforce never
// credits a conjunct written there by hand.
func TestColumnAlias_Refused(t *testing.T) {
	for _, tc := range columnAliasCases {
		t.Run(tc.name, func(t *testing.T) {
			pol, conjunct := tenantPolicy(), "o.tenant_id = :tenant_id"
			if tc.bare {
				pol, conjunct = barePolicy(), "tenant_id = :tenant_id"
			}
			for _, slot := range []string{"TRUE", conjunct} {
				src := "-- name: Q :many\n" + strings.Replace(tc.body, "<C>", slot, 1) + "\n"
				q := scanOne(t, src)
				res := weaveOne(t, src, pol)
				if len(res.Diags) != 1 || res.Diags[0].Code != diagnostics.CodePolicyUnweavable {
					t.Fatalf("weave (%s): diags = %+v, want exactly one SQLETCH125", slot, res.Diags)
				}
				checkColumnAliasText(t, res.Diags[0])
				if res.Diags[0].Span == q.HeaderSpan {
					t.Errorf("weave (%s): diagnostic is not at the table reference", slot)
				}
				if renderSQL(t, res.Query) != renderSQL(t, q) {
					t.Errorf("a refused query must not be woven")
				}
				diags := enforceOn(t, q, pol)
				if len(diags) != 1 || diags[0].Code != diagnostics.CodePolicyUnscoped {
					t.Fatalf("enforce (%s): diags = %+v, want exactly one SQLETCH124", slot, diags)
				}
				checkColumnAliasText(t, diags[0])
			}
		})
	}
}

func checkColumnAliasText(t *testing.T, d diagnostics.Diagnostic) {
	t.Helper()
	if !strings.Contains(d.Message, "column alias list") {
		t.Errorf("message %q does not state the rule", d.Message)
	}
	if !strings.Contains(d.Hint, "rename the columns in the select list") || !strings.Contains(d.Hint, "@policy-optout: tenant_scope") {
		t.Errorf("hint %q does not show the rewrite and the opt-out", d.Hint)
	}
}

// A join group's alias hides the inner names as well, so for a group the
// hint has to drop the whole alias: dropping only its list would be
// refused again (§11.11). The rewrites the hints name must pass.
func TestColumnAlias_HintNamesAnAcceptedRewrite(t *testing.T) {
	const dropAlias = "drop the join group's alias"
	for _, tc := range []struct {
		name, body, rewrite string
		group               bool
	}{
		{
			name:    "list on the table",
			body:    "SELECT o.a FROM orders AS o(a, b)",
			rewrite: "SELECT o.id AS a FROM orders AS o",
		},
		{
			name:    "list on a join group",
			body:    "SELECT j.a FROM (orders AS o CROSS JOIN users AS u) AS j(a, b)",
			rewrite: "SELECT o.id AS a FROM (orders AS o CROSS JOIN users AS u)",
			group:   true,
		},
		{
			name:    "list on the table inside an aliased join group",
			body:    "SELECT j.a FROM (orders AS o(a, b) CROSS JOIN users AS u) AS j",
			rewrite: "SELECT o.id AS a FROM (orders AS o CROSS JOIN users AS u)",
			group:   true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			src := "-- name: Q :many\n" + tc.body + "\n"
			res := weaveOne(t, src, tenantPolicy())
			diags := append(res.Diags, enforceOn(t, scanOne(t, src), tenantPolicy())...)
			if len(diags) != 2 {
				t.Fatalf("diags = %+v, want one SQLETCH125 and one SQLETCH124", diags)
			}
			for _, d := range diags {
				checkColumnAliasText(t, d)
				if got := strings.Contains(d.Hint, dropAlias); got != tc.group {
					t.Errorf("%s: hint %q names the group's alias: %v, want %v", d.Code, d.Hint, got, tc.group)
				}
			}
			res = weaveOne(t, "-- name: Q :many\n"+tc.rewrite+"\n", tenantPolicy())
			noDiags(t, res)
			if diags := enforceOn(t, res.Query, tenantPolicy()); len(diags) != 0 {
				t.Errorf("enforcement rejects the rewrite: %+v", diags)
			}
		})
	}
}

// What the rule leaves alone.
func TestColumnAlias_Unaffected(t *testing.T) {
	selectOnly := tenantPolicy()
	selectOnly.Kinds = []dialect.StmtKind{dialect.StmtSelect}
	for _, tc := range []struct {
		name, body, want string
		pol              Policy
	}{
		{
			name: "no list",
			body: "SELECT o.id FROM orders AS o",
			want: "SELECT o.id FROM orders AS o WHERE (o.tenant_id = $1)",
			pol:  tenantPolicy(),
		},
		{
			name: "undesignated relation with a list",
			body: "SELECT o.id FROM orders AS o JOIN users AS u(tenant_id, x) ON u.x = o.id",
			want: "SELECT o.id FROM orders AS o JOIN users AS u(tenant_id, x) ON u.x = o.id WHERE (o.tenant_id = $1)",
			pol:  tenantPolicy(),
		},
		{
			name: "only an undesignated relation",
			body: "SELECT u.x FROM users AS u(tenant_id, x)",
			want: "SELECT u.x FROM users AS u(tenant_id, x)",
			pol:  tenantPolicy(),
		},
		{
			name: "join group with a list beside the table",
			body: "SELECT o.id FROM orders AS o JOIN (users u CROSS JOIN acc a) AS j(tenant_id, x) ON j.x = o.id",
			want: "SELECT o.id FROM orders AS o JOIN (users u CROSS JOIN acc a) AS j(tenant_id, x) ON j.x = o.id WHERE (o.tenant_id = $1)",
			pol:  tenantPolicy(),
		},
		{
			name: "derived table with a list",
			body: "SELECT d.r FROM (SELECT o.id, o.tenant_id FROM orders AS o) AS d(tenant_id, r)",
			want: "SELECT d.r FROM (SELECT o.id, o.tenant_id FROM orders AS o WHERE (o.tenant_id = $1)) AS d(tenant_id, r)",
			pol:  tenantPolicy(),
		},
		{
			name: "CTE definition with a list",
			body: "WITH c(tenant_id, r) AS (SELECT o.id, o.tenant_id FROM orders AS o) SELECT c.r FROM c",
			want: "WITH c(tenant_id, r) AS (SELECT o.id, o.tenant_id FROM orders AS o WHERE (o.tenant_id = $1)) SELECT c.r FROM c",
			pol:  tenantPolicy(),
		},
		{
			name: "CTE reference with a list",
			body: "WITH c AS (SELECT o.id, o.tenant_id FROM orders AS o) SELECT x.r FROM c AS x(tenant_id, r)",
			want: "WITH c AS (SELECT o.id, o.tenant_id FROM orders AS o WHERE (o.tenant_id = $1)) SELECT x.r FROM c AS x(tenant_id, r)",
			pol:  tenantPolicy(),
		},
		{
			name: "table function with a list",
			body: "SELECT o.id FROM orders AS o CROSS JOIN LATERAL generate_series(1, o.n) AS g(tenant_id)",
			want: "SELECT o.id FROM orders AS o CROSS JOIN LATERAL generate_series(1, o.n) AS g(tenant_id) WHERE (o.tenant_id = $1)",
			pol:  tenantPolicy(),
		},
		{
			name: "statement kind the policy does not cover",
			body: "DELETE FROM users AS u USING orders AS o(tenant_id, r) WHERE o.r = u.id",
			want: "DELETE FROM users AS u USING orders AS o(tenant_id, r) WHERE o.r = u.id",
			pol:  selectOnly,
		},
		{
			name: "opt-out",
			body: "-- @policy-optout: tenant_scope (admin report)\nSELECT o.r FROM orders AS o(tenant_id, r)",
			want: "SELECT o.r FROM orders AS o(tenant_id, r)",
			pol:  tenantPolicy(),
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			res := weaveOne(t, "-- name: Q :many\n"+tc.body+"\n", tc.pol)
			noDiags(t, res)
			if got := renderSQL(t, res.Query); !strings.HasSuffix(got, tc.want) {
				t.Errorf("woven rendering:\n got: %s\nwant: %s", got, tc.want)
			}
			if diags := enforceOn(t, res.Query, tc.pol); len(diags) != 0 {
				t.Errorf("enforcement rejects the weaver's own output: %+v", diags)
			}
		})
	}
}

// A designated read in a table function's argument sits in a position
// that is not woven, with or without a list.
func TestColumnAlias_TableFunctionArgumentIsHiddenRead(t *testing.T) {
	res := weaveOne(t, "-- name: Q :many\nSELECT g.tenant_id FROM generate_series(1, (SELECT count(*) FROM orders)) AS g(tenant_id)\n", tenantPolicy())
	if len(res.Diags) != 1 || res.Diags[0].Code != diagnostics.CodePolicyUnweavable {
		t.Fatalf("diags = %+v, want exactly one SQLETCH125", res.Diags)
	}
}

// The rule is keyed on PostgreSQL's facade alone because the other two
// parsers accept a column alias list on no table.
func TestColumnAlias_OtherDialectsRejectTableLists(t *testing.T) {
	for name, fe := range map[string]dialect.Frontend{"mysql": mysql.Frontend{}, "sqlite": sqlite.Frontend{}} {
		if _, err := fe.Parse("SELECT o.id FROM orders AS o"); err != nil {
			t.Errorf("%s: control query: %v", name, err)
		}
		for _, sql := range []string{
			"SELECT o.id FROM orders AS o(tenant_id, id)",
			"SELECT o.id FROM orders o(tenant_id, id)",
			"SELECT o.id FROM orders AS o (tenant_id)",
			"SELECT o.id FROM users u JOIN orders AS o(tenant_id, id) ON o.id = u.id",
			"SELECT 1 FROM (orders o JOIN users u ON u.id = o.id) AS j(tenant_id, id)",
		} {
			if _, err := fe.Parse(sql); err == nil {
				t.Errorf("%s accepts %s", name, sql)
			}
		}
	}
}
