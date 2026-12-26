package postgres

import (
	"slices"
	"testing"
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
		{"SELECT 1 FROM (a FULL JOIN b USING (k)) AS j, c", []string{"k"}, false},
		{"DELETE FROM t USING a JOIN b USING (k)", []string{"k"}, false},
		{"UPDATE t SET x = 1 FROM a JOIN b USING (k)", []string{"k"}, false},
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
