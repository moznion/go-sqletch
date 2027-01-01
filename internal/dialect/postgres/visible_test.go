package postgres

import (
	"fmt"
	"testing"
)

// ColRef.Visible holds indexes in Relations, so a FROM clause that
// Relations does not list gets none.
func TestColumnRefs_Visible(t *testing.T) {
	for _, tt := range []struct{ sql, want string }{
		{"SELECT 1 FROM a JOIN b ON x = 1, LATERAL (SELECT x) AS c, d WHERE x = 1", "[0 1] [0 1] []"},
		{"SELECT 1 FROM a CROSS JOIN (b JOIN c ON x = 1)", "[1 2]"},
		{"UPDATE w SET k = 1 FROM a JOIN b ON x = 1, f(x)", "[1 2] [1 2]"},
		{"DELETE FROM w USING a JOIN b ON x = 1 WHERE x = 1", "[1 2] []"},
		{"INSERT INTO w SELECT 1 FROM a JOIN b ON x = 1", "[]"},
		{"SELECT 1 FROM a JOIN b ON x = 1 UNION SELECT 1 FROM a JOIN b ON x = 1", "[] []"},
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
