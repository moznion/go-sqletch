package mysql

import (
	"reflect"
	"testing"

	"github.com/moznion/go-sqletch/internal/cache"
)

// A view that names a relation of another database is unknown: that
// relation may be a view, and the snapshot holds one database.
func TestViewReadsOf(t *testing.T) {
	views := map[string]uint32{"v_local": 10, "v_cross": 11}
	direct, unknown := viewReadsOf(views, []viewUsage{
		{view: "v_local", schema: "app", name: "orders", local: true},
		{view: "v_cross", schema: "app", name: "orders", local: true},
		{view: "v_cross", schema: "reporting", name: "all_orders"},
		{view: "not_in_catalog", schema: "app", name: "orders", local: true},
	})
	wantDirect := map[uint32][]cache.RelName{
		10: {{Schema: "app", Name: "orders"}},
		11: {{Schema: "app", Name: "orders"}, {Schema: "reporting", Name: "all_orders"}},
	}
	if !reflect.DeepEqual(direct, wantDirect) {
		t.Errorf("direct %v, want %v", direct, wantDirect)
	}
	if !reflect.DeepEqual(unknown, map[uint32]bool{11: true}) {
		t.Errorf("unknown %v, want only the cross-database view", unknown)
	}
}

// An account without SHOW VIEW on a view, or without a privilege on a
// table it reads, does not see the usage row. The view's body completes
// the record, and a view whose body does not is unknown.
func TestCompleteReads(t *testing.T) {
	cat := &cache.Catalog{Tables: []cache.Table{
		{Schema: "app", Name: "orders", OID: 1},
		{Schema: "app", Name: "acc", OID: 2},
	}}
	rel := func(s, n string) cache.RelName { return cache.RelName{Schema: s, Name: n} }
	both := []cache.RelName{rel("app", "acc"), rel("app", "orders")}
	if _, err := (Frontend{}).Parse("select `j`.`v` AS `v` from json_table('[1]', '$[*]' columns (`v` int path '$')) `j`"); err == nil {
		t.Error("the parser reads JSON_TABLE: the cases named syntax_the_parser_lacks need another form")
	}
	views := map[string]uint32{}
	var defs []viewDefinition
	var usage []viewUsage
	cases := []struct {
		name, body string
		usage      []string
		reads      []cache.RelName
		unknown    bool
	}{
		{name: "all_seen", body: "select 1 AS `x` from `app`.`orders` join `app`.`acc`", usage: []string{"acc", "orders"}, reads: both},
		{name: "row_hidden", body: "select 1 AS `x` from `app`.`orders` join `app`.`acc`", usage: []string{"acc"}, reads: both},
		{name: "in_a_subquery", body: "select 1 AS `x` from `app`.`acc` where `app`.`acc`.`id` in (select `app`.`orders`.`id` from `app`.`orders`)", usage: []string{"acc"}, reads: both},
		{name: "cte", body: "with `c` as (select `app`.`orders`.`id` AS `id` from `app`.`orders`) select `c`.`id` AS `id` from `c`", reads: []cache.RelName{rel("app", "orders")}},
		{name: "reads_nothing", body: "select 1 AS `x`"},
		{name: "body_hidden", usage: []string{"acc"}, reads: []cache.RelName{rel("app", "acc")}, unknown: true},
		{name: "body_does_not_lex", body: "select 'x", unknown: true},
		{name: "syntax_the_parser_lacks", body: "select `j`.`v` AS `v` from ((`app`.`orders` `o` join json_table(`o`.`tags`, '$[*]' columns (`v` int path '$')) `j`) left join `app`.`acc` on((`app`.`acc`.`id` = 1)))", reads: both},
		{name: "syntax_the_parser_lacks_no_table", body: "select `j`.`v` AS `v` from json_table('[1]', '$[*]' columns (`v` int path '$')) `j`"},
		{name: "from_in_a_function", body: "select extract(year from `o`.`at`) AS `y`,(select max(`a`.`id`) from `app`.`acc` `a`) AS `m` from (`app`.`orders` `o` join json_table('[1]', '$[*]' columns (`v` int path '$')) `j`)", reads: both},
		{name: "set_operation_in_parentheses", body: "select `q`.`v` AS `v` from (((select `j`.`v` AS `v` from json_table('[1]', '$[*]' columns (`v` int path '$')) `j` limit 1) union all select `app`.`orders`.`id` AS `id` from `app`.`orders`)) `q`", reads: []cache.RelName{rel("app", "orders")}},
		{name: "parenthesized_operands", body: "(select `j`.`v` AS `v` from json_table('[1]', '$[*]' columns (`v` int path '$')) `j`) union all (select `app`.`orders`.`id` AS `id` from `app`.`orders`)", reads: []cache.RelName{rel("app", "orders")}},
		{name: "fallback_lateral_and_cte", body: "with `c` (`x`) as (select `app`.`acc`.`id` AS `id` from `app`.`acc`) select 1 AS `n` from ((`c` join json_table('[1]', '$[*]' columns (`v` int path '$')) `j`) left join lateral (select `app`.`orders`.`id` AS `id` from `app`.`orders`) `l` on(true))", reads: both},
		{name: "fallback_trim", body: "select trim(leading 'x' from `o`.`tags`) AS `t` from (`app`.`orders` `o` join json_table('[1]', '$[*]' columns (`v` int path '$')) `j`)", reads: []cache.RelName{rel("app", "orders")}},
		{name: "fallback_stored_function", body: "select `app`.`f`(1) AS `t`,`app`.`orders`.`id` AS `id` from (`app`.`orders` join json_table('[1]', '$[*]' columns (`v` int path '$')) `j`)", reads: []cache.RelName{rel("app", "orders")}},
		{name: "fallback_bare_name", body: "select 1 AS `t` from (`orders` join json_table('[1]', '$[*]' columns (`v` int path '$')) `j`)", unknown: true},
		{name: "fallback_unquoted_name", body: "select 1 AS `t` from (app.orders join json_table('[1]', '$[*]' columns (`v` int path '$')) `j`)", unknown: true},
		{name: "fallback_unknown_source", body: "select 1 AS `t` from (xml_table('a') `x` join json_table('[1]', '$[*]' columns (`v` int path '$')) `j`)", unknown: true},
		{name: "fallback_comma_list", body: "select 1 AS `t` from json_table('[1]', '$[*]' columns (`v` int path '$')) `j`, `app`.`orders` `o`", unknown: true},
		{name: "fallback_table_statement", body: "select 1 AS `t` from json_table('[1]', '$[*]' columns (`v` int path '$')) `j` union all table `app`.`orders`", unknown: true},
		{name: "parsed_bare_name", body: "select 1 AS `t` from `orders`", unknown: true},
		{name: "another_case", body: "select 1 AS `x` from `APP`.`Orders`", reads: []cache.RelName{rel("app", "orders")}},
		{name: "relation_hidden", body: "select 1 AS `x` from `app`.`secret_v`", reads: []cache.RelName{rel("app", "secret_v")}, unknown: true},
		{name: "other_database", body: "select 1 AS `x` from `rep`.`orders`", reads: []cache.RelName{rel("rep", "orders")}, unknown: true},
		{name: "no_definition_row", unknown: true},
	}
	for i, tc := range cases {
		oid := uint32(10 + i)
		cat.Tables = append(cat.Tables, cache.Table{Schema: "app", Name: tc.name, OID: oid, IsView: true})
		views[tc.name] = oid
		if tc.name != "no_definition_row" {
			defs = append(defs, viewDefinition{view: tc.name, body: tc.body, schema: "app"})
		}
		for _, u := range tc.usage {
			usage = append(usage, viewUsage{view: tc.name, schema: "app", name: u, local: true})
		}
	}
	direct, unknown := viewReadsOf(views, usage)
	completeReads(cat, true, views, defs, direct, unknown)
	cat.SetViewReads(direct, unknown)
	for _, tc := range cases {
		tbl := cat.Lookup(tc.name)
		if !reflect.DeepEqual(tbl.Reads, tc.reads) || tbl.ReadsUnknown != tc.unknown {
			t.Errorf("%s: reads %v, unknown %v; want %v, %v", tc.name, tbl.Reads, tbl.ReadsUnknown, tc.reads, tc.unknown)
		}
	}
}

// Where the server tells `Orders` from `orders` (lower_case_table_names
// 0), a body that names `Orders` next to a visible `orders` names another
// relation, one hidden from the account.
func TestCompleteReads_CaseSensitiveServer(t *testing.T) {
	for _, tc := range []struct {
		fold    bool
		reads   string
		unknown bool
	}{{false, "Orders", true}, {true, "orders", false}} {
		cat := &cache.Catalog{Tables: []cache.Table{
			{Schema: "app", Name: "orders", OID: 1},
			{Schema: "app", Name: "v", OID: 2, IsView: true},
		}}
		direct, unknown := map[uint32][]cache.RelName{}, map[uint32]bool{}
		completeReads(cat, tc.fold, map[string]uint32{"v": 2}, []viewDefinition{{view: "v", body: "select 1 AS `x` from `app`.`Orders`", schema: "app"}}, direct, unknown)
		want := []cache.RelName{{Schema: "app", Name: tc.reads}}
		if !reflect.DeepEqual(direct[2], want) || unknown[2] != tc.unknown {
			t.Errorf("names fold=%v: reads %v, unknown %v; want %v, %v", tc.fold, direct[2], unknown[2], want, tc.unknown)
		}
	}
}
