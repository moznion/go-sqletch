package policy

import (
	"testing"

	"github.com/moznion/go-sqletch/internal/diagnostics"
)

// PostgreSQL accepts a reserved word as an output label. The WHERE
// readers used to open the clause at `AS where`, so policy text in the
// select list or the RETURNING list was credited as the conjunct and the
// statement ran for every tenant.
func TestLabelKeyword_IsNoClause(t *testing.T) {
	const mine = "true AND o.tenant_id = :tenant_id AND true AS mine"
	const mineOut = "true AND o.tenant_id = $1 AND true AS mine"
	cases := []struct{ name, sql, want string }{
		{
			"no WHERE",
			"SELECT o.id AS where, " + mine + " FROM orders o",
			"SELECT o.id AS where, " + mineOut + " FROM orders o WHERE (o.tenant_id = $1)",
		},
		{
			"a WHERE of its own",
			"SELECT o.id AS where, " + mine + " FROM orders o WHERE o.a OR o.b",
			"SELECT o.id AS where, " + mineOut + " FROM orders o WHERE (o.tenant_id = $1) AND (o.a OR o.b)",
		},
		{
			"a comment before the label",
			"SELECT o.id AS /* x */ where, " + mine + " FROM orders o",
			"SELECT o.id AS /* x */ where, " + mineOut + " FROM orders o WHERE (o.tenant_id = $1)",
		},
		{
			"UPDATE RETURNING",
			"UPDATE orders o SET v = 1 RETURNING o.id AS where, " + mine,
			"UPDATE orders o SET v = 1 WHERE (o.tenant_id = $1) RETURNING o.id AS where, " + mineOut,
		},
		{
			"DELETE RETURNING",
			"DELETE FROM orders o RETURNING o.id AS where, " + mine,
			"DELETE FROM orders o WHERE (o.tenant_id = $1) RETURNING o.id AS where, " + mineOut,
		},
		{
			"set-operation branch",
			"SELECT o.id AS where, " + mine + " FROM orders o UNION ALL SELECT a.id, true FROM acc a",
			"SELECT o.id AS where, " + mineOut + " FROM orders o WHERE (o.tenant_id = $1) UNION ALL SELECT a.id, true FROM acc a",
		},
		{
			"CTE body",
			"WITH d AS (SELECT o.id AS where, " + mine + " FROM orders o) SELECT d.where FROM d",
			"WITH d AS (SELECT o.id AS where, " + mineOut + " FROM orders o WHERE (o.tenant_id = $1)) SELECT d.where FROM d",
		},
		{
			"FROM subquery",
			"SELECT d.where FROM (SELECT o.id AS where, " + mine + " FROM orders o) AS d",
			"SELECT d.where FROM (SELECT o.id AS where, " + mineOut + " FROM orders o WHERE (o.tenant_id = $1)) AS d",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			src := "-- name: Q :many\n" + tc.sql + "\n"
			if ds := enforceOn(t, scanOne(t, src), tenantPolicy()); len(ds) != 1 || ds[0].Code != diagnostics.CodePolicyUnscoped {
				t.Errorf("unwoven: want exactly one SQLETCH124, got %+v", ds)
			}
			res := weaveOne(t, src, tenantPolicy())
			noDiags(t, res)
			if got := renderSQL(t, res.Query); got != tc.want {
				t.Errorf("woven\n got: %s\nwant: %s", got, tc.want)
			}
			if ds := enforceOn(t, res.Query, tenantPolicy()); len(ds) != 0 {
				t.Errorf("enforcement rejects the woven output: %+v", ds)
			}
		})
	}
}

// Other clause words as labels: the statement is still split and woven
// at its real clauses, and an `as` that is a name hides none of them.
func TestLabelKeyword_RealClausesAreFound(t *testing.T) {
	cases := []struct{ name, sql, want string }{
		{
			"labels union, from and group in a branch",
			"SELECT o.a AS union, o.b AS from, o.c AS group FROM orders o UNION SELECT 1, 2, 3",
			"SELECT o.a AS union, o.b AS from, o.c AS group FROM orders o WHERE (o.tenant_id = $1) UNION SELECT 1, 2, 3",
		},
		{
			"a column named as, then WHERE",
			"SELECT o.id FROM orders o JOIN acc a ON a.id = o.as WHERE o.a OR o.b",
			"SELECT o.id FROM orders o JOIN acc a ON a.id = o.as WHERE (o.tenant_id = $1) AND (o.a OR o.b)",
		},
		{
			"a label named as in a branch",
			"SELECT o.id AS as FROM orders o WHERE o.a OR o.b UNION SELECT 1",
			"SELECT o.id AS as FROM orders o WHERE (o.tenant_id = $1) AND (o.a OR o.b) UNION SELECT 1",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			res := weaveOne(t, "-- name: Q :many\n"+tc.sql+"\n", tenantPolicy())
			noDiags(t, res)
			if got := renderSQL(t, res.Query); got != tc.want {
				t.Errorf("woven\n got: %s\nwant: %s", got, tc.want)
			}
		})
	}
}
