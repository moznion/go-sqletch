package policy

import (
	"slices"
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
	cols := func(names ...string) (out []cache.Column) {
		for i, c := range names {
			out = append(out, cache.Column{Name: c, Att: int16(i + 1)})
		}
		return out
	}
	cat := &cache.Catalog{ViewReads: true, ViewReadsVersion: mysql.Profile{}.ViewReadsVersion(), Tables: []cache.Table{
		{Schema: "app", Name: "all_orders", OID: 1, Cols: cols("id", "tenant_id", "total")},
		{Schema: "app", Name: "orders", OID: 2, Cols: cols("id", "tenant_id", "total")},
		{Schema: "app", Name: "orders_2026", OID: 3, Cols: cols("id", "tenant_id", "total")},
		{Schema: "app", Name: "all_view", OID: 4, IsView: true, Reads: []cache.RelName{n("all_orders")}},
		{Schema: "app", Name: "recent", OID: 5, Cols: cols("id", "tenant_id", "total")},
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
	return enforceMergeIn(t, mergeCatalog(), src, tables...)
}

func enforceMergeIn(t *testing.T, cat *cache.Catalog, src string, tables ...string) []diagnostics.Diagnostic {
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
	return EnforceWithCatalog(mysql.Profile{}, mysql.Frontend{}, []Policy{pol}, res.Query, tree, r, cat)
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

// MySQL maps the columns of a MERGE table to those of its members by
// position, so a conjunct on a designated MERGE table scopes a member only
// when the names agree at every position (design 14 §11.51).
func TestEnforceMergeTables_ColumnPositions(t *testing.T) {
	const (
		read   = "-- name: Q :many\nSELECT a.id FROM all_orders AS a\n"
		update = "-- name: Q :exec\nUPDATE all_orders SET total = 0\n"
		remove = "-- name: Q :exec\nDELETE FROM all_orders\n"
		member = "-- name: Q :many\nSELECT o.id FROM orders AS o\n"
		view   = "-- name: Q :many\nSELECT v.id FROM all_view AS v\n"
		insert = "-- name: Q :exec\nINSERT INTO all_orders (id) VALUES (1)\n"
		optOut = "-- name: Q :many\n-- @policy-optout: tenant_scope (report)\nSELECT a.id FROM all_orders AS a\n"
	)
	table := func(cat *cache.Catalog, name string) *cache.Table { return cat.Lookup(name) }
	swap := func(name string) func(*cache.Catalog) {
		return func(cat *cache.Catalog) {
			c := table(cat, name).Cols
			c[1].Name, c[2].Name = c[2].Name, c[1].Name
		}
	}
	// typed gives tenant_id a type and a collation in the members and in
	// the MERGE table.
	typed := func(memberType, memberColl, mergeType, mergeColl string) func(*cache.Catalog) {
		return func(cat *cache.Catalog) {
			for _, n := range []string{"orders", "orders_2026"} {
				c := &table(cat, n).Cols[1]
				c.TypeName, c.Collation = memberType, memberColl
			}
			c := &table(cat, "all_orders").Cols[1]
			c.TypeName, c.Collation = mergeType, mergeColl
		}
	}
	all := "orders orders_2026 all_orders all_view"
	for _, tc := range []struct {
		name   string
		edit   func(*cache.Catalog)
		src    string
		tables string
		says   string // "" = accepted
	}{
		{"same order", func(*cache.Catalog) {}, read, all, ""},
		{"swapped, read", swap("orders"), read, all, `column 2 of "all_orders" is "tenant_id", and that of its member "orders" is "total"`},
		{"swapped, MERGE table alone designated", swap("orders"), read, "all_orders", `member "orders"`},
		{"swapped, update", swap("orders"), update, all, `member "orders"`},
		{"swapped, delete", swap("orders"), remove, all, `member "orders"`},
		{"one member of two", swap("orders_2026"), read, all, `member "orders_2026"`},
		{"swapped, through a designated view", swap("orders"), view, all, `view "all_view", which reads table "all_orders"`},
		{"swapped, view alone designated", swap("orders"), view, "all_view", `member "orders"`},
		{"swapped, member read", swap("orders"), member, all, ""},
		{"swapped, plain insert", swap("orders"), insert, all, ""},
		{"swapped, opt-out", swap("orders"), optOut, all, ""},
		{"case alone", func(cat *cache.Catalog) { table(cat, "orders").Cols[1].Name = "TENANT_ID" }, read, all, ""},
		{"case as the server folds it", func(cat *cache.Catalog) {
			table(cat, "orders").Cols[2].Name, table(cat, "all_orders").Cols[2].Name = "É", "é"
			table(cat, "orders_2026").Cols[2].Name = "é"
		}, read, all, ""},
		{"a name the server does not fold", func(cat *cache.Catalog) { table(cat, "orders").Cols[1].Name = "tenant_ıd" }, read, all, `member "orders"`},
		// The server compares how a value is stored, not what it means.
		{"label order", typed("enum('a','b')", "", "enum('b','a')", ""), read, all, `column 2 of "all_orders" is enum('b','a'), and that of its member "orders" is enum('a','b')`},
		{"label case", typed("enum('a')", "", "enum('A')", ""), read, all, `member "orders"`},
		{"signedness", typed("bigint", "", "bigint unsigned", ""), update, all, `member "orders"`},
		{"collation", typed("varchar(8)", "utf8mb4_bin", "varchar(8)", "utf8mb4_0900_ai_ci"), read, all,
			`column 2 of "all_orders" is varchar(8) COLLATE utf8mb4_0900_ai_ci, and that of its member "orders" is varchar(8) COLLATE utf8mb4_bin`},
		{"collation, through a designated view", typed("varchar(8)", "utf8mb4_bin", "varchar(8)", "utf8mb4_0900_ai_ci"), view, all, `member "orders"`},
		{"same type and collation", typed("varchar(8)", "utf8mb4_bin", "varchar(8)", "utf8mb4_bin"), read, all, ""},
		{"fewer columns", func(cat *cache.Catalog) { o := table(cat, "orders"); o.Cols = o.Cols[:2] }, read, all, `member "orders"`},
		{"more columns", func(cat *cache.Catalog) {
			o := table(cat, "orders")
			o.Cols = append(o.Cols, cache.Column{Name: "extra", Att: 4})
		}, read, all, `member "orders"`},
		// An account sees only the columns it has a right on.
		{"hidden column", func(cat *cache.Catalog) {
			for _, n := range []string{"orders", "all_orders"} {
				c := table(cat, n).Cols
				table(cat, n).Cols = []cache.Column{c[0], {Name: "tenant_id", Att: 3}}
			}
		}, read, all, `member "orders"`},
		// The visible columns agree, and have no gap: only the record says
		// that more follow.
		{"hidden trailing columns", func(cat *cache.Catalog) {
			for _, n := range []string{"orders", "orders_2026", "all_orders"} {
				table(cat, n).Cols = table(cat, n).Cols[:1]
			}
			table(cat, "all_orders").ColumnsHidden = true
		}, view, all, `may not see every column of "all_orders"`},
		{"no columns", func(cat *cache.Catalog) { table(cat, "orders").Cols, table(cat, "all_orders").Cols = nil, nil }, read, all, `member "orders"`},
		{"member outside the snapshot", func(cat *cache.Catalog) {
			cat.Tables = slices.DeleteFunc(cat.Tables, func(t cache.Table) bool { return t.Name == "orders" })
		}, read, all, `member "app.orders" is not in the schema snapshot`},
		{"member of another database", func(cat *cache.Catalog) {
			cat.Inherits[0].Child = cache.RelName{Schema: "archive", Name: "orders"}
		}, read, all, `member "archive.orders" is not in the schema snapshot`},
		{"designated view of unknown reads", func(cat *cache.Catalog) {
			swap("orders")(cat)
			v := table(cat, "all_view")
			v.Reads, v.ReadsUnknown = nil, true
		}, view, all, `"all_view"`},
		{"designated view of unknown reads, same order", func(cat *cache.Catalog) {
			v := table(cat, "all_view")
			v.Reads, v.ReadsUnknown = nil, true
		}, view, all, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cat := mergeCatalog()
			tc.edit(cat)
			diags := enforceMergeIn(t, cat, tc.src, strings.Fields(tc.tables)...)
			if tc.says == "" {
				wantCodes(t, tc.src, diags)
				return
			}
			wantCodes(t, tc.src, diags, diagnostics.CodePolicyViewRead)
			if len(diags) == 1 && (!strings.Contains(diags[0].Message, tc.says) || !strings.Contains(diags[0].Hint, "same order") || !strings.Contains(diags[0].Hint, "@policy-optout")) {
				t.Errorf("message: %s\nhint: %s", diags[0].Message, diags[0].Hint)
			}
		})
	}
}

// A catalog of an older relations version does not say which tables are
// MERGE tables, so a designated name can be one that mixes columns.
func TestEnforceMergeTables_OutdatedRecord(t *testing.T) {
	for _, tc := range []struct {
		src     string
		refused bool
	}{
		{"-- name: Q :many\nSELECT a.id FROM all_orders AS a\n", true},
		{"-- name: Q :exec\nDELETE FROM all_orders\n", true},
		{"-- name: Q :many\nSELECT v.id FROM all_view AS v\n", true},
		{"-- name: Q :exec\nINSERT INTO all_orders (id) VALUES (1)\n", false},
		{"-- name: Q :many\n-- @policy-optout: tenant_scope (report)\nSELECT a.id FROM all_orders AS a\n", false},
	} {
		cat := mergeCatalog()
		cat.Inheritance, cat.Inherits = mysql.Profile{}.RelationsVersion()-1, nil
		diags := enforceMergeIn(t, cat, tc.src, "orders", "orders_2026", "all_orders", "all_view")
		if !tc.refused {
			wantCodes(t, tc.src, diags)
			continue
		}
		wantCodes(t, tc.src, diags, diagnostics.CodePolicyViewRead)
		if len(diags) == 1 && (!strings.Contains(diags[0].Message, "older sqletch") || !strings.Contains(diags[0].Hint, "sqletch generate")) {
			t.Errorf("%+v", diags[0])
		}
	}
}

// The remedy for an undesignated MERGE table names the condition under
// which designating it helps.
func TestEnforceMergeTables_HintNamesTheColumns(t *testing.T) {
	diags := enforceMerge(t, "-- name: Q :many\nSELECT a.id FROM all_orders AS a\n", "orders")
	if len(diags) != 1 || !strings.Contains(diags[0].Hint, "same order") {
		t.Errorf("%+v", diags)
	}
}
