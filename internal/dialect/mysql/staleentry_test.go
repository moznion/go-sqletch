package mysql

import (
	"context"
	"testing"

	"github.com/moznion/go-sqletch/internal/cache"
	"github.com/moznion/go-sqletch/internal/dialect"
)

// An entry is stale exactly when its star columns are in the order of the
// turned parse tree and the statement writes another one.
func TestStaleEntry(t *testing.T) {
	o := nativeOracle(t)
	cat, err := o.Snapshot(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	entry := func(sql, as string) *cache.OracleEntry {
		t.Helper()
		desc, err := o.Describe(context.Background(), as)
		if err != nil {
			t.Fatal(err)
		}
		return dialect.EntryFromDesc("fp", sql, desc)
	}
	const join = " FROM dupes AS d CROSS JOIN (orgs AS o RIGHT JOIN zones AS z ON 1 = 1) LEFT JOIN wirey AS w ON 1 = 1"
	const turned = " FROM dupes AS d, zones AS z, orgs AS o, wirey AS w"
	for _, tc := range []struct {
		name, sql, as string // as: a statement with the entry's columns
		want          bool
	}{
		{"turned", "SELECT *" + join, "SELECT *" + turned, true},
		{"turned beside other items", "SELECT o.id, z.*, *" + join, "SELECT o.id, z.*, *" + turned, true},
		{"written", "SELECT *" + join, "SELECT *" + join, false},
		{"no unqualified star", "SELECT z.*, o.*" + join, "SELECT z.*, o.*" + turned, false},
		{"one table on both sides", "SELECT * FROM dupes AS d CROSS JOIN (orgs AS o RIGHT JOIN orgs AS z ON 1 = 1) LEFT JOIN wirey AS w ON 1 = 1",
			"SELECT * FROM dupes AS d, orgs AS z, orgs AS o, wirey AS w", false},
		// A name that is not the catalog's table.
		{"a CTE", "WITH zones AS (SELECT 1) SELECT *" + join, "SELECT *" + turned, false},
		{"another database", "SELECT * FROM dupes AS d CROSS JOIN (orgs AS o RIGHT JOIN other.zones AS z ON 1 = 1) LEFT JOIN wirey AS w ON 1 = 1", "SELECT *" + turned, false},
		// The server lists the right table first, which is no exchange.
		{"natural", "SELECT * FROM dupes AS d CROSS JOIN (orgs AS o NATURAL RIGHT JOIN zones AS z) LEFT JOIN wirey AS w ON 1 = 1", "SELECT *" + turned, false},
		{"natural elsewhere", "SELECT * FROM dupes AS d CROSS JOIN (orgs AS o RIGHT JOIN zones AS z ON 1 = 1) NATURAL LEFT JOIN wirey AS w", "SELECT *" + turned, false},
		{"natural on the right side", "SELECT * FROM dupes AS d CROSS JOIN (orgs AS o RIGHT JOIN zones AS z ON 1 = 1) LEFT JOIN (wirey AS w NATURAL JOIN orgs AS q) ON 1 = 1",
			"SELECT *" + turned + ", orgs AS q", false},
		{"using", "SELECT * FROM dupes AS d CROSS JOIN (orgs AS o RIGHT JOIN zones AS z USING (id)) LEFT JOIN wirey AS w ON 1 = 1", "SELECT *" + turned, false},
		// Not turned: the columns differ from the statement for a reason
		// this rule does not know.
		{"a left join", "SELECT * FROM dupes AS d CROSS JOIN (orgs AS o LEFT JOIN zones AS z ON 1 = 1) LEFT JOIN wirey AS w ON 1 = 1", "SELECT *" + turned, false},
	} {
		e := entry(tc.sql, tc.as)
		if got := StaleEntry(cat, e); got != tc.want {
			t.Errorf("%s: StaleEntry = %v, want %v", tc.name, got, tc.want)
		}
		if StaleEntry(nil, e) {
			t.Errorf("%s: stale without a catalog", tc.name)
		}
	}
}

// The word RIGHT as a function, a column or a variable is no join: taking it for
// one would leave the order of a star's columns unknown to the analyzer.
func TestRightJoinWords(t *testing.T) {
	for sql, want := range map[string]int{
		"SELECT * FROM a RIGHT OUTER JOIN b ON 1 = 1":                                1,
		"SELECT * FROM a RIGHT\n-- OUTER\nOUTER # x\n\tJOIN b ON 1 = 1":              1,
		"SELECT * FROM a Right /* x */ /* y */ join b ON 1 = 1":                      1,
		"SELECT * FROM a NATURAL RIGHT JOIN b NATURAL RIGHT OUTER/**/JOIN c":         2,
		"SELECT * FROM (a RIGHT JOIN b ON 1 = 1.) RIGHT JOIN c ON 1 = 1.":            2,
		"SELECT * FROM a LEFT JOIN b ON 1 = 1. RIGHT JOIN c ON .5 RIGHT JOIN d ON 1": 2,
		"SELECT * FROM a LEFT JOIN b ON RIGHT('ab', 1) RIGHT JOIN c ON 1 = 1":        1,
		"SELECT * FROM a LEFT JOIN b ON @right RIGHT JOIN c ON 1 = 1":                1,
		"SELECT * FROM a LEFT JOIN b ON RIGHT('ab', 1) = 'b' JOIN c ON 1 = 1":        0,
		"SELECT * FROM a LEFT JOIN b ON b.right JOIN c ON 1 = 1":                     0,
		"SELECT @right, @RIGHT := 1 FROM a WHERE @right = 1 AND 1 = @right":          0,
		"SELECT * FROM a RIGHT JOIN b ON 1 = 1":                                      1,
		"SELECT * FROM a right/**/OUTER JOIN b ON 1 = 1 RIGHT JOIN c ON 1 = 1":       2,
		"SELECT RIGHT('ab', 1), RIGHT ('ab', 1) FROM a":                              0,
		"SELECT a.right, a . RIGHT, `right` FROM a -- RIGHT JOIN":                    0,
	} {
		if words, ok := rightJoinWords(sql); !ok || len(words) != want {
			t.Errorf("%s: %v, %v, want %d words", sql, words, ok, want)
		}
	}
	if _, ok := rightJoinWords("SELECT 'open"); ok {
		t.Error("a text that does not lex has a known answer")
	}
}
