package policy

import (
	"fmt"
	"strings"
	"testing"

	"github.com/moznion/go-sqletch/internal/ast"
	"github.com/moznion/go-sqletch/internal/cache"
	"github.com/moznion/go-sqletch/internal/diagnostics"
	"github.com/moznion/go-sqletch/internal/dialect"
	"github.com/moznion/go-sqletch/internal/dialect/postgres"
	"github.com/moznion/go-sqletch/internal/dialect/sqlite"
	"github.com/moznion/go-sqletch/internal/template"
)

// viewCatalog holds orders (designated by tenantPolicy), an unrelated
// table, and views over each: directly, through another view, and one
// whose reads the snapshot could not determine.
func viewCatalog() *cache.Catalog {
	pub := func(n string) cache.RelName { return cache.RelName{Schema: "public", Name: n} }
	return &cache.Catalog{ViewReads: true, Inheritance: cache.InheritanceVersion, Tables: []cache.Table{
		{Schema: "public", Name: "orders", OID: 1},
		{Schema: "public", Name: "accounts", OID: 2},
		{Schema: "public", Name: "recent_orders", OID: 3, IsView: true, Reads: []cache.RelName{pub("orders")}},
		{Schema: "public", Name: "order_stats", OID: 4, IsView: true, Reads: []cache.RelName{pub("orders"), pub("recent_orders")}},
		{Schema: "public", Name: "account_names", OID: 5, IsView: true, Reads: []cache.RelName{pub("accounts")}},
		{Schema: "public", Name: "opaque", OID: 6, IsView: true, ReadsUnknown: true},
		{Schema: "public", Name: "constants", OID: 7, IsView: true},
	}}
}

// enforceViews weaves src, then runs the catalog-aware enforcement on
// the woven template, as cli.resolvedChecks does.
func enforceViews(t *testing.T, src string, cat *cache.Catalog, pols ...Policy) []diagnostics.Diagnostic {
	t.Helper()
	res := weaveOne(t, src, pols...)
	noDiags(t, res)
	return enforceViewsOn(t, res.Query, cat, pols...)
}

func enforceViewsOn(t *testing.T, q *template.QueryTemplate, cat *cache.Catalog, pols ...Policy) []diagnostics.Diagnostic {
	t.Helper()
	r, err := ast.Render(postgres.Profile{}, q, nil)
	if err != nil {
		t.Fatal(err)
	}
	tree, err := postgres.Frontend{}.Parse(r.SQL)
	if err != nil {
		t.Fatal(err)
	}
	return EnforceWithCatalog(postgres.Profile{}, postgres.Frontend{}, pols, q, tree, r, cat)
}

func wantCodes(t *testing.T, src string, diags []diagnostics.Diagnostic, want ...diagnostics.Code) {
	t.Helper()
	var got []string
	for _, d := range diags {
		got = append(got, string(d.Code))
	}
	var w []string
	for _, c := range want {
		w = append(w, string(c))
	}
	if strings.Join(got, ",") != strings.Join(w, ",") {
		t.Errorf("%s\n got %v, want %v: %+v", src, got, w, diags)
	}
}

// A view over a designated table is read unscoped: the weaver sees only
// the view's name. Every position a query can read it from is refused.
func TestEnforceViews_ReadThroughViewRefused(t *testing.T) {
	for _, src := range []string{
		"-- name: Q :many\nSELECT v.id FROM recent_orders AS v\n",
		"-- name: Q :many\nSELECT v.id FROM order_stats AS v\n", // through another view
		"-- name: Q :many\nSELECT v.id FROM RECENT_ORDERS AS v\n",
		"-- name: Q :many\nSELECT v.id FROM public.recent_orders AS v\n",
		"-- name: Q :many\nSELECT a.id FROM accounts AS a LEFT JOIN recent_orders AS v ON v.id = a.id\n",
		"-- name: Q :many\nSELECT a.id FROM accounts AS a WHERE a.id IN (SELECT v.id FROM recent_orders AS v)\n",
		"-- name: Q :many\nSELECT (SELECT count(*) FROM recent_orders) AS n FROM accounts AS a\n",
		"-- name: Q :many\nWITH c AS (SELECT id FROM recent_orders) SELECT c.id FROM c\n",
		"-- name: Q :exec\nUPDATE recent_orders SET id = id\n",
		"-- name: Q :exec\nDELETE FROM recent_orders\n",
		"-- name: Q :exec\nUPDATE accounts SET id = 1 FROM recent_orders AS v WHERE v.id = accounts.id\n",
		"-- name: Q :exec\nINSERT INTO accounts (id) SELECT v.id FROM recent_orders AS v\n",
		"-- name: Q :exec\nINSERT INTO recent_orders (id) VALUES (1) ON CONFLICT (id) DO UPDATE SET id = 2\n",
		// only a non-default @choose case reads the view
		"-- name: Q :many\nSELECT\n@choose(m)\n@case(a) a.id\n@case(b) (SELECT count(*) FROM recent_orders)\n@end AS n FROM accounts AS a\n",
	} {
		diags := enforceViews(t, src, viewCatalog(), tenantPolicy())
		wantCodes(t, src, diags, diagnostics.CodePolicyViewRead)
		if len(diags) == 1 && (!strings.Contains(diags[0].Message, `"orders"`) || !strings.Contains(diags[0].Hint, "@policy-optout: tenant_scope")) {
			t.Errorf("%s\nmessage must name the designated table and the hint the opt-out: %+v", src, diags[0])
		}
	}
}

func TestEnforceViews_Accepted(t *testing.T) {
	for _, src := range []string{
		"-- name: Q :many\nSELECT v.id FROM account_names AS v\n", // reads no designated table
		"-- name: Q :many\nSELECT v.one FROM constants AS v\n",    // reads nothing
		"-- name: Q :many\nSELECT a.id FROM accounts AS a\n",
		"-- name: Q :exec\nINSERT INTO recent_orders (id) VALUES (1)\n", // a plain INSERT filters no row
		"-- name: Q :many\n-- @policy-optout: tenant_scope (all-tenant report)\nSELECT v.id FROM recent_orders AS v\n",
	} {
		wantCodes(t, src, enforceViews(t, src, viewCatalog(), tenantPolicy()))
	}
}

// The policy that designates the view itself scopes it like a table.
func TestEnforceViews_DesignatedViewIsWoven(t *testing.T) {
	p := tenantPolicy()
	p.Tables = append(p.Tables, "recent_orders")
	src := "-- name: Q :many\nSELECT v.id FROM recent_orders AS v\n"
	res := weaveOne(t, src, p)
	noDiags(t, res)
	r, _ := ast.Render(postgres.Profile{}, res.Query, nil)
	if !strings.Contains(r.SQL, "v.tenant_id = $1") {
		t.Fatalf("designated view not woven:\n%s", r.SQL)
	}
	wantCodes(t, src, enforceViewsOn(t, res.Query, viewCatalog(), p))
}

// What a view reads can be unknown: its body was unreadable, or the
// committed catalog predates the record. Both are refused, never
// assumed harmless.
func TestEnforceViews_UnknownReadsRefused(t *testing.T) {
	src := "-- name: Q :many\nSELECT v.id FROM opaque AS v\n"
	diags := enforceViews(t, src, viewCatalog(), tenantPolicy())
	wantCodes(t, src, diags, diagnostics.CodePolicyViewRead)
	if len(diags) == 1 && !strings.Contains(diags[0].Hint, "sqletch generate") {
		t.Errorf("hint must say how to record the reads: %q", diags[0].Hint)
	}

	old := viewCatalog()
	old.ViewReads = false
	for i := range old.Tables {
		old.Tables[i].Reads = nil
	}
	src = "-- name: Q :many\nSELECT v.id FROM account_names AS v\n"
	wantCodes(t, src, enforceViews(t, src, old, tenantPolicy()), diagnostics.CodePolicyViewRead)
}

// secondViewReads is a dialect under its second rules for what a view
// reads (dialect.ViewReadsRecord).
type secondViewReads struct{ postgres.Profile }

func (secondViewReads) ViewReadsVersion() int { return 2 }

// A record made under older rules can leave out what the current ones
// find: a view it calls harmless is refused like one without a record.
func TestEnforceViews_OlderRecordRefused(t *testing.T) {
	prof := secondViewReads{}
	src := "-- name: Q :many\nSELECT v.id FROM account_names AS v\n"
	res := weaveOne(t, src, tenantPolicy())
	noDiags(t, res)
	r, err := ast.Render(prof, res.Query, nil)
	if err != nil {
		t.Fatal(err)
	}
	tree, err := postgres.Frontend{}.Parse(r.SQL)
	if err != nil {
		t.Fatal(err)
	}
	for version, want := range map[int][]diagnostics.Code{0: {diagnostics.CodePolicyViewRead}, 1: {diagnostics.CodePolicyViewRead}, 2: nil, 3: nil} {
		cat := viewCatalog()
		cat.ViewReadsVersion = version
		wantCodes(t, fmt.Sprintf("version %d: %s", version, src),
			EnforceWithCatalog(prof, postgres.Frontend{}, []Policy{tenantPolicy()}, res.Query, tree, r, cat), want...)
	}
}

// An outdated relations record can leave out the view a query reads while it
// holds a harmless one of that name in another schema: the recorded one does
// not say what the query reads.
func TestEnforceViews_OutdatedRecordSameName(t *testing.T) {
	src := "-- name: Q :many\nSELECT count(*) AS n FROM v\n"
	for version, want := range map[int][]diagnostics.Code{
		cache.InheritanceVersion - 1: {diagnostics.CodePolicyViewRead},
		cache.InheritanceVersion:     nil,
	} {
		cat := viewCatalog()
		cat.Inheritance = version
		cat.Tables = append(cat.Tables, cache.Table{Schema: "b", Name: "v", OID: 990, IsView: true,
			Cols: []cache.Column{{Name: "x", Att: 1, TypeOID: 23, TypeName: "int4"}}})
		wantCodes(t, fmt.Sprintf("version %d: %s", version, src), enforceViews(t, src, cat, tenantPolicy()), want...)
	}
}

// The kinds a policy covers decide, as for a designated table.
func TestEnforceViews_KindCoverage(t *testing.T) {
	sel := "-- name: Q :many\nSELECT v.id FROM recent_orders AS v\n"
	upd := "-- name: Q :exec\nUPDATE recent_orders SET id = id\n"
	updRead := "-- name: Q :exec\nUPDATE accounts SET id = 1 FROM recent_orders AS v WHERE v.id = accounts.id\n"
	ins := "-- name: Q :exec\nINSERT INTO accounts (id) SELECT v.id FROM recent_orders AS v\n"

	onlyUpdate := tenantPolicy()
	onlyUpdate.Kinds = []dialect.StmtKind{dialect.StmtUpdate}
	wantCodes(t, sel, enforceViews(t, sel, viewCatalog(), onlyUpdate))
	wantCodes(t, upd, enforceViews(t, upd, viewCatalog(), onlyUpdate), diagnostics.CodePolicyViewRead)
	wantCodes(t, updRead, enforceViews(t, updRead, viewCatalog(), onlyUpdate), diagnostics.CodePolicyViewRead)
	wantCodes(t, ins, enforceViews(t, ins, viewCatalog(), onlyUpdate))

	onlySelect := tenantPolicy()
	onlySelect.Kinds = []dialect.StmtKind{dialect.StmtSelect}
	wantCodes(t, upd, enforceViews(t, upd, viewCatalog(), onlySelect))
	wantCodes(t, updRead, enforceViews(t, updRead, viewCatalog(), onlySelect), diagnostics.CodePolicyViewRead)
	wantCodes(t, ins, enforceViews(t, ins, viewCatalog(), onlySelect), diagnostics.CodePolicyViewRead)
}

// A data-modifying CTE writes the view under its own kind: a policy
// that covers only that kind governs it, whatever the outer statement.
func TestEnforceViews_NestedDML(t *testing.T) {
	onlyDelete := tenantPolicy()
	onlyDelete.Kinds = []dialect.StmtKind{dialect.StmtDelete}
	del := "-- name: Q :many\nWITH d AS (DELETE FROM recent_orders RETURNING id) SELECT d.id FROM d\n"
	wantCodes(t, del, enforceViews(t, del, viewCatalog(), onlyDelete), diagnostics.CodePolicyViewRead)
	upd := "-- name: Q :many\nWITH d AS (UPDATE recent_orders SET id = id RETURNING id) SELECT d.id FROM d\n"
	wantCodes(t, upd, enforceViews(t, upd, viewCatalog(), onlyDelete))
	ups := "-- name: Q :many\nWITH d AS (INSERT INTO recent_orders (id) VALUES (1) ON CONFLICT (id) DO UPDATE SET id = 2 RETURNING id) SELECT d.id FROM d\n"
	wantCodes(t, ups, enforceViews(t, ups, viewCatalog(), onlyDelete))
	// So does a view it reads.
	use := "-- name: Q :many\nWITH d AS (DELETE FROM accounts USING recent_orders r WHERE r.id = accounts.id RETURNING accounts.id) SELECT d.id FROM d\n"
	wantCodes(t, use, enforceViews(t, use, viewCatalog(), onlyDelete), diagnostics.CodePolicyViewRead)
	from := "-- name: Q :many\nWITH d AS (UPDATE accounts SET id = r.id FROM recent_orders r RETURNING accounts.id) SELECT d.id FROM d\n"
	wantCodes(t, from, enforceViews(t, from, viewCatalog(), onlyDelete))
	onlyUpdate := tenantPolicy()
	onlyUpdate.Kinds = []dialect.StmtKind{dialect.StmtUpdate}
	wantCodes(t, ups, enforceViews(t, ups, viewCatalog(), onlyUpdate), diagnostics.CodePolicyViewRead)
	wantCodes(t, del, enforceViews(t, del, viewCatalog(), onlyUpdate))
	// A MERGE writes under the kind of each of its actions.
	merge := func(action string) string {
		return "-- name: Q :many\nWITH m AS (MERGE INTO recent_orders AS r USING users AS u ON u.id = r.id " + action + " RETURNING r.id) SELECT m.id FROM m\n"
	}
	mergeDel, mergeUpd := merge("WHEN MATCHED THEN DELETE"), merge("WHEN MATCHED THEN UPDATE SET id = u.id")
	wantCodes(t, mergeDel, enforceViews(t, mergeDel, viewCatalog(), onlyDelete), diagnostics.CodePolicyViewRead)
	wantCodes(t, mergeDel, enforceViews(t, mergeDel, viewCatalog(), onlyUpdate))
	wantCodes(t, mergeUpd, enforceViews(t, mergeUpd, viewCatalog(), onlyUpdate), diagnostics.CodePolicyViewRead)
	wantCodes(t, mergeUpd, enforceViews(t, mergeUpd, viewCatalog(), onlyDelete))
}

// SQLite UPDATE OR REPLACE deletes the rows it collides with: a policy
// that covers only delete governs its target.
func TestEnforceViews_UpdateOrReplace(t *testing.T) {
	onlyDelete := tenantPolicy()
	onlyDelete.Kinds = []dialect.StmtKind{dialect.StmtDelete}
	onlyDelete.ParamType = "integer"
	run := func(src string) []diagnostics.Diagnostic {
		f, sd := template.NewScanner(sqlite.Profile{}).ScanFile("test.sql", []byte(src))
		if diagnostics.HasErrors(sd) || len(f.Queries) != 1 {
			t.Fatalf("scan: %+v", sd)
		}
		q := f.Queries[0]
		r, err := ast.Render(sqlite.Profile{}, q, nil)
		if err != nil {
			t.Fatal(err)
		}
		tree, err := sqlite.Frontend{}.Parse(r.SQL)
		if err != nil {
			t.Fatal(err)
		}
		return EnforceWithCatalog(sqlite.Profile{}, sqlite.Frontend{}, []Policy{onlyDelete}, q, tree, r, viewCatalog())
	}
	repl := "-- name: Q :exec\nUPDATE OR REPLACE recent_orders SET id = 1\n"
	wantCodes(t, repl, run(repl), diagnostics.CodePolicyViewRead)
	plain := "-- name: Q :exec\nUPDATE recent_orders SET id = 1\n"
	wantCodes(t, plain, run(plain))
}

// An opt-out on a query that reads only the view names an applicable
// policy; one on a query reading an unrelated view does not.
func TestEnforceViews_OptOutApplicability(t *testing.T) {
	src := "-- name: Q :many\n-- @policy-optout: tenant_scope (report)\nSELECT v.id FROM account_names AS v\n"
	wantCodes(t, src, enforceViews(t, src, viewCatalog(), tenantPolicy()), diagnostics.CodePolicyBadOptOut)
}

// Without a catalog nothing is known about views and nothing is checked.
func TestEnforceViews_NoCatalog(t *testing.T) {
	src := "-- name: Q :many\nSELECT v.id FROM recent_orders AS v\n"
	wantCodes(t, src, enforceViews(t, src, nil, tenantPolicy()))
}
