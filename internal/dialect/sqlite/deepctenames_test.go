package sqlite

import (
	"slices"
	"testing"
)

// DeepCTENames reports every CTE the statement defines, wherever the
// WITH stands: the policy check must not take a reference to one for a
// relation of the database.
func TestDeepCTENames(t *testing.T) {
	for sql, want := range map[string][]string{
		"SELECT id FROM users": {},
		"WITH a AS (SELECT 1 AS id), b AS (SELECT id FROM a) SELECT id FROM b":              {"a", "b"},
		"WITH a AS (WITH b AS (SELECT 1 AS id) SELECT id FROM b) SELECT id FROM a":          {"a", "b"},
		"WITH a AS (SELECT 1 AS id) UPDATE users SET id = 2 WHERE id IN (SELECT id FROM a)": {"a"},
		"WITH a AS (SELECT 1 AS id) DELETE FROM users WHERE id IN (SELECT id FROM a)":       {"a"},
		"WITH a AS (SELECT 1 AS id) INSERT INTO users (id) SELECT id FROM a":                {"a"},
		"WITH a AS (SELECT 1 AS id) SELECT id FROM users UNION ALL SELECT id FROM a":        {"a"},
	} {
		tree, err := Frontend{}.Parse(sql)
		if err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
		got := tree.DeepCTENames()
		slices.Sort(got)
		if !slices.Equal(got, want) {
			t.Errorf("%s\n got %v\nwant %v", sql, got, want)
		}
	}
}
