package policy

import (
	"testing"

	"github.com/moznion/go-sqletch/internal/diagnostics"
)

// A nested query the lexical core scan cannot parse has no core (design
// 14 §14.3). Here the scan does not know a U&"…" name in a WITH list; the
// enclosing core reads only the derived table, whose output column
// `tenant_id` is the parameter itself, so its WHERE filters nothing.
func TestNestedQueryOutsideTheLexicalGrammar(t *testing.T) {
	for _, body := range []string{
		`SELECT o.s FROM (WITH U&"r" AS (SELECT 1 AS a) SELECT o.s, :tenant_id::bigint AS tenant_id FROM orders AS o) AS o WHERE o.tenant_id = :tenant_id`,
		`SELECT o.s FROM (WITH U&"r" AS (SELECT 1 AS a) SELECT o.s, :tenant_id::bigint AS tenant_id FROM orders AS o) AS o WHERE (o.tenant_id = :tenant_id)`,
		`SELECT o.s FROM (WITH U&"r" AS (SELECT 1 AS a) SELECT o.s FROM orders AS o) AS o`,
		`SELECT o.s FROM (WITH U&"r" AS (SELECT 1 AS a) SELECT o.s FROM orders AS o UNION ALL SELECT '') AS o, users AS u`,
	} {
		src := "-- name: Q :many\n" + body + "\n"
		res := weaveOne(t, src, tenantPolicy())
		if len(res.Diags) != 1 || res.Diags[0].Code != diagnostics.CodePolicyUnweavable {
			t.Errorf("%s\nWeave: %+v, want one SQLETCH125", body, res.Diags)
		}
		if diags := enforceOn(t, scanOne(t, src), tenantPolicy()); len(diags) != 1 || diags[0].Code != diagnostics.CodePolicyUnscoped {
			t.Errorf("%s\nEnforce: %+v, want one SQLETCH124", body, diags)
		}
	}
}

// A query nested in an unreadable one is a core of its own, and a
// readable neighbour is woven as before.
func TestNestedQueryBesideAnUnreadableOne(t *testing.T) {
	for _, tc := range []struct{ body, want string }{
		{
			`SELECT d.a FROM (WITH U&"r" AS (SELECT 1 AS a) SELECT r.a FROM r WHERE r.a IN (SELECT o.id FROM orders AS o)) AS d`,
			`SELECT d.a FROM (WITH U&"r" AS (SELECT 1 AS a) SELECT r.a FROM r WHERE r.a IN (SELECT o.id FROM orders AS o WHERE (o.tenant_id = $1))) AS d`,
		},
		{
			`SELECT d.a FROM (WITH q AS (WITH U&"r" AS (SELECT 1 AS a) SELECT r.a FROM r WHERE r.a IN (SELECT o.id FROM orders AS o)) SELECT q.a FROM q) AS d`,
			`SELECT d.a FROM (WITH q AS (WITH U&"r" AS (SELECT 1 AS a) SELECT r.a FROM r WHERE r.a IN (SELECT o.id FROM orders AS o WHERE (o.tenant_id = $1))) SELECT q.a FROM q) AS d`,
		},
		{
			`SELECT d.a FROM (WITH U&"r" AS (SELECT 1 AS a) SELECT r.a FROM r) AS d, orders AS o`,
			`SELECT d.a FROM (WITH U&"r" AS (SELECT 1 AS a) SELECT r.a FROM r) AS d, orders AS o WHERE (o.tenant_id = $1)`,
		},
		{
			`SELECT o.s FROM (WITH "r" AS (SELECT 1 AS a) SELECT o.s FROM orders AS o) AS o`,
			`SELECT o.s FROM (WITH "r" AS (SELECT 1 AS a) SELECT o.s FROM orders AS o WHERE (o.tenant_id = $1)) AS o`,
		},
		{
			`SELECT o.s FROM ((SELECT 1 AS a) AS x JOIN orders AS o ON true)`,
			`SELECT o.s FROM ((SELECT 1 AS a) AS x JOIN orders AS o ON true) WHERE (o.tenant_id = $1)`,
		},
	} {
		res := weaveOne(t, "-- name: Q :many\n"+tc.body+"\n", tenantPolicy())
		noDiags(t, res)
		if got := renderSQL(t, res.Query); got != tc.want {
			t.Errorf("got:  %s\nwant: %s", got, tc.want)
		}
		if diags := enforceOn(t, res.Query, tenantPolicy()); len(diags) != 0 {
			t.Errorf("%s: Enforce: %+v", tc.body, diags)
		}
	}
}
