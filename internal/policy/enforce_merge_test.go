package policy

import (
	"strings"
	"testing"

	"github.com/moznion/go-sqletch/internal/ast"
	"github.com/moznion/go-sqletch/internal/cache"
	"github.com/moznion/go-sqletch/internal/diagnostics"
	"github.com/moznion/go-sqletch/internal/dialect/mysql"
	"github.com/moznion/go-sqletch/internal/template"
)

// The MySQL snapshot records the members of a MERGE table as inheriting
// from it: a read of the MERGE table returns their rows (design 14
// §11.51).
func mergeCatalog() *cache.Catalog {
	n := func(s string) cache.RelName { return cache.RelName{Schema: "app", Name: s} }
	cat := &cache.Catalog{ViewReads: true, ViewReadsVersion: mysql.Profile{}.ViewReadsVersion(), Tables: []cache.Table{
		{Schema: "app", Name: "all_orders", OID: 1},
		{Schema: "app", Name: "orders", OID: 2},
		{Schema: "app", Name: "orders_2026", OID: 3},
		{Schema: "app", Name: "all_view", OID: 4, IsView: true, Reads: []cache.RelName{n("all_orders")}},
		{Schema: "app", Name: "recent", OID: 5},
		{Schema: "app", Name: "users", OID: 6},
	}}
	cat.SetInherits(map[cache.RelName][]cache.RelName{
		n("orders"):      {n("all_orders")},
		n("orders_2026"): {n("all_orders"), n("recent")},
	})
	return cat
}

func enforceMerge(t *testing.T, src string, tables ...string) []diagnostics.Diagnostic {
	t.Helper()
	pol := tenantPolicy()
	pol.Tables = tables
	f, diags := template.NewScanner(mysql.Profile{}).ScanFile("q.sql", []byte(src))
	if diagnostics.HasErrors(diags) || len(f.Queries) != 1 {
		t.Fatalf("scan: %+v", diags)
	}
	res := Weave(mysql.Profile{}, mysql.Frontend{}, []Policy{pol}, f.Queries[0])
	noDiags(t, res)
	r, err := ast.Render(mysql.Profile{}, res.Query, nil)
	if err != nil {
		t.Fatal(err)
	}
	tree, err := mysql.Frontend{}.Parse(r.SQL)
	if err != nil {
		t.Fatal(err)
	}
	return EnforceWithCatalog(mysql.Profile{}, mysql.Frontend{}, []Policy{pol}, res.Query, tree, r, mergeCatalog())
}

func TestEnforceMergeTables(t *testing.T) {
	for _, tc := range []struct {
		name, src, tables, says string
	}{
		{"read", "-- name: Q :many\nSELECT a.id FROM all_orders AS a\n", "orders", `MERGE table "all_orders" returns the rows of its member, policy-designated table "orders"`},
		{"update", "-- name: Q :exec\nUPDATE all_orders SET total = 0\n", "orders", `"all_orders"`},
		{"delete", "-- name: Q :exec\nDELETE FROM all_orders\n", "orders", `"all_orders"`},
		{"through a view", "-- name: Q :many\nSELECT v.id FROM all_view AS v\n", "orders", `view "all_view", which reads table "all_orders"`},
		{"member of a designated MERGE table", "-- name: Q :many\nSELECT o.id FROM orders AS o\n", "all_orders", `policy-designated MERGE table "all_orders" returns the rows of its member "orders"`},
		{"shared member", "-- name: Q :many\nSELECT r.id FROM recent AS r\n", "all_orders", `share the member "orders_2026"`},
		{"both designated", "-- name: Q :many\nSELECT a.id FROM all_orders AS a\n", "orders all_orders", ""},
		{"opt-out", "-- name: Q :many\n-- @policy-optout: tenant_scope (report)\nSELECT a.id FROM all_orders AS a\n", "orders", ""},
		{"another member", "-- name: Q :many\nSELECT o.id FROM orders_2026 AS o\n", "orders", ""},
		{"unrelated", "-- name: Q :many\nSELECT u.id FROM users AS u\n", "orders", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			diags := enforceMerge(t, tc.src, strings.Fields(tc.tables)...)
			if tc.says == "" {
				wantCodes(t, tc.src, diags)
				return
			}
			wantCodes(t, tc.src, diags, diagnostics.CodePolicyViewRead)
			if len(diags) == 1 && (!strings.Contains(diags[0].Message, tc.says) || strings.Contains(diags[0].Message+diags[0].Hint, "inherit")) {
				t.Errorf("message: %s", diags[0].Message)
			}
		})
	}
}
