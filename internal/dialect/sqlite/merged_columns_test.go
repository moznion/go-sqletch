package sqlite

import (
	"runtime"
	"slices"
	"strings"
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

// The sides are indexes into Relations(), shown here by name.
func TestMergingJoins_Sides(t *testing.T) {
	for _, tc := range []struct{ sql, sides string }{
		{"SELECT 1 FROM a JOIN (b JOIN c ON 1 = 1) JOIN d USING (k) NATURAL JOIN (e CROSS JOIN f)", "a b c d|e f; a b c|d"},
		{"SELECT 1 FROM a JOIN (b NATURAL JOIN c) ON 1 = 1", "b|c"},
		{"SELECT 1 FROM a JOIN (SELECT 1 FROM b JOIN c) AS s ON 1 = 1 JOIN d USING (k)", "a s|d"},
		{"UPDATE t SET x = 1 FROM a JOIN b USING (k)", "a|b"},
	} {
		tree, err := Frontend{}.Parse(tc.sql)
		if err != nil {
			t.Fatalf("%s: %v", tc.sql, err)
		}
		rels := tree.Relations()
		names := func(r dialect.RelRange) string {
			var out []string
			for _, rel := range rels[r.From:r.To] {
				out = append(out, rel.Table+rel.Alias)
			}
			return strings.Join(out, " ")
		}
		var got []string
		for _, j := range tree.MergingJoins() {
			got = append(got, names(j.Left)+"|"+names(j.Right))
		}
		if s := strings.Join(got, "; "); s != tc.sides {
			t.Errorf("%s: sides %q, want %q", tc.sql, s, tc.sides)
		}
	}
}

// The work grows with the number of joins, not with its square. The
// allocated bytes say so without a clock.
func TestMergingJoins_OnePass(t *testing.T) {
	bytes := func(join string, joins int) uint64 {
		tree, err := Frontend{}.Parse("SELECT 1 FROM a" + strings.Repeat(join, joins))
		if err != nil {
			t.Fatal(err)
		}
		var before, after runtime.MemStats
		want := joins
		if strings.Contains(join, " ON ") {
			want = 0
		}
		runtime.ReadMemStats(&before)
		for range 20 {
			if got := tree.MergingJoins(); len(got) != want {
				t.Fatalf("%s: %d merging joins, want %d", join, len(got), want)
			}
		}
		runtime.ReadMemStats(&after)
		return after.TotalAlloc - before.TotalAlloc
	}
	for _, join := range []string{" JOIN b ON 1 = 1", " JOIN b USING (k)", " NATURAL JOIN b"} {
		if small, large := bytes(join, 100), bytes(join, 800); large > 20*small {
			t.Errorf("%s: 8 times the joins take %d times the memory (%d, %d bytes)", join, large/small, small, large)
		}
	}
}
