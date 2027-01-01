package postgres

import (
	"slices"
	"strings"
	"testing"
)

// TableRef.Local marks exactly the names the statement itself defines.
// Each case lists the names DeepTables marks, sorted; the scopes are the
// engine's (PostgreSQL 16).
func TestDeepTables_Local(t *testing.T) {
	for sql, want := range map[string]string{
		"SELECT a.id FROM a":                                                                           "",
		"WITH a AS (SELECT 1 AS id) SELECT a.id FROM a":                                                "a",
		"WITH a AS (SELECT 1 AS id) SELECT a.id FROM public.a":                                         "",
		"WITH a AS (SELECT b.id FROM b), b AS (SELECT 1 AS id) SELECT a.id FROM a":                     "a",
		"WITH RECURSIVE a AS (SELECT b.id FROM b), b AS (SELECT 1 AS id) SELECT a.id FROM a":           "a b",
		"WITH b AS (SELECT b.id FROM b) SELECT b.id FROM b":                                            "b",
		"SELECT x.id FROM (WITH a AS (SELECT 1 AS id) SELECT a.id FROM a) AS x JOIN a ON a.id = x.id":  "a",
		"WITH a AS (SELECT 1 AS id) SELECT a.id FROM a UNION SELECT a.id FROM a":                       "a a",
		"WITH a AS (SELECT 1 AS id) UPDATE a SET id = 2":                                               "",
		"WITH a AS (SELECT 1 AS id) UPDATE t SET id = a.id FROM a":                                     "a",
		"WITH a AS (SELECT 1 AS id) INSERT INTO a (id) SELECT a.id FROM a":                             "a",
		"WITH a AS (SELECT 1 AS id) MERGE INTO a USING a AS s ON s.id = a.id WHEN MATCHED THEN DELETE": "a",
		"SELECT x.id FROM t AS x FOR UPDATE OF x":                                                      "x",
	} {
		var local []string
		tree, err := Frontend{}.Parse(sql)
		if err != nil {
			t.Fatal(err)
		}
		for _, r := range tree.DeepTables() {
			if r.Local {
				local = append(local, r.Name)
			}
		}
		slices.Sort(local)
		if got := strings.Join(local, " "); got != want {
			t.Errorf("%s\n local names %q, want %q", sql, got, want)
		}
	}
}
