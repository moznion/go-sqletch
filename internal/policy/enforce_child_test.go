package policy

import (
	"strings"
	"testing"

	"github.com/moznion/go-sqletch/internal/ast"
	"github.com/moznion/go-sqletch/internal/cache"
	"github.com/moznion/go-sqletch/internal/diagnostics"
	"github.com/moznion/go-sqletch/internal/dialect"
	"github.com/moznion/go-sqletch/internal/dialect/mysql"
	"github.com/moznion/go-sqletch/internal/dialect/postgres"
	"github.com/moznion/go-sqletch/internal/template"
)

// childCatalog holds orders (designated by tenantPolicy) with a child, a
// grandchild and a view over the child; a partitioned table events with
// one partition; an unrelated inheritance pair; audit_records, which
// shares the child orders_audit with orders (multiple inheritance), with
// a view over it; and two foreign-table children.
func childCatalog() *cache.Catalog {
	pub := func(n string) cache.RelName { return cache.RelName{Schema: "public", Name: n} }
	cat := &cache.Catalog{ViewReads: true, Tables: []cache.Table{
		{Schema: "public", Name: "orders", OID: 1, HasChildren: true},
		{Schema: "public", Name: "orders_eu", OID: 2, HasChildren: true},
		{Schema: "public", Name: "orders_eu_old", OID: 3},
		{Schema: "public", Name: "eu_view", OID: 4, IsView: true, Reads: []cache.RelName{pub("orders_eu")}},
		{Schema: "public", Name: "accounts", OID: 5, HasChildren: true},
		{Schema: "public", Name: "accounts_old", OID: 6},
		{Schema: "public", Name: "events", OID: 7},
		{Schema: "public", Name: "events_1", OID: 8},
		{Schema: "public", Name: "audit_records", OID: 9, HasChildren: true},
		{Schema: "public", Name: "orders_audit", OID: 10},
		{Schema: "public", Name: "audit_view", OID: 11, IsView: true, Reads: []cache.RelName{pub("audit_records")}},
		{Schema: "public", Name: "ledger", OID: 12},
		{Schema: "public", Name: "notes", OID: 13, HasChildren: true},
		{Schema: "public", Name: "notes_view", OID: 14, IsView: true, Reads: []cache.RelName{pub("orders_remote")}},
	}}
	// orders_remote and ledger_notes are foreign tables: the record
	// names them and the catalog's tables do not hold them.
	cat.SetInherits(map[cache.RelName][]cache.RelName{
		pub("orders_eu"):     {pub("orders")},
		pub("orders_eu_old"): {pub("orders_eu")},
		pub("accounts_old"):  {pub("accounts")},
		pub("events_1"):      {pub("events")},
		pub("orders_audit"):  {pub("audit_records"), pub("orders")},
		pub("orders_remote"): {pub("orders")},
		pub("ledger_notes"):  {pub("ledger"), pub("notes")},
	})
	return cat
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

// Multiple inheritance: orders_audit inherits from orders and from
// audit_records, so a read of audit_records returns rows that are also
// rows of orders. Neither table is the other's parent or child.
func TestEnforceChildren_SharedChildRefused(t *testing.T) {
	for _, src := range []string{
		"-- name: Q :many\nSELECT r.id FROM audit_records AS r\n",
		"-- name: Q :many\nSELECT a.id FROM accounts AS a WHERE a.id IN (SELECT r.id FROM audit_records AS r)\n",
		"-- name: Q :many\nSELECT v.id FROM audit_view AS v\n", // a view over it
		"-- name: Q :exec\nDELETE FROM audit_records\n",
	} {
		diags := enforceViews(t, src, childCatalog(), tenantPolicy())
		wantCodes(t, src, diags, diagnostics.CodePolicyViewRead)
		if len(diags) == 1 && (!strings.Contains(diags[0].Message, `"orders"`) || !strings.Contains(diags[0].Message, `"orders_audit"`)) {
			t.Errorf("%s\nthe message does not name the designated table and the shared child: %s", src, diags[0].Message)
		}
	}
	// The other direction: a policy on audit_records refuses orders.
	audit := tenantPolicy()
	audit.Tables = []string{"audit_records"}
	src := "-- name: Q :many\nSELECT o.id FROM orders AS o\n"
	wantCodes(t, src, enforceViews(t, src, childCatalog(), audit), diagnostics.CodePolicyViewRead)
	// Designating both leaves nothing unscoped but the shared child.
	both := tenantPolicy()
	both.Tables = []string{"orders", "audit_records", "orders_audit"}
	for _, src := range []string{
		"-- name: Q :many\nSELECT r.id FROM audit_records AS r\n",
		"-- name: Q :many\nSELECT c.id FROM orders_audit AS c\n",
	} {
		wantCodes(t, src, enforceViews(t, src, childCatalog(), both))
	}
}

// A foreign table can be a child or a partition. The catalog's tables
// do not hold it, and its rows are shared all the same: it is refused
// when a query names it, a view over it is refused, and two tables that
// only a foreign child connects share rows.
func TestEnforceChildren_ChildOutsideTheCatalogTables(t *testing.T) {
	for _, src := range []string{
		"-- name: Q :many\nSELECT r.id FROM orders_remote AS r\n",
		"-- name: Q :many\nSELECT v.id FROM notes_view AS v\n",
	} {
		diags := enforceViews(t, src, childCatalog(), tenantPolicy())
		wantCodes(t, src, diags, diagnostics.CodePolicyViewRead)
		if len(diags) == 1 && !strings.Contains(diags[0].Message, `"orders"`) {
			t.Errorf("%s\nthe message does not name the designated table: %s", src, diags[0].Message)
		}
	}
	ledger := tenantPolicy()
	ledger.Tables = []string{"ledger"}
	src := "-- name: Q :many\nSELECT n.id FROM notes AS n\n"
	diags := enforceViews(t, src, childCatalog(), ledger)
	wantCodes(t, src, diags, diagnostics.CodePolicyViewRead)
	if len(diags) == 1 && !strings.Contains(diags[0].Message, `"ledger_notes"`) {
		t.Errorf("the message does not name the shared child: %s", diags[0].Message)
	}
}

// A PostgreSQL catalog without the inheritance record (written before
// it existed) says nothing about which tables share rows: a partitioned
// parent carries no mark at all, and a designated child does not show
// its parent. Every read of a table the policy does not designate is
// refused, directly or through a view, until the snapshot is taken again.
func TestEnforceChildren_CatalogWithoutInheritanceRecord(t *testing.T) {
	cat := childCatalog()
	cat.Inheritance, cat.Inherits = 0, nil
	child := tenantPolicy()
	child.Tables = []string{"orders_eu_old"}
	events := tenantPolicy()
	events.Tables = []string{"events"}
	for _, tc := range []struct {
		src string
		pol Policy
	}{
		{"-- name: Q :many\nSELECT c.id FROM orders_eu AS c\n", tenantPolicy()},
		{"-- name: Q :many\nSELECT v.id FROM eu_view AS v\n", tenantPolicy()},       // through a view
		{"-- name: Q :many\nSELECT r.id FROM audit_records AS r\n", tenantPolicy()}, // shared child
		{"-- name: Q :many\nSELECT e.id FROM events_1 AS e\n", events},              // a partitioned parent has no mark
		{"-- name: Q :many\nSELECT o.id FROM orders AS o\n", child},                 // only the child is designated
		// A foreign table is not among the catalog's tables, and can be
		// a child all the same: a name the catalog does not hold is
		// refused too, read directly or through a view.
		{"-- name: Q :many\nSELECT r.id FROM orders_remote AS r\n", tenantPolicy()},
		{"-- name: Q :many\nSELECT v.id FROM notes_view AS v\n", tenantPolicy()},
	} {
		diags := enforceViews(t, tc.src, cat, tc.pol)
		wantCodes(t, tc.src, diags, diagnostics.CodePolicyViewRead)
		if len(diags) == 1 && !strings.Contains(diags[0].Hint, "sqletch generate") {
			t.Errorf("%s\nthe hint does not say how to record the inheritance: %q", tc.src, diags[0].Hint)
		}
	}
	// The designated table itself stays readable: it is woven.
	src := "-- name: Q :many\nSELECT o.id FROM orders AS o\n"
	wantCodes(t, src, enforceViews(t, src, cat, tenantPolicy()))
	// So does a designated name the catalog's tables do not hold.
	remote := tenantPolicy()
	remote.Tables = []string{"orders_remote"}
	src = "-- name: Q :many\nSELECT r.id FROM orders_remote AS r\n"
	wantCodes(t, src, enforceViews(t, src, cat, remote))
	// A catalog with no table at all is no exception.
	src = "-- name: Q :many\nSELECT r.id FROM orders_remote AS r\n"
	wantCodes(t, src, enforceViews(t, src, &cache.Catalog{}, tenantPolicy()), diagnostics.CodePolicyViewRead)
	// A query the policy does not govern is not refused.
	sel := tenantPolicy()
	sel.Kinds = []dialect.StmtKind{dialect.StmtSelect}
	src = "-- name: Q :exec\nDELETE FROM accounts\n"
	wantCodes(t, src, enforceViews(t, src, cat, sel))
}

// With the record, a name the catalog's tables do not hold is refused
// only when the record connects it to a designated table.
func TestEnforceChildren_UnrelatedNameOutsideTheCatalogTables(t *testing.T) {
	for _, src := range []string{
		"-- name: Q :many\nSELECT n.id FROM ledger_notes AS n\n", // a foreign child of undesignated tables
		"-- name: Q :many\nSELECT x.id FROM elsewhere AS x\n",    // not recorded at all
	} {
		wantCodes(t, src, enforceViews(t, src, childCatalog(), tenantPolicy()))
	}
}

// SQLite has no table inheritance, and its catalogs state the relations
// record all the same: without it a relation can be missing, and every
// undesignated name is refused.
func TestEnforceChildren_DialectWithoutInheritance(t *testing.T) {
	cat := &cache.Catalog{Tables: []cache.Table{
		{Schema: "main", Name: "orders", OID: 1},
		{Schema: "main", Name: "accounts", OID: 2},
	}}
	q := sqliteKit.scan(t, "SELECT a.id FROM accounts AS a")
	_, r := sqliteKit.render(t, q)
	tree, err := sqliteKit.fe.Parse(r.SQL)
	if err != nil {
		t.Fatal(err)
	}
	diags := EnforceWithCatalog(sqliteKit.profile, sqliteKit.fe, []Policy{literalTenant()}, q, tree, r, cat)
	wantCodes(t, "without the record", diags, diagnostics.CodePolicyViewRead)
	cat.Inheritance = dialect.RelationsVersion(sqliteKit.profile)
	if diags := EnforceWithCatalog(sqliteKit.profile, sqliteKit.fe, []Policy{literalTenant()}, q, tree, r, cat); len(diags) != 0 {
		t.Fatalf("unexpected diagnostics: %+v", diags)
	}
}

// The relations read from one snapshot are never used for another: a
// run that takes a new snapshot reads it again. Here the snapshot loses
// the edge that made a read refused, then gains one, and every query is
// judged with the relations of the snapshot it is checked against.
func TestCatalogRelations_ReplacedSnapshotIsReadAgain(t *testing.T) {
	pub := func(n string) cache.RelName { return cache.RelName{Schema: "public", Name: n} }
	snapshot := func(edges map[cache.RelName][]cache.RelName) *cache.Catalog {
		cat := &cache.Catalog{Tables: []cache.Table{
			{Schema: "public", Name: "orders", OID: 1},
			{Schema: "public", Name: "orders_eu", OID: 2},
			{Schema: "public", Name: "ledger", OID: 3},
		}}
		cat.SetInherits(edges)
		return cat
	}
	child := snapshot(map[cache.RelName][]cache.RelName{pub("orders_eu"): {pub("orders")}})
	apart := snapshot(nil)
	moved := snapshot(map[cache.RelName][]cache.RelName{pub("ledger"): {pub("orders")}})

	judge := func(rel *CatalogRelations, table string) []diagnostics.Diagnostic {
		t.Helper()
		src := "-- name: Q :many\nSELECT c.id FROM " + table + " AS c\n"
		res := weaveOne(t, src, tenantPolicy())
		noDiags(t, res)
		r, err := ast.Render(postgres.Profile{}, res.Query, nil)
		if err != nil {
			t.Fatal(err)
		}
		tree, err := postgres.Frontend{}.Parse(r.SQL)
		if err != nil {
			t.Fatal(err)
		}
		return EnforceWithRelations(postgres.Profile{}, postgres.Frontend{}, []Policy{tenantPolicy()}, res.Query, tree, r, rel)
	}
	for _, c := range []struct {
		name          string
		cat           *cache.Catalog
		eu, ledgerRef bool // refused?
	}{
		{"orders_eu inherits from orders", child, true, false},
		{"no table inherits", apart, false, false},
		{"ledger inherits from orders", moved, false, true},
		{"orders_eu inherits from orders, again", child, true, false},
	} {
		rel := NewCatalogRelations(postgres.Profile{}, c.cat)
		if rel.Catalog() != c.cat {
			t.Fatalf("%s: the relations name another catalog", c.name)
		}
		for table, refused := range map[string]bool{"orders_eu": c.eu, "ledger": c.ledgerRef} {
			var want []diagnostics.Code
			if refused {
				want = append(want, diagnostics.CodePolicyViewRead)
			}
			wantCodes(t, c.name+": "+table, judge(rel, table), want...)
		}
	}
	// No catalog: no relations, and the check is skipped.
	if rel := NewCatalogRelations(postgres.Profile{}, nil); rel != nil || rel.Catalog() != nil {
		t.Fatalf("a nil catalog gives relations %+v", rel)
	}
	wantCodes(t, "no catalog", judge(nil, "orders_eu"))
}

// The relations are keyed by one dialect's name comparison. Handed to a
// check of another dialect they are read again: a key made by the wrong
// comparison would miss the view, and a read through it would pass.
func TestCatalogRelations_AnotherDialectIsReadAgain(t *testing.T) {
	cat := &cache.Catalog{ViewReads: true, Tables: []cache.Table{
		{Schema: "app", Name: "orders", OID: 1},
		{Schema: "app", Name: "Orders_View", OID: 2, IsView: true, Reads: []cache.RelName{{Schema: "app", Name: "orders"}}},
	}}
	// MySQL may compare table names without case; PostgreSQL does not.
	src := "-- name: Q :many\nSELECT v.id FROM orders_view AS v\n"
	f, diags := template.NewScanner(mysql.Profile{}).ScanFile("q.sql", []byte(src))
	if diagnostics.HasErrors(diags) || len(f.Queries) != 1 {
		t.Fatalf("scan: %+v", diags)
	}
	pols := []Policy{tenantPolicy()}
	res := Weave(mysql.Profile{}, mysql.Frontend{}, pols, f.Queries[0])
	noDiags(t, res)
	r, err := ast.Render(mysql.Profile{}, res.Query, nil)
	if err != nil {
		t.Fatal(err)
	}
	tree, err := mysql.Frontend{}.Parse(r.SQL)
	if err != nil {
		t.Fatal(err)
	}
	for name, rel := range map[string]*CatalogRelations{
		"the check's own dialect": NewCatalogRelations(mysql.Profile{}, cat),
		"another dialect":         NewCatalogRelations(postgres.Profile{}, cat),
	} {
		got := EnforceWithRelations(mysql.Profile{}, mysql.Frontend{}, pols, res.Query, tree, r, rel)
		wantCodes(t, "relations read for "+name, got, diagnostics.CodePolicyViewRead)
	}
}

// The catalog is read at the first policy judged against it, not when
// the value is made and not by a check without policies.
func TestCatalogRelations_ReadAtTheFirstPolicy(t *testing.T) {
	cat := &cache.Catalog{Tables: []cache.Table{
		{Schema: "public", Name: "orders", OID: 1},
		{Schema: "public", Name: "orders_eu", OID: 2},
	}}
	cat.SetInherits(map[cache.RelName][]cache.RelName{
		{Schema: "public", Name: "orders_eu"}: {{Schema: "public", Name: "orders"}},
	})
	res := weaveOne(t, "-- name: Q :many\nSELECT c.id FROM orders_eu AS c\n", tenantPolicy())
	noDiags(t, res)
	r, err := ast.Render(postgres.Profile{}, res.Query, nil)
	if err != nil {
		t.Fatal(err)
	}
	tree, err := postgres.Frontend{}.Parse(r.SQL)
	if err != nil {
		t.Fatal(err)
	}
	rel := NewCatalogRelations(postgres.Profile{}, cat)
	if rel.Computed() {
		t.Fatal("the catalog was read before any check")
	}
	if diags := EnforceWithRelations(postgres.Profile{}, postgres.Frontend{}, nil, res.Query, tree, r, rel); len(diags) != 0 || rel.Computed() {
		t.Fatalf("no policy: diagnostics %+v, catalog read = %t; want none and false", diags, rel.Computed())
	}
	wantCodes(t, "one policy", EnforceWithRelations(postgres.Profile{}, postgres.Frontend{}, []Policy{tenantPolicy()}, res.Query, tree, r, rel),
		diagnostics.CodePolicyViewRead)
	if !rel.Computed() {
		t.Fatal("a policy was judged, so the catalog must have been read")
	}
	if (*CatalogRelations)(nil).Computed() {
		t.Error("a nil value has read nothing")
	}
}
