package sqlite

import (
	"slices"
	"testing"

	"github.com/moznion/go-sqletch/internal/dialect"
)

func TestMergedColumns(t *testing.T) {
	for _, tc := range []struct {
		sql     string
		using   []string
		natural bool
	}{
		{"SELECT 1", nil, false},
		{"SELECT 1 FROM a", nil, false},
		{"SELECT 1 FROM a, b JOIN c ON 1 = 1", nil, false},
		{"SELECT 1 FROM a JOIN b USING (k, m)", []string{"k", "m"}, false},
		{"SELECT 1 FROM a LEFT JOIN b USING (k) JOIN c ON 1 = 1", []string{"k"}, false},
		{"SELECT 1 FROM a JOIN (b JOIN c USING (k)) ON 1 = 1", []string{"k"}, false},
		{"SELECT 1 FROM a NATURAL JOIN b", nil, true},
		{"SELECT 1 FROM a NATURAL LEFT JOIN b JOIN c USING (k)", []string{"k"}, true},
		{"SELECT 1 FROM (SELECT 1 AS k FROM a JOIN b USING (m)) AS d JOIN c ON 1 = 1", nil, false},
		{"UPDATE t SET x = 1 FROM a JOIN b USING (k)", []string{"k"}, false},
		{"DELETE FROM t", nil, false},
	} {
		tree, err := Frontend{}.Parse(tc.sql)
		if err != nil {
			t.Fatalf("%s: %v", tc.sql, err)
		}
		using, natural := tree.MergedColumns()
		if !slices.Equal(using, tc.using) || natural != tc.natural {
			t.Errorf("%s: MergedColumns() = %q, %v, want %q, %v", tc.sql, using, natural, tc.using, tc.natural)
		}
	}
}

func TestUnsettledQualifiers(t *testing.T) {
	for _, tc := range []struct {
		sql  string
		want []string
	}{
		{"SELECT 1", nil},
		{"SELECT 1 FROM a JOIN (b CROSS JOIN c)", nil},
		{"SELECT 1 FROM (SELECT 1 FROM (a CROSS JOIN b) AS g) AS d", nil},
		{"SELECT 1 FROM (a CROSS JOIN b AS x) AS g", []string{"g", "a", "x"}},
		{"SELECT 1 FROM c JOIN ((a CROSS JOIN b) AS h CROSS JOIN (SELECT 1) AS d) AS g", []string{"g", "a", "b", "d", "h", "a", "b"}},
		{"SELECT 1 FROM json_each('[1]') JOIN json_each('[2]') AS e", []string{"json_each"}},
		{"UPDATE t SET x = 1 FROM (a CROSS JOIN b) AS g", []string{"g", "a", "b"}},
		{"DELETE FROM t", nil},
	} {
		tree, err := Frontend{}.Parse(tc.sql)
		if err != nil {
			t.Fatalf("%s: %v", tc.sql, err)
		}
		if got := tree.(dialect.UnsettledQualifiers).UnsettledQualifiers(); !slices.Equal(got, tc.want) {
			t.Errorf("%s: UnsettledQualifiers() = %q, want %q", tc.sql, got, tc.want)
		}
	}
}
