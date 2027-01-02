package postgres

import (
	"fmt"
	"runtime"
	"strings"
	"testing"
)

// ColRef.Visible is a part of Relations, so a FROM clause that Relations
// does not list gets none.
func TestColumnRefs_Visible(t *testing.T) {
	for _, tt := range []struct{ sql, want string }{
		{"SELECT 1 FROM a JOIN b ON x = 1, LATERAL (SELECT x) AS c, d WHERE x = 1", "{0 2} {0 2} {0 0}"},
		{"SELECT 1 FROM a CROSS JOIN (b JOIN c ON x = 1)", "{1 3}"},
		{"SELECT 1 FROM a CROSS JOIN (b JOIN LATERAL (SELECT x) AS c ON 1 = 1)", "{0 2}"},
		{"UPDATE w SET k = 1 FROM a JOIN b ON x = 1, f(x)", "{1 3} {1 3}"},
		{"DELETE FROM w USING a JOIN b ON x = 1 WHERE x = 1", "{1 3} {0 0}"},
		{"INSERT INTO w SELECT 1 FROM a JOIN b ON x = 1", "{0 0}"},
		{"SELECT 1 FROM a JOIN b ON x = 1 UNION SELECT 1 FROM a JOIN b ON x = 1", "{0 0} {0 0}"},
	} {
		tree, err := Frontend{}.Parse(tt.sql)
		if err != nil {
			t.Fatal(err)
		}
		got := ""
		for i, cr := range tree.ColumnRefs() {
			if i > 0 {
				got += " "
			}
			got += fmt.Sprint(cr.Visible)
		}
		if got != tt.want {
			t.Errorf("%s: Visible = %s, want %s", tt.sql, got, tt.want)
		}
	}
}

// Each ON of a chain sees more relations than the one before it. The
// memory still grows with the number of joins, not with its square.
func TestColumnRefs_JoinChainMemory(t *testing.T) {
	bytes := func(joins int) uint64 {
		tree, err := Frontend{}.Parse("SELECT 1 FROM a" + strings.Repeat(" JOIN b ON x = 1", joins))
		if err != nil {
			t.Fatal(err)
		}
		var before, after runtime.MemStats
		runtime.ReadMemStats(&before)
		for range 20 {
			if got := tree.ColumnRefs(); len(got) != joins {
				t.Fatalf("%d references, want %d", len(got), joins)
			}
		}
		runtime.ReadMemStats(&after)
		return after.TotalAlloc - before.TotalAlloc
	}
	if small, large := bytes(100), bytes(800); large > 12*small {
		t.Errorf("8 times the joins take %d times the memory (%d, %d bytes)", large/small, small, large)
	}
}
