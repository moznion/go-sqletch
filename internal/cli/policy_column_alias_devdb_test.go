//go:build devdb

package cli

import (
	"slices"
	"strings"
	"testing"

	"github.com/moznion/go-sqletch/internal/ast"
	"github.com/moznion/go-sqletch/internal/config"
	"github.com/moznion/go-sqletch/internal/diagnostics"
	"github.com/moznion/go-sqletch/internal/policy"
	"github.com/moznion/go-sqletch/internal/template"
)

// readsTenant2 runs sql for tenant 1 in a rolled-back transaction and
// reports whether a cell holds tenant 2's marker.
func readsTenant2(t *testing.T, eng leakEngine, r ast.Rendering) bool {
	t.Helper()
	if err := eng.exec("BEGIN", nil); err != nil {
		t.Fatal(err)
	}
	_, rows, err := eng.query(r.SQL, leakArgs(r.ParamsSeq))
	if rerr := eng.exec("ROLLBACK", nil); rerr != nil {
		t.Fatal(rerr)
	}
	if err != nil {
		t.Fatalf("%v\n%s", err, r.SQL)
	}
	return slices.ContainsFunc(rows, func(row []string) bool { return slices.Contains(row, "T2") })
}

// A column alias list on a designated table can give the policy's column
// name to another column (design 14 §11.12), so Weave and Enforce must
// refuse every such case. Each is also executed, so that none goes dead.
func TestPolicyWeave_ColumnAlias_Counterexample(t *testing.T) {
	eng := newPostgresLeakEngine(t)
	d := postgresLeakDialect
	drv := driverFor(config.Config{Dialect: d.name})
	const list = "o(id, acc_id, tenant_id, k, v, secret)"
	const group = "(orders AS o CROSS JOIN acc AS a) AS j(id, acc_id, tenant_id, k, v, secret, aid, ak, ag)"
	for _, tc := range []struct {
		name, src string
		bare      bool // the policy's predicate has no placeholder
	}{
		{name: "statement", src: "SELECT o.secret AS s0 FROM orders AS " + list + " WHERE <C>"},
		{name: "short list", src: "SELECT o.secret AS s0 FROM orders AS o(id, acc_id, tenant_id) WHERE <C>"},
		{name: "quoted names", src: "SELECT o.secret AS s0 FROM orders AS o(\"id\", \"Acc\", \"tenant_id\") WHERE <C>"},
		{name: "FROM ONLY", src: "SELECT o.secret AS s0 FROM ONLY orders AS " + list + " WHERE <C>"},
		{name: "TABLESAMPLE", src: "SELECT o.secret AS s0 FROM orders AS " + list + " TABLESAMPLE SYSTEM (100) WHERE <C>"},
		{name: "ON clause", src: "SELECT o.secret AS s0 FROM acc AS a LEFT JOIN orders AS " + list + " ON o.k = a.k AND <C>"},
		{name: "set-operation branch", src: "SELECT 'x' AS s0 UNION ALL SELECT o.secret FROM orders AS " + list + " WHERE <C>"},
		{name: "CTE body", src: "WITH c AS (SELECT o.secret FROM orders AS " + list + " WHERE <C>) SELECT c.secret AS s0 FROM c"},
		{name: "FROM subquery", src: "SELECT c.secret AS s0 FROM (SELECT o.secret FROM orders AS " + list + " WHERE <C>) AS c"},
		{name: "LATERAL subquery", src: "SELECT c.secret AS s0 FROM acc AS a, LATERAL (SELECT o.secret FROM orders AS " + list + " WHERE <C>) AS c"},
		{name: "EXISTS", src: "SELECT 'T2' AS s0 FROM acc AS a WHERE EXISTS (SELECT 1 FROM orders AS " + list + " WHERE <C> AND o.secret = 'T2')"},
		{name: "UPDATE FROM", src: "UPDATE acc AS a SET k = 9 FROM orders AS " + list + " WHERE <C> AND o.secret = 'T2' RETURNING o.secret AS s0"},
		{name: "DELETE USING", src: "DELETE FROM acc AS a USING orders AS " + list + " WHERE <C> AND o.secret = 'T2' RETURNING o.secret AS s0"},
		{name: "no placeholder, table list", src: "SELECT o.secret AS s0 FROM orders AS " + list + " WHERE <C>", bare: true},
		{name: "no placeholder, join group list", src: "SELECT j.secret AS s0 FROM " + group + " WHERE <C>", bare: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pols, conjunct := leakPolicies(d, 0), "o.tenant_id = :tid"
			if tc.bare {
				conjunct = "tenant_id = :tid"
				pols[0].Predicate = conjunct
			}
			for _, slot := range []string{conjunct, "TRUE"} {
				q, maxR := scanLeakQuery(t, drv, strings.Replace(tc.src, "<C>", slot, 1))
				if !readsTenant2(t, eng, maxR) {
					t.Fatalf("counterexample is dead: no tenant-2 row in\n%s", maxR.SQL)
				}
				tree, err := drv.frontend.Parse(maxR.SQL)
				if err != nil {
					t.Fatal(err)
				}
				if ds := policy.Enforce(drv.profile, drv.frontend, pols, q, tree, maxR); len(ds) != 1 || ds[0].Code != diagnostics.CodePolicyUnscoped {
					t.Errorf("Enforce (%s): want one SQLETCH124, got %+v", slot, ds)
				}
				_, rs, diags, err := scanChecks(drv, pols, q, 0, false)
				if err != nil {
					t.Fatal(err)
				}
				if !slices.ContainsFunc(diags, func(d diagnostics.Diagnostic) bool { return d.Code == diagnostics.CodePolicyUnweavable }) {
					t.Errorf("Weave (%s): want SQLETCH125, got %+v", slot, diags)
					if len(rs) > 0 {
						t.Errorf("woven query reads tenant 2: %v\n%s", readsTenant2(t, eng, rs[0]), rs[0].SQL)
					}
				}
			}
		})
	}
}

// Lists on anything but a designated table stay accepted, and the woven
// query reads tenant 1 only: the conjunct binds inside the body, before
// the list renames the output.
func TestPolicyWeave_ColumnAlias_ScopedElsewhere(t *testing.T) {
	eng := newPostgresLeakEngine(t)
	d := postgresLeakDialect
	drv := driverFor(config.Config{Dialect: d.name})
	for _, tc := range []struct{ name, src string }{
		{"undesignated table", "SELECT o.secret AS s0 FROM orders AS o JOIN acc AS a(tenant_id, id, g) ON a.tenant_id = o.acc_id"},
		{"derived table", "SELECT c.s0 FROM (SELECT o.acc_id, o.tenant_id, o.secret FROM orders AS o) AS c(tenant_id, r, s0)"},
		{"LATERAL subquery", "SELECT c.s0 FROM acc AS a, LATERAL (SELECT o.acc_id, o.secret FROM orders AS o WHERE o.acc_id = a.id) AS c(tenant_id, s0)"},
		{"CTE definition", "WITH c(tenant_id, r, s0) AS (SELECT o.acc_id, o.tenant_id, o.secret FROM orders AS o) SELECT c.s0 FROM c"},
		{"CTE definition over a set operation", "WITH c(tenant_id, s0) AS (SELECT o.acc_id, o.secret FROM orders AS o UNION ALL SELECT o.k, o.secret FROM orders AS o) SELECT c.s0 FROM c"},
		{"CTE definition named like the table", "WITH orders(tenant_id, r, s0) AS (SELECT o.acc_id, o.tenant_id, o.secret FROM orders AS o) SELECT o.s0 FROM orders AS o"},
		{"CTE reference", "WITH c AS (SELECT o.acc_id, o.tenant_id, o.secret FROM orders AS o) SELECT x.s0 FROM c AS x(tenant_id, r, s0)"},
		{"table function", "SELECT o.secret AS s0 FROM orders AS o CROSS JOIN LATERAL generate_series(1, o.acc_id) AS g(tenant_id)"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			q, maxR := scanLeakQuery(t, drv, tc.src)
			if !readsTenant2(t, eng, maxR) {
				t.Fatalf("the unwoven query never reads tenant 2\n%s", maxR.SQL)
			}
			pols := leakPolicies(d, 0)
			res, rs, diags, err := scanChecks(drv, pols, q, 0, false)
			if err != nil || len(diags) != 0 {
				t.Fatalf("want no diagnostics, got %+v, %v", diags, err)
			}
			tree, err := drv.frontend.Parse(rs[0].SQL)
			if err != nil {
				t.Fatal(err)
			}
			if ds := policy.Enforce(drv.profile, drv.frontend, pols, res.Query, tree, rs[0]); len(ds) != 0 {
				t.Errorf("Enforce: %+v", ds)
			}
			if readsTenant2(t, eng, rs[0]) {
				t.Errorf("the woven query reads tenant 2\n%s", rs[0].SQL)
			}
		})
	}
}

// scanLeakQuery scans one query and returns it with its unwoven maximal
// rendering.
func scanLeakQuery(t *testing.T, drv driver, body string) (*template.QueryTemplate, ast.Rendering) {
	t.Helper()
	fl, diags := template.NewScanner(drv.profile).ScanFile("q.sql", []byte("-- name: Q :many\n"+body+"\n"))
	if diagnostics.HasErrors(diags) || len(fl.Queries) != 1 {
		t.Fatalf("scan: %+v", diags)
	}
	r, err := ast.Render(drv.profile, fl.Queries[0], nil)
	if err != nil {
		t.Fatal(err)
	}
	return fl.Queries[0], r
}
