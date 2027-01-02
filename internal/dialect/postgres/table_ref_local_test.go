package postgres

import (
	"fmt"
	"runtime"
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

		// The second z is a table.
		"WITH a AS (WITH z AS (SELECT 1 AS id) SELECT z.id FROM z), b AS (SELECT z.id FROM z), c AS (SELECT a.id FROM a) SELECT b.id FROM b": "a b z",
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

// The walk copies the names in scope for a WITH clause only: a copy for
// every node took memory quadratic in the number of entries.
func TestDeepTables_MemoryGrowsWithTheStatement(t *testing.T) {
	allocated := func(entries int) uint64 {
		ctes := make([]string, entries)
		for i := range ctes {
			ctes[i] = fmt.Sprintf("c%d AS (SELECT 1 AS id)", i)
		}
		tree, err := Frontend{}.Parse("WITH " + strings.Join(ctes, ", ") + " SELECT c0.id FROM c0")
		if err != nil {
			t.Fatal(err)
		}
		var before, after runtime.MemStats
		runtime.ReadMemStats(&before)
		refs := tree.DeepTables()
		runtime.ReadMemStats(&after)
		if len(refs) != 1 || !refs[0].Local {
			t.Fatalf("%d entries: got %+v, want the one reference to c0", entries, refs)
		}
		return after.TotalAlloc - before.TotalAlloc
	}
	allocated(1) // what the first walk sets up once
	n, twice := allocated(1000), allocated(2000)
	if twice > 3*n {
		t.Errorf("1000 WITH entries allocate %d bytes, 2000 allocate %d: want about twice as much", n, twice)
	}
	t.Logf("1000 entries: %d bytes, 2000 entries: %d bytes", n, twice)
}
