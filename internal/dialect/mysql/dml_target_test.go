package mysql

import "testing"

// DMLTarget marks the one relation an UPDATE/DELETE writes; a policy
// covering only `select` leaves that one alone (design 14 §D6), so a
// wrong mark is an unscoped read. "" = none may be marked.
func TestRelations_DMLTarget(t *testing.T) {
	for _, tc := range []struct{ sql, want string }{
		{"UPDATE t SET v = 1", ".t/ "},
		{"DELETE FROM t WHERE id = 1", ".t/ "},
		{"SELECT 1 FROM t", ""},
		{"INSERT INTO t (id) VALUES (1)", ""},
		{"UPDATE t JOIN (SELECT 1 AS id) d ON d.id = t.id SET v = 1", ".t/ "},
		{"UPDATE t a JOIN u b ON a.id = b.id SET b.v = 1, b.w = 2", ".u/b "},
		{"UPDATE t a JOIN u b ON a.id = b.id SET a.v = 1, b.w = 2", ""},
		{"UPDATE t a JOIN u b ON a.id = b.id SET b.v = 1, w = 2", ""},
		{"UPDATE t a JOIN t A ON a.id = A.pid SET A.v = 1", ".t/A "},
		{"UPDATE t a JOIN u b ON a.id = b.id SET B.v = 1", ""},
		{"UPDATE d1.t JOIN d2.t ON d1.t.id = d2.t.id SET d2.t.v = 1", "d2.t/ "},
		{"UPDATE d1.t JOIN d2.t ON d1.t.id = d2.t.id SET t.v = 1", ""},
		{"UPDATE t JOIN u ON t.id = u.id SET d1.t.v = 1", ""},
		{"DELETE a FROM t a JOIN u b ON a.id = b.id", ".t/a "},
		{"DELETE FROM b USING t a JOIN u b ON a.id = b.id", ".u/b "},
		{"DELETE a, b FROM t a JOIN u b ON a.id = b.id", ""},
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
