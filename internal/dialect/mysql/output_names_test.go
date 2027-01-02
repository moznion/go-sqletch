package mysql

import (
	"reflect"
	"testing"

	"github.com/moznion/go-sqletch/internal/dialect"
)

// The nullability analyzer follows output names to their source columns,
// because MySQL reports the source of a derived table's column by name.

func mustParse(t *testing.T, sql string) dialect.Tree {
	t.Helper()
	tr, err := Frontend{}.Parse(sql)
	if err != nil {
		t.Fatal(err)
	}
	return tr
}

func TestTargetItems_Column(t *testing.T) {
	tr := mustParse(t, "SELECT x.r AS n, r, (x.r) AS p, ((r)), x.r + 1 AS e, +x.r, (SELECT x.r) AS s, max(x.r) AS m, x.*, 1 AS l FROM ta AS x")
	want := [][]string{{"x", "r"}, {"r"}, {"x", "r"}, {"r"}, nil, nil, nil, nil, nil, nil}
	items := tr.TargetItems()
	if len(items) != len(want) {
		t.Fatalf("got %d items, want %d", len(items), len(want))
	}
	for i, it := range items {
		if !reflect.DeepEqual(it.Column, want[i]) {
			t.Errorf("item %d: Column = %q, want %q", i, it.Column, want[i])
		}
	}
}

func TestColumnLists(t *testing.T) {
	tr := mustParse(t, "WITH c(p, q) AS (SELECT x.id, x.r FROM ta AS x), d AS (SELECT 1 AS one) "+
		"SELECT l.v FROM c JOIN d ON 1 = 1 JOIN LATERAL (SELECT x.r FROM ta AS x) AS l(v) ON 1 = 1 JOIN (SELECT 1 AS one) AS e ON 1 = 1")
	ctes := tr.CTEs()
	if got, want := ctes[0].Columns, []string{"p", "q"}; !reflect.DeepEqual(got, want) {
		t.Errorf("CTE c: Columns = %q, want %q", got, want)
	}
	if got := ctes[1].Columns; got != nil {
		t.Errorf("CTE d: Columns = %q, want none", got)
	}
	subs := tr.DerivedRels()
	if got, want := subs[0].Columns, []string{"v"}; !reflect.DeepEqual(got, want) {
		t.Errorf("derived table l: Columns = %q, want %q", got, want)
	}
	if got := subs[1].Columns; got != nil {
		t.Errorf("derived table e: Columns = %q, want none", got)
	}
}

func TestDerivedRels_Lateral(t *testing.T) {
	subs := mustParse(t, "SELECT 1 FROM ta JOIN LATERAL (SELECT 1 AS one) AS l ON 1 = 1 JOIN (SELECT 1 AS one) AS e ON 1 = 1").DerivedRels()
	if !subs[0].Lateral || subs[1].Lateral {
		t.Errorf("Lateral = %v, %v, want true, false", subs[0].Lateral, subs[1].Lateral)
	}
}

// The orders are MySQL 8.4's: TestMySQLStarOrder in internal/e2e.
func TestStarMerges(t *testing.T) {
	k := []string{"k"}
	for _, tc := range []struct {
		from  string
		using [][]string
		ok    bool
	}{
		{"a", [][]string{nil}, true},
		{"a, b", [][]string{nil, nil}, true},
		{"a RIGHT JOIN b ON 1 = 1", [][]string{nil, nil}, true},
		{"a JOIN (b JOIN c ON 1 = 1) ON 1 = 1", [][]string{nil, nil, nil}, true},
		{"a JOIN b USING (k)", [][]string{nil, k}, true},
		{"a LEFT JOIN (SELECT 1 AS k, 2 AS m) AS b USING (m, k)", [][]string{nil, {"m", "k"}}, true},
		{"(a JOIN b USING (k)) JOIN c ON 1 = 1 LEFT JOIN d USING (k)", [][]string{nil, k, nil, k}, true},
		{"a NATURAL JOIN b", nil, false},
		{"a NATURAL LEFT JOIN b", nil, false},
		{"a NATURAL JOIN b JOIN c ON 1 = 1", nil, false},
		{"a NATURAL RIGHT JOIN b", nil, false},
		{"a RIGHT JOIN b USING (k)", nil, false},
		{"a RIGHT JOIN b ON 1 = 1 JOIN c USING (k)", nil, false},
		{"a JOIN b USING (k) RIGHT JOIN c ON 1 = 1", nil, false},
		{"a JOIN (b JOIN c ON 1 = 1) USING (k)", nil, false},
		{"a JOIN (b JOIN c USING (k)) ON 1 = 1", nil, false},
		// The parser lists c before b here, and may merge them, too.
		{"a CROSS JOIN (b RIGHT JOIN c ON 1 = 1) LEFT JOIN d ON 1 = 1", nil, false},
		{"a CROSS JOIN (b RIGHT JOIN c USING (k)) LEFT JOIN d ON 1 = 1", nil, false},
		{"a CROSS JOIN (b LEFT JOIN c ON 1 = 1) LEFT JOIN d ON 1 = 1", [][]string{nil, nil, nil, nil}, true},
		{"(a LEFT JOIN b ON a.id = b.id) WHERE @right = 1", [][]string{nil, nil}, true},
	} {
		using, ok := mustParse(t, "SELECT * FROM "+tc.from).(dialect.StarMerger).StarMerges()
		if ok != tc.ok || !reflect.DeepEqual(using, tc.using) {
			t.Errorf("%s: StarMerges() = %q, %v, want %q, %v", tc.from, using, ok, tc.using, tc.ok)
		}
	}
}

// A nested query knows from the statement's text whether its joins are as
// written.
func TestStarMerges_NestedQueries(t *testing.T) {
	const turned = "SELECT * FROM a CROSS JOIN (b RIGHT JOIN c ON 1 = 1) LEFT JOIN d ON 1 = 1"
	const written = "SELECT * FROM a CROSS JOIN (b LEFT JOIN c ON 1 = 1) LEFT JOIN d ON 1 = 1"
	for body, want := range map[string]bool{turned: false, written: true} {
		derived := mustParse(t, "SELECT 1 FROM ("+body+") AS x").DerivedRels()[0].Tree
		nested := mustParse(t, "SELECT 1 FROM (SELECT 1 FROM ("+body+") AS y) AS x").DerivedRels()[0].Tree.DerivedRels()[0].Tree
		cte := mustParse(t, "WITH x AS ("+body+") SELECT 1 FROM x").CTEs()[0].Tree
		branch := mustParse(t, body+" UNION "+body).SetOpBranches()[1]
		for name, sub := range map[string]dialect.Tree{"derived table": derived, "nested derived table": nested, "CTE": cte, "branch": branch} {
			if _, ok := sub.(dialect.StarMerger).StarMerges(); ok != want {
				t.Errorf("%s as a %s: ok = %v, want %v", body, name, ok, want)
			}
		}
	}
}

// Only a SELECT has a star to expand; other statements also have relations.
func TestStarMerges_NotASelect(t *testing.T) {
	for _, sql := range []string{"UPDATE a JOIN b USING (k) SET a.p = 1", "SELECT 1", "SELECT 1 UNION SELECT 2"} {
		if using, ok := mustParse(t, sql).(dialect.StarMerger).StarMerges(); ok || using != nil {
			t.Errorf("%s: StarMerges() = %q, %v, want none", sql, using, ok)
		}
	}
}
