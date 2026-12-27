package postgres

import (
	"slices"
	"testing"
)

func TestFrontend_ColumnAliases(t *testing.T) {
	type rel struct {
		name    string
		list    []string
		renamed bool // JoinColumnsRenamed
	}
	for _, tc := range []struct {
		sql  string
		want []rel
	}{
		{"SELECT 1 FROM a AS x", []rel{{"x", nil, false}}},
		{"SELECT 1 FROM a AS x(p, q), b y(r)", []rel{{"x", []string{"p", "q"}, false}, {"y", []string{"r"}, false}}},
		{"SELECT 1 FROM ONLY a AS x(P, \"Q\")", []rel{{"x", []string{"p", "Q"}, false}}},
		{"SELECT 1 FROM a AS x(p) TABLESAMPLE SYSTEM (1)", []rel{{"x", []string{"p"}, false}}},
		{"DELETE FROM t USING a AS x(p)", []rel{{"t", nil, false}, {"x", []string{"p"}, false}}},
		{"UPDATE t SET v = 1 FROM a AS x(p)", []rel{{"t", nil, false}, {"x", []string{"p"}, false}}},
		{"SELECT 1 FROM (a AS x(p) CROSS JOIN b) AS g", []rel{{"x", []string{"p"}, false}, {"b", nil, false}}},
		{"SELECT 1 FROM c, (a CROSS JOIN b) AS g(p), d", []rel{{"c", nil, false}, {"a", nil, true}, {"b", nil, true}, {"d", nil, false}}},
		{"SELECT 1 FROM ((a CROSS JOIN b) AS g(p) CROSS JOIN c) AS h", []rel{{"a", nil, true}, {"b", nil, true}, {"c", nil, false}}},
		{"SELECT 1 FROM ((a CROSS JOIN b) AS g CROSS JOIN c) AS h(p)", []rel{{"a", nil, true}, {"b", nil, true}, {"c", nil, true}}},
		{"SELECT 1 FROM a JOIN b USING (k) AS g", []rel{{"a", nil, false}, {"b", nil, false}}},
	} {
		tree, err := Frontend{}.Parse(tc.sql)
		if err != nil {
			t.Fatalf("%s: %v", tc.sql, err)
		}
		var got []rel
		for _, r := range tree.Relations() {
			name := r.Alias
			if name == "" {
				name = r.Table
			}
			got = append(got, rel{name, r.ColumnAliases, r.JoinColumnsRenamed})
		}
		if !slices.EqualFunc(got, tc.want, func(a, b rel) bool {
			return a.name == b.name && slices.Equal(a.list, b.list) && a.renamed == b.renamed
		}) {
			t.Errorf("%s: relations %v, want %v", tc.sql, got, tc.want)
		}
	}
}
