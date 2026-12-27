package policy

import (
	"strings"
	"testing"

	"github.com/moznion/go-sqletch/internal/cache"
	"github.com/moznion/go-sqletch/internal/diagnostics"
)

// childCatalog holds orders (designated by tenantPolicy) with a child, a
// grandchild and a view over the child; a partitioned table events with
// one partition; and an unrelated inheritance pair.
func childCatalog() *cache.Catalog {
	pub := func(n string) cache.RelName { return cache.RelName{Schema: "public", Name: n} }
	return &cache.Catalog{ViewReads: true, Tables: []cache.Table{
		{Schema: "public", Name: "orders", OID: 1, HasChildren: true},
		{Schema: "public", Name: "orders_eu", OID: 2, HasChildren: true, Parents: []cache.RelName{pub("orders")}},
		{Schema: "public", Name: "orders_eu_old", OID: 3, Parents: []cache.RelName{pub("orders"), pub("orders_eu")}},
		{Schema: "public", Name: "eu_view", OID: 4, IsView: true, Reads: []cache.RelName{pub("orders_eu")}},
		{Schema: "public", Name: "accounts", OID: 5, HasChildren: true},
		{Schema: "public", Name: "accounts_old", OID: 6, Parents: []cache.RelName{pub("accounts")}},
		{Schema: "public", Name: "events", OID: 7},
		{Schema: "public", Name: "events_1", OID: 8, Parents: []cache.RelName{pub("events")}},
	}}
}

// A child table holds rows the parent's policy governs, and the weaver
// sees only the child's name.
func TestEnforceChildren_ChildOfDesignatedRefused(t *testing.T) {
	for _, src := range []string{
		"-- name: Q :many\nSELECT c.id FROM orders_eu AS c\n",
		"-- name: Q :many\nSELECT c.id FROM orders_eu_old AS c\n", // grandchild
		"-- name: Q :many\nSELECT c.id FROM ORDERS_EU AS c\n",
		"-- name: Q :many\nSELECT a.id FROM accounts AS a WHERE a.id IN (SELECT c.id FROM orders_eu AS c)\n",
		"-- name: Q :many\nSELECT v.id FROM eu_view AS v\n", // a view over the child
		"-- name: Q :exec\nUPDATE orders_eu SET total = 0\n",
		"-- name: Q :exec\nDELETE FROM orders_eu\n",
	} {
		diags := enforceViews(t, src, childCatalog(), tenantPolicy())
		wantCodes(t, src, diags, diagnostics.CodePolicyViewRead)
		if len(diags) == 1 && !strings.Contains(diags[0].Message, `"orders"`) {
			t.Errorf("%s\nthe message does not name the designated table: %s", src, diags[0].Message)
		}
	}
}

// A partition of a designated table is a child like any other.
func TestEnforceChildren_Partition(t *testing.T) {
	events := tenantPolicy()
	events.Tables = []string{"events"}
	src := "-- name: Q :many\nSELECT e.id FROM events_1 AS e\n"
	wantCodes(t, src, enforceViews(t, src, childCatalog(), events), diagnostics.CodePolicyViewRead)
}

// Reading a parent returns its children's rows: when only the child is
// designated, the read through the parent is unscoped.
func TestEnforceChildren_ParentOfDesignatedRefused(t *testing.T) {
	child := tenantPolicy()
	child.Tables = []string{"orders_eu_old"}
	for _, src := range []string{
		"-- name: Q :many\nSELECT o.id FROM orders AS o\n",
		"-- name: Q :many\nSELECT o.id FROM orders_eu AS o\n",
	} {
		diags := enforceViews(t, src, childCatalog(), child)
		wantCodes(t, src, diags, diagnostics.CodePolicyViewRead)
		if len(diags) == 1 && !strings.Contains(diags[0].Message, `"orders_eu_old"`) {
			t.Errorf("%s\nthe message does not name the designated child: %s", src, diags[0].Message)
		}
	}
}

func TestEnforceChildren_Accepted(t *testing.T) {
	both := tenantPolicy()
	both.Tables = []string{"orders", "orders_eu", "orders_eu_old"}
	for _, tc := range []struct {
		src string
		pol Policy
	}{
		{"-- name: Q :many\nSELECT o.id FROM orders AS o\n", tenantPolicy()},          // the parent itself: woven
		{"-- name: Q :many\nSELECT a.id FROM accounts_old AS a\n", tenantPolicy()},    // unrelated inheritance
		{"-- name: Q :many\nSELECT a.id FROM accounts AS a\n", tenantPolicy()},        // unrelated parent
		{"-- name: Q :many\nSELECT c.id FROM orders_eu AS c\n", both},                 // designated child: woven
		{"-- name: Q :many\nSELECT c.id FROM orders_eu_old AS c\n", both},             // every level designated
		{"-- name: Q :exec\nINSERT INTO orders_eu (id) VALUES (1)\n", tenantPolicy()}, // a plain INSERT target is not governed
		{"-- name: Q :many\n-- @policy-optout: tenant_scope (regional export)\nSELECT c.id FROM orders_eu AS c\n", tenantPolicy()},
	} {
		wantCodes(t, tc.src, enforceViews(t, tc.src, childCatalog(), tc.pol))
	}
}

// A catalog written before parents were recorded shows an inheritance
// parent (HasChildren) and no child: which table is a child is unknown,
// so any other table read beside a designated parent's policy is refused.
func TestEnforceChildren_UnrecordedParents(t *testing.T) {
	cat := childCatalog()
	for i := range cat.Tables {
		cat.Tables[i].Parents = nil
	}
	src := "-- name: Q :many\nSELECT c.id FROM orders_eu AS c\n"
	diags := enforceViews(t, src, cat, tenantPolicy())
	wantCodes(t, src, diags, diagnostics.CodePolicyViewRead)
	if len(diags) == 1 && !strings.Contains(diags[0].Hint, "sqletch generate") {
		t.Errorf("the hint does not say how to record the parents: %q", diags[0].Hint)
	}
	// The designated parent itself stays readable.
	src = "-- name: Q :many\nSELECT o.id FROM orders AS o\n"
	wantCodes(t, src, enforceViews(t, src, cat, tenantPolicy()))
	// A policy on a table without children refuses nothing.
	events := tenantPolicy()
	events.Tables = []string{"events"}
	src = "-- name: Q :many\nSELECT a.id FROM accounts_old AS a\n"
	wantCodes(t, src, enforceViews(t, src, cat, events))
}
