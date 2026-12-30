package postgres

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
		"WITH a AS (SELECT 1 AS id), b AS (SELECT id FROM a) SELECT id FROM b":                                                                           {"a", "b"},
		"WITH RECURSIVE r AS (SELECT 1 AS id UNION ALL SELECT id FROM r) SELECT id FROM r":                                                               {"r"},
		"SELECT (WITH a AS (SELECT 1 AS id) SELECT id FROM a) AS id":                                                                                     {"a"},
		"SELECT u.id FROM users AS u WHERE u.id IN (WITH a AS (SELECT 1 AS id) SELECT id FROM a) ORDER BY (WITH b AS (SELECT 1 AS id) SELECT id FROM b)": {"a", "b"},
		"SELECT d.id FROM (WITH a AS (WITH b AS (SELECT 1 AS id) SELECT id FROM b) SELECT id FROM a) AS d":                                               {"a", "b"},
		"SELECT id FROM users UNION ALL (WITH a AS (SELECT 1 AS id) SELECT id FROM a)":                                                                   {"a"},
		"WITH a AS (DELETE FROM users RETURNING id) INSERT INTO users (id) SELECT id FROM a":                                                             {"a"},
		"WITH \"A\" AS (SELECT 1 AS id) SELECT id FROM \"A\"":                                                                                            {"A"},
		"WITH A AS (SELECT 1 AS id) SELECT id FROM A":                                                                                                    {"a"},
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
