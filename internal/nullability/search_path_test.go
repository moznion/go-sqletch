package nullability

import (
	"slices"
	"testing"

	"github.com/moznion/go-sqletch/internal/ast"
	"github.com/moznion/go-sqletch/internal/cache"
	"github.com/moznion/go-sqletch/internal/dialect"
	"github.com/moznion/go-sqletch/internal/dialect/postgres"
)

// Tables of two schemas share the name users, and the search path decides which
// one it reads without a schema. The engine's side is TestNullabilitySearchPath
// in internal/e2e.
func TestAnalyze_TableNameInTwoSchemas(t *testing.T) {
	const public, app, view, teams = 1, 2, 3, 4
	table := func(schema, name string, oid uint32, n bool) cache.Table {
		return cache.Table{Schema: schema, Name: name, OID: oid, Cols: []cache.Column{
			{Name: "id", Att: 1, TypeOID: 20, NotNull: true}, {Name: "n", Att: 2, TypeOID: 20, NotNull: n}}}
	}
	cat := &cache.Catalog{Inheritance: cache.InheritanceVersion, Tables: []cache.Table{
		table("app", "users", app, false), table("public", "users", public, true),
		table("app", "squads", view, false), table("public", "squads", 5, true),
		table("public", "teams", teams, true),
	}}
	cat.Tables[0].Cols = append(cat.Tables[0].Cols, cache.Column{Name: "extra", Att: 3, TypeOID: 20})
	cat.Tables[2].IsView = true
	cat.Tables[2].Cols[0].NotNull = false
	from := func(oid uint32, att int16) dialect.ColumnDesc {
		return dialect.ColumnDesc{Name: "c", SrcRel: oid, SrcAtt: att}
	}
	expr := dialect.ColumnDesc{Name: "c"}
	for _, tc := range []struct {
		name, sql string
		cols      []dialect.ColumnDesc
		want      []bool // nullable
	}{
		{"a source column is the reported table's", "SELECT u.id, u.n FROM users AS u",
			[]dialect.ColumnDesc{from(app, 1), from(app, 2)}, []bool{false, true}},
		{"and so under the other search path", "SELECT u.id, u.n FROM users AS u",
			[]dialect.ColumnDesc{from(public, 1), from(public, 2)}, []bool{false, false}},
		{"strict aggregate", "SELECT max(u.n) FROM users AS u GROUP BY u.id", []dialect.ColumnDesc{expr}, []bool{true}},
		{"strict aggregate over a qualified table", "SELECT max(u.n) FROM public.users AS u GROUP BY u.id", []dialect.ColumnDesc{expr}, []bool{false}},
		{"filter", "SELECT p.n FROM teams AS t LEFT JOIN public.users AS p ON p.id = t.id JOIN users AS u ON u.id = t.id WHERE u.n IS NOT NULL",
			[]dialect.ColumnDesc{from(public, 2)}, []bool{true}},
		{"strict aggregate over a column NOT NULL in both", "SELECT max(u.id) FROM users AS u GROUP BY u.n", []dialect.ColumnDesc{expr}, []bool{false}},
		{"strict aggregate over a bare name", "SELECT max(n) FROM users AS u GROUP BY u.id", []dialect.ColumnDesc{expr}, []bool{true}},
		{"filter on the only instance", "SELECT u.n FROM users AS u WHERE u.n IS NOT NULL", []dialect.ColumnDesc{from(app, 2)}, []bool{false}},
		{"filter on a column that one table lacks", "SELECT u.extra FROM users AS u WHERE extra IS NOT NULL", []dialect.ColumnDesc{from(app, 3)}, []bool{true}},
		{"null extension", "SELECT a.id, u.id FROM app.users AS a LEFT JOIN users AS u ON u.id = 9",
			[]dialect.ColumnDesc{from(app, 1), from(app, 1)}, []bool{true, true}},
		{"a null-extended LATERAL body returns a column both have", "SELECT d.id FROM users AS u LEFT JOIN LATERAL (SELECT u.id) AS d ON false",
			[]dialect.ColumnDesc{from(app, 1)}, []bool{true}},
		{"a view beside a table", "SELECT s.id, t.id FROM squads AS s CROSS JOIN teams AS t",
			[]dialect.ColumnDesc{from(view, 1), from(teams, 1)}, []bool{true, false}},
		{"a qualified view", "SELECT t.id FROM app.squads AS s CROSS JOIN teams AS t",
			[]dialect.ColumnDesc{from(teams, 1)}, []bool{true}},
	} {
		tree, err := postgres.Frontend{}.Parse(tc.sql)
		if err != nil {
			t.Fatal(err)
		}
		// The order of the catalog must not matter.
		for range 2 {
			slices.Reverse(cat.Tables)
			got := Analyze(postgres.Profile{}, tree, ast.Rendering{SQL: tc.sql}, dialect.Desc{Columns: tc.cols}, cat, nil)
			if !slices.Equal(got, tc.want) {
				t.Errorf("%s (%s.%s first): nullable = %v, want %v", tc.name, cat.Tables[0].Schema, cat.Tables[0].Name, got, tc.want)
			}
		}
	}
}
