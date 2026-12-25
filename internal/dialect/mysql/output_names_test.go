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
