package postgres

import (
	"slices"
	"strings"
	"testing"
)

// Which of these PostgreSQL attributes to a table column is observed by
// TestLateralOuterColumn_Postgres in internal/e2e. An origin is written as its
// path, then a "|" before each cast.
func TestTargetItems_Origins(t *testing.T) {
	for _, tc := range []struct {
		item            string
		origins, column []string
	}{
		{"c", []string{"c"}, []string{"c"}},
		{"t.c", []string{"t.c"}, []string{"t", "c"}},
		{"(t.c)", []string{"t.c"}, []string{"t", "c"}},
		{"s.t.c", []string{"s.t.c"}, []string{"s", "t", "c"}},
		{"t.c::int::int", []string{"t.c"}, nil},
		{"t.*", []string{"t.*"}, nil},
		{"(t).*", []string{"t.*"}, nil},
		{"*", nil, nil},

		// a call with one argument, and a field of a value: the column of a
		// row, or a cast
		{"(t).c", []string{"t.c", "t|c"}, nil},
		{"(t.*).c", []string{"t.c", "t|c"}, nil},
		{"(t::t).c", []string{"t.c", "t|c"}, nil},
		{"c(t)", []string{"t.c", "t|c"}, nil},
		{"c(t.*)", []string{"t.c", "t|c"}, nil},
		{"c(VARIADIC t)", []string{"t.c", "t|c"}, nil},
		{"date(t.c)", []string{"t.c.date", "t.c|date"}, nil},
		{"(t.c).date", []string{"t.c.date", "t.c|date"}, nil},
		{"date(t.c::date)::date", []string{"t.c.date", "t.c|date"}, nil},
		{"s.f(t.c)", []string{"t.c|f"}, nil}, // a qualified name is no column
		{"db.s.f(t.c)", []string{"t.c|f"}, nil},
		{"TREAT(t.c AS integer)", []string{"t.c|int4"}, nil},
		{"(t).c.d", []string{"t.c.d", "t.c|d", "t|c|d"}, nil},
		{"((t).c).d", []string{"t.c.d", "t.c|d", "t|c|d"}, nil},
		{"d(c(t))", []string{"t.c.d", "t.c|d", "t|c|d"}, nil},

		// a cast to a polymorphic type keeps every string column
		{"anyelement(t.c)", []string{"t.c.anyelement", "t.c"}, nil},
		{"(t.c).anyelement", []string{"t.c.anyelement", "t.c"}, nil},
		{`pg_catalog."any"(t.c)`, []string{"t.c"}, nil},
		{"text(s.anyelement(t.c))", []string{"t.c.text", "t.c|text"}, nil},
		{"s.anyelement(text(t.c))", []string{"t.c.text", "t.c|text"}, nil},
		{`"AnyElement"(t.c)`, []string{"t.c.AnyElement", "t.c|AnyElement"}, nil},

		// record keeps the row of a derived table
		{"record(t)", []string{"t.record", "t|record"}, nil},
		{"t.record", []string{"t.record", "t|record"}, []string{"t", "record"}},
		{"(t.record).c", []string{"t.record.c", "t.c", "t.record|c", "t|record|c"}, nil},
		{"(s.record(t)).c", []string{"t.c", "t|record|c"}, nil},
		{"(s.record(s.record(t))).*", []string{"t.*"}, nil},

		{"count(*)", nil, nil},
		{"f(t, u)", nil, nil},
		{"f(x => t.c)", nil, nil},
		{"(t.a)[1]", nil, nil},
		{"(t.a)[1].c", nil, nil},
		{"t.c + 1", nil, nil},
		{"+t.c", nil, nil},
		{"t.c COLLATE \"C\"", nil, nil},
		{"coalesce(t.c)", nil, nil},
		{"(SELECT t.c)", nil, nil},
		{"(ROW(t.c)).f1", nil, nil},
		{"(f(1)).c", nil, nil},
		{"1", nil, nil},
	} {
		items := mustParse(t, "SELECT "+tc.item+" FROM t").TargetItems()
		if len(items) != 1 {
			t.Fatalf("%s: %d items", tc.item, len(items))
		}
		var got []string
		for _, o := range items[0].Origins {
			got = append(got, strings.Join(append([]string{strings.Join(o.Path, ".")}, o.Casts...), "|"))
		}
		if !slices.Equal(got, tc.origins) || !slices.Equal(items[0].Column, tc.column) {
			t.Errorf("%s: Origins = %q, Column = %q, want %q, %q", tc.item, got, items[0].Column, tc.origins, tc.column)
		}
	}
}

// Both readings of each call must not double the origins of nested ones.
func TestTargetItems_OriginsOfNestedCalls(t *testing.T) {
	for _, name := range []string{"record", "int4"} {
		const depth = 60
		sql := "SELECT " + strings.Repeat(name+"(", depth) + "t.c" + strings.Repeat(")", depth) + " FROM t"
		if n := len(mustParse(t, sql).TargetItems()[0].Origins); n == 0 || n > 3*depth {
			t.Errorf("%s: %d origins", name, n)
		}
	}
}

func TestRelations_Renamed(t *testing.T) {
	const sql = "SELECT 1 FROM a, b AS x(k), (SELECT 1) AS d, (SELECT 1) AS e(k)," +
		" (f JOIN g ON true) AS j, h JOIN i USING (k) AS u, l JOIN m USING (k)"
	want := map[string]bool{"a": false, "x": true, "d": false, "e": true, "f": true, "g": true, "h": true, "i": true, "l": false, "m": false}
	lists := map[string][]string{"x": {"k"}} // only a table's own list is reported
	for _, rel := range mustParse(t, sql).Relations() {
		name := rel.Alias
		if name == "" {
			name = rel.Table
		}
		if w, ok := want[name]; !ok || rel.Renamed != w {
			t.Errorf("%s: Renamed = %v, want %v (known %v)", name, rel.Renamed, w, ok)
		}
		if !slices.Equal(rel.ColumnAliases, lists[name]) || rel.JoinColumnsRenamed {
			t.Errorf("%s: ColumnAliases = %q, want %q (JoinColumnsRenamed %v)", name, rel.ColumnAliases, lists[name], rel.JoinColumnsRenamed)
		}
		delete(want, name)
	}
	if len(want) != 0 {
		t.Errorf("missing relations: %v", want)
	}
}

// The flags of an inner join stay when an outer join without an alias
// contains it.
func TestRelations_RenamedInNestedJoin(t *testing.T) {
	for _, rel := range mustParse(t, "SELECT 1 FROM (a JOIN b ON true) AS j JOIN c ON true").Relations() {
		if want := rel.Table != "c"; rel.Renamed != want || rel.JoinAliasHidden != want {
			t.Errorf("%s: Renamed = %v, JoinAliasHidden = %v, want %v", rel.Table, rel.Renamed, rel.JoinAliasHidden, want)
		}
	}
}

// Derived pairs a relation with its entry of DerivedRels, whatever its alias.
func TestRelations_Derived(t *testing.T) {
	for sql, want := range map[string][]int{
		"SELECT 1 FROM a, (SELECT 1), f(), (b JOIN (SELECT 2) AS d ON true) AS j, (SELECT 3) AS d": {0, 1, 0, 0, 2, 3},
		"UPDATE a SET n = 1 FROM (SELECT 1) AS d JOIN b ON true JOIN (SELECT 2) AS e ON true":      {0, 1, 0, 2},
		"DELETE FROM a USING (SELECT 1) AS d, (SELECT 2) AS d":                                     {0, 1, 2},
	} {
		tree := mustParse(t, sql)
		derived := tree.DerivedRels()
		var got []int
		for _, rel := range tree.Relations() {
			got = append(got, rel.Derived)
			if rel.Derived > 0 && derived[rel.Derived-1].Alias != rel.Alias {
				t.Errorf("%s: %q is paired with %q", sql, rel.Alias, derived[rel.Derived-1].Alias)
			}
		}
		if !slices.Equal(got, want) {
			t.Errorf("%s: Derived = %v, want %v", sql, got, want)
		}
	}
}

// The server accepts an alias on a star and ignores it.
func TestTargetItems_StarHasNoName(t *testing.T) {
	for _, tc := range []struct{ item, want string }{
		{"t.* AS n", ""}, {"(t).* AS n", ""}, {"(f()).* AS n", ""}, {"(t).c AS n", "n"}, {"t.c AS n", "n"},
	} {
		if got := mustParse(t, "SELECT "+tc.item+" FROM t").TargetItems()[0].Name; got != tc.want {
			t.Errorf("%s: Name = %q, want %q", tc.item, got, tc.want)
		}
	}
}

// The column list of a join group renames the columns of every relation in it.
func TestRelations_ColumnListOfAJoinGroup(t *testing.T) {
	const sql = "SELECT 1 FROM ((a JOIN b ON true) AS i JOIN c ON true) AS j(k) JOIN (d JOIN e ON true) AS l ON true"
	for _, rel := range mustParse(t, sql).Relations() {
		if want := rel.Table < "d"; rel.JoinColumnsRenamed != want {
			t.Errorf("%s: JoinColumnsRenamed = %v, want %v", rel.Table, rel.JoinColumnsRenamed, want)
		}
	}
}

func TestDerivedRels_Lateral(t *testing.T) {
	ds := mustParse(t, "SELECT 1 FROM a JOIN LATERAL (SELECT 1) AS l ON true JOIN (SELECT 1) AS d ON true").DerivedRels()
	if len(ds) != 2 || !ds[0].Lateral || ds[1].Lateral {
		t.Errorf("DerivedRels() = %+v, want l LATERAL and d not", ds)
	}
}

func TestCTEs_Columns(t *testing.T) {
	cs := mustParse(t, "WITH c(k, v) AS (SELECT 1, 2), d AS (SELECT 1) SELECT 1 FROM c, d").CTEs()
	if len(cs) != 2 || !slices.Equal(cs[0].Columns, []string{"k", "v"}) || cs[1].Columns != nil {
		t.Errorf("CTEs() = %+v, want columns k, v on c only", cs)
	}
}
