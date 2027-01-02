package sqlite

import (
	"slices"
	"strings"
	"testing"
)

// TableRef.Local marks exactly the names the statement itself defines.
// Each case lists the names DeepTables marks, sorted; the scopes are the
// engine's (the bundled SQLite).
func TestDeepTables_Local(t *testing.T) {
	for sql, want := range map[string]string{
		"SELECT a.id FROM a":                                                                                 "",
		"WITH a AS (SELECT 1 AS id) SELECT A.id FROM A":                                                      "A",
		"WITH a AS (SELECT 1 AS id) SELECT a.id FROM main.a":                                                 "",
		"WITH a AS (SELECT b.id FROM b), b AS (SELECT 1 AS id) SELECT a.id FROM a":                           "a b",
		"WITH x AS (WITH a AS (SELECT 1 AS id) SELECT a.id FROM a) SELECT x.id FROM x JOIN a ON a.id = x.id": "a x",
		"WITH a AS (SELECT 1 AS id) SELECT a.id FROM a UNION SELECT a.id FROM a":                             "a a",
		"WITH a AS (SELECT 1 AS id) SELECT t.id FROM t WHERE t.id IN a":                                      "a",
		"WITH a AS (SELECT 1 AS id) SELECT t.id FROM t WHERE t.id IN main.a":                                 "",
		"WITH a AS (SELECT 1 AS id) DELETE FROM a WHERE id IN (SELECT a.id FROM a)":                          "a",
		"WITH a AS (SELECT 1 AS id) UPDATE a SET id = 2":                                                     "",
		"WITH a AS (SELECT 1 AS id) INSERT INTO a (id) SELECT a.id FROM a":                                   "a",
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
