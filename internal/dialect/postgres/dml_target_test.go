package postgres

import "testing"

// DMLTarget marks the one relation an UPDATE/DELETE writes; a policy
// covering only `select` leaves that one alone (design 14 §D6), so a
// wrong mark is an unscoped read. "" = none may be marked.
func TestRelations_DMLTarget(t *testing.T) {
	for _, tc := range []struct{ sql, want string }{
		{"UPDATE t SET v = 1", ".t/ "},
		{"UPDATE t AS a SET v = b.v FROM t AS b WHERE a.id = b.id", ".t/a "},
		{"DELETE FROM t AS a USING t AS b WHERE a.id = b.id", ".t/a "},
		{"SELECT 1 FROM t", ""},
		{"INSERT INTO t (id) VALUES (1)", ""},
	} {
		tree, err := Frontend{}.Parse(tc.sql)
		if err != nil {
			t.Fatalf("%s: %v", tc.sql, err)
		}
		got := ""
		for _, r := range tree.Relations() {
			if r.DMLTarget {
				got += r.Schema + "." + r.Table + "/" + r.Alias + " "
			}
		}
		if got != tc.want {
			t.Errorf("%s: marked %q, want %q", tc.sql, got, tc.want)
		}
	}
}
