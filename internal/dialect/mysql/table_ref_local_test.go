package mysql

import (
	"slices"
	"strings"
	"testing"
)

// TableRef.Local marks exactly the names the statement itself defines.
// Each case lists the names DeepTables marks, sorted; the scopes are the
// engine's (MySQL 8.4).
func TestDeepTables_Local(t *testing.T) {
	for sql, want := range map[string]string{
		"SELECT a.id FROM a":                                                                          "",
		"WITH a AS (SELECT 1 AS id) SELECT a.id FROM a":                                               "a",
		"WITH a AS (SELECT 1 AS id) SELECT a.id FROM db.a":                                            "",
		"WITH a AS (SELECT 1 AS id) SELECT A.id FROM A":                                               "",
		"WITH a AS (SELECT b.id FROM b), b AS (SELECT 1 AS id) SELECT a.id FROM a":                    "a",
		"WITH RECURSIVE a AS (SELECT b.id FROM b), b AS (SELECT 1 AS id) SELECT a.id FROM a":          "a",
		"WITH b AS (SELECT b.id FROM b) SELECT b.id FROM b":                                           "b",
		"WITH RECURSIVE b AS (SELECT 1 AS id UNION ALL SELECT b.id FROM b) SELECT b.id FROM b":        "b b",
		"SELECT x.id FROM (WITH a AS (SELECT 1 AS id) SELECT a.id FROM a) AS x JOIN a ON a.id = x.id": "a",
		"WITH a AS (SELECT 1 AS id) SELECT a.id FROM a UNION SELECT a.id FROM a":                      "a a",
		"(WITH a AS (SELECT 1 AS id) SELECT a.id FROM a) UNION SELECT a.id FROM a":                    "a",
		"INSERT INTO a (id) WITH a AS (SELECT 1 AS id) SELECT a.id FROM a":                            "a",
		"DELETE x FROM t AS x JOIN u ON u.id = x.id":                                                  "x",
		"SELECT x.id FROM t AS x FOR UPDATE OF x":                                                     "x",
	} {
		var local []string
		for _, r := range parse(t, sql).DeepTables() {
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
