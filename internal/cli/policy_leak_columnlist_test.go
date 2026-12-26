package cli

import (
	"regexp"
	"strings"
)

// Column alias lists (PostgreSQL `orders AS o(id, acc_id, tenant_id)`)
// for the leak generator. raw[0] in 0xE0..0xE1 (the low bit still picking
// the policy variant) selects them; raw[1] picks the statement shape
// underneath, raw[2:5] the lists, and the rest drives the productions as
// without lists. Seeds with another raw[0], and all seeds on the other
// dialects, decode as if this file did not exist.
const columnListSel = 0xE0

// columnListShapes are the raw[0] selectors a list case may build on:
// the plain statements, the nested cores and the sublinks.
var columnListShapes = []byte{0, 0xE2, 0xE4, 0xE6, 0xE8, 0xEA, 0xEC, 0xEE, 0xF0}

// The lists permute the column names, so every name the generator emits
// still exists; secret keeps its place, so the marker stays readable.
var (
	ordersLists = []string{"", "(id, acc_id, tenant_id)", "(id, k, acc_id, tenant_id, v, secret)",
		"(id, v, acc_id, k, tenant_id)", "(tenant_id, id)", "(id, tenant_id)"}
	accLists = []string{"", "(k, id)", "(k, g, id)", "(id, k, g)"}
	coreList = []string{"", "(s9)"}
)

func newColumnListGen(raw []byte, d leakDialect) *leakGen {
	at := func(i int) byte {
		if i < len(raw) {
			return raw[i]
		}
		return 0
	}
	under := []byte{columnListShapes[int(at(1))%len(columnListShapes)] | raw[0]&1}
	if len(raw) > 5 {
		under = append(under, raw[5:]...)
	}
	g := newLeakGen(under, d)
	g.lists = []byte{at(2), at(3), at(4)}
	return g
}

var (
	// A DML target takes no list, so a match with a prefix is left alone.
	listItemRe = regexp.MustCompile(`(UPDATE |DELETE FROM )?\b(orders|acc) AS (\w+)`)
	// The name of a CTE or of a FROM subquery.
	listCoreRe = regexp.MustCompile(`(WITH w)( AS)|(\) AS w)()`)
	// designatedListRe finds a list on a designated table.
	designatedListRe = regexp.MustCompile(`\borders AS \w+\(`)
)

// withColumnLists generates the query underneath and adds the lists.
func (g *leakGen) withColumnLists() leakCase {
	lists, i := g.lists, 0
	g.lists = nil
	lc := g.generate()
	next := func(from []string) string {
		l := from[int(lists[i%len(lists)])%len(from)]
		i++
		return l
	}
	lc.src = listItemRe.ReplaceAllStringFunc(lc.src, func(m string) string {
		switch {
		case strings.HasPrefix(m, "orders"):
			return m + next(ordersLists)
		case strings.HasPrefix(m, "acc"):
			return m + next(accLists)
		}
		return m
	})
	lc.src = listCoreRe.ReplaceAllString(lc.src, "${1}${3}"+next(coreList)+"${2}")
	return lc
}

// columnListSeeds put a list on a designated table in each statement
// shape, plus lists elsewhere, which stay accepted.
func columnListSeeds() [][]byte {
	return [][]byte{
		{0xE0, 0, 1, 0, 0, 0, 0, 0, 1},    // statement
		{0xE1, 0, 0, 1, 0, 0, 3, 0, 0, 1}, // ON clause of a LEFT JOIN; OR predicate
		{0xE0, 0, 0, 1, 0, 9, 0, 1, 1, 0}, // second branch of a set operation
		{0xE0, 1, 1, 0, 0, 0, 0},          // CTE body
		{0xE0, 2, 2, 0, 0, 0, 0},          // FROM subquery
		{0xE0, 3, 0, 1, 0, 0, 0},          // LATERAL subquery
		{0xE0, 5, 0, 1, 0, 2, 0, 0},       // correlated EXISTS
		{0xE0, 0, 1, 0, 0, 0, 2, 0, 0, 1}, // acc only: undesignated table
		{0xE0, 1, 0, 1, 0, 0, 0},          // CTE definition only
		{0xE0, 2, 0, 1, 0, 0, 0},          // derived table only
	}
}
