package cli

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/moznion/go-sqletch/internal/ast"
	"github.com/moznion/go-sqletch/internal/cache"
	"github.com/moznion/go-sqletch/internal/config"
	"github.com/moznion/go-sqletch/internal/devdb"
	"github.com/moznion/go-sqletch/internal/diagnostics"
	"github.com/moznion/go-sqletch/internal/dialect"
	"github.com/moznion/go-sqletch/internal/dialect/sqlite"
	"github.com/moznion/go-sqletch/internal/nullability"
	"github.com/moznion/go-sqletch/internal/rules"
	"github.com/moznion/go-sqletch/internal/shape"
	"github.com/moznion/go-sqletch/internal/template"
)

// The nullability verdict is checked here against its MEANING: a column
// the analyzer calls non-null must never come back NULL. The verdict
// property in internal/e2e quantifies over hand-written fixtures; this
// harness generates the queries, so an unsound narrowing does not need
// someone to have thought of the construct that exposes it.
//
// A generated template goes through the pipeline's own scan sequence
// (scanChecks), the resolution rules and AnalyzeAllVerdicts over every
// verification rendering; then every runtime shape is executed on
// NULL-heavy data by a real engine, which is the oracle. A query the
// pipeline or the engine refuses is not a finding, and neither is a
// nullable verdict on a column that never returned NULL (it costs an
// Option, not a wrong value).

// nullDialect describes what the generator may emit on one dialect.
type nullDialect struct {
	name       string
	rightJoin  bool
	fullJoin   bool
	lateral    bool
	rowField   bool // (t).c is a column reference
	filterAgg  bool
	rollup     string // "" = none; %s = the grouping columns
	returning  bool
	nestedWith bool // the frontend parses WITH below the statement level
	dmlCTE     bool
	inherit    bool // table th has a child that drops NOT NULL
	tableLists bool // a table's or join group's alias can have a column list
	sfx        string
}

var sqliteNullDialect = nullDialect{name: "sqlite", filterAgg: true, returning: true}

type nullEngine struct {
	leakEngine
	oracle dialect.Oracle
	cat    *cache.Catalog
	// lost reports why the engine can no longer answer (nil func = it
	// cannot be lost). A refused query is not a finding, so without this
	// a dropped connection would turn every later input into a pass.
	lost func() error
}

// requireAlive fails the test when err came from a lost engine rather
// than from the query.
func (e nullEngine) requireAlive(tb testing.TB, err error) {
	tb.Helper()
	if e.lost == nil {
		return
	}
	if cause := e.lost(); cause != nil {
		tb.Fatalf("the engine is gone (%v), so nothing is being checked; not a verdict finding: %v", cause, err)
	}
}

// nullSchema: every base table has the same columns, so any table fits
// any position. b is a BLOB because SQLite attributes an expression
// column's origin through a scalar subquery only for some types.
func nullSchema(d nullDialect) []string {
	blob := map[string]string{"sqlite": "BLOB", "postgres": "BYTEA", "mysql": "BLOB"}[d.name]
	var out []string
	tables := []string{"ta", "tb", "tc", "te"}
	if d.inherit {
		tables = append(tables, "th")
	}
	for _, t := range tables {
		out = append(out, fmt.Sprintf(
			"CREATE TABLE %s%s (id INTEGER NOT NULL PRIMARY KEY, n INTEGER NOT NULL, r INTEGER, b %s NOT NULL)", t, d.sfx, blob))
	}
	if d.inherit {
		out = append(out,
			fmt.Sprintf("CREATE TABLE thc%s () INHERITS (th%s)", d.sfx, d.sfx),
			fmt.Sprintf("ALTER TABLE thc%s ALTER COLUMN n DROP NOT NULL", d.sfx))
	}
	return append(out, fmt.Sprintf(
		"CREATE VIEW vw%s AS SELECT x.id AS id, y.n AS n, x.r AS r, y.b AS b FROM ta%s AS x LEFT JOIN tb%s AS y ON y.id = x.r", d.sfx, d.sfx, d.sfx))
}

// nullData: ids overlap only partly and r dangles or is NULL, so every
// outer join null-extends some row; te is empty.
func nullData(d nullDialect) []string {
	ins := func(t, rows string) string {
		return fmt.Sprintf("INSERT INTO %s%s (id, n, r, b) VALUES %s", t, d.sfx, rows)
	}
	out := []string{
		ins("ta", "(1, 0, 1, 'a'), (2, 1, NULL, 'b'), (3, 1, 9, 'c')"),
		ins("tb", "(1, 1, NULL, 'd'), (4, 0, 2, 'e')"),
		ins("tc", "(2, 0, 1, 'f'), (3, 1, NULL, 'g'), (5, 1, 4, 'h')"),
	}
	if d.inherit {
		out = append(out, ins("th", "(1, 1, 1, 'i')"), ins("thc", "(2, NULL, 1, 'j')"))
	}
	return out
}

// nullCol is one column a FROM item exposes; blob columns are never
// aggregated or compared.
type nullCol struct {
	name string
	blob bool
}

type nullRel struct {
	name string
	cols []nullCol
}

// nullGen decodes fuzz bytes as production choices (see leakGen): an
// exhausted input reads as zeros, and choice 0 always terminates.
type nullGen struct {
	b      []byte
	i      int
	d      nullDialect
	alias  int
	guards int
	hints  []string
	// ctes are the definitions visible at the current point.
	ctes []nullRel
	// cteReads makes the statement open with a WITH list and lets sublinks
	// read it. Off, no byte is decoded for it, so other inputs keep their
	// meaning.
	cteReads bool
	reads    map[string]bool // the kinds of CTE read (cteRead) and of name (named) emitted
	chained  map[string]bool // CTEs whose body reads another CTE
	fromCTE  int             // CTE reads emitted so far
	level    int             // query nesting; 1 is the statement
	// named makes outputs and aliases collide with base table and column
	// names more often and in more ways (column lists, aliases named like a
	// base table, stars over merging joins), below more nested bodies. Off, no byte is decoded for it.
	named   bool
	aliases []string // the FROM aliases of the current query, with named
	// implicit makes most queries aggregate without GROUP BY, beside columns
	// and in every position, over inputs that are often empty. Off, no byte
	// is decoded for it.
	implicit bool
	// merges joins derived tables with USING or NATURAL on every shared
	// column and filters the merged names. Off, no byte is decoded for it.
	merges   bool
	filtered string // the merged column the current query filters, with merges
	// shares adds to merges the FROM names that denote two things: SQLite
	// accepts two items of one name (twin), and on PostgreSQL another item can
	// take (twin) a name that the alias of a join group (group) hides (hidden).
	shares              bool
	twin, group, hidden string
	// later gives a twin on SQLite the name of an item that is not the first,
	// so that both may follow an outer join, and aggregates their merged columns.
	later bool
	// outerReads makes LATERAL items frequent and lets every body in one
	// read the columns of all enclosing levels, which outer holds for the
	// current query. Off, no byte is decoded for it.
	outerReads bool
	outer      []nullRel
	laterals   map[string]bool // aliases of LATERAL items
	// castCalls, with outerReads, calls int4 on the columns that select items
	// read: as a cast to their own type it keeps the column's source. Off, no
	// byte is decoded for it.
	castCalls bool
	// blocks makes the statement a query whose select items, GROUP BY and ORDER
	// BY come from @choose blocks of their own. Off, no byte is decoded for it.
	blocks bool
	// lists adds to merges a column list on every kind of FROM item and
	// filters under the new names, where the dialect has them.
	lists bool
	// spell holds the spelling choices of a marked input (nullSpellMark).
	spell []byte
}

// nullSpellMark opens an input whose next nullSpellLen bytes choose the
// letter case of every name occurrence; the rest decodes like an unmarked
// input, in which every name is lower-case.
const (
	nullSpellMark = "case"
	nullSpellLen  = 48
)

func newNullGen(raw []byte, d nullDialect) *nullGen {
	if rest, ok := bytes.CutPrefix(raw, []byte(nullSpellMark)); ok {
		n := min(len(rest), nullSpellLen)
		return &nullGen{b: rest[n:], d: d, spell: rest[:n]}
	}
	return &nullGen{b: raw, d: d}
}

// nullNameRe matches what respell must skip — string literals, bind
// parameters and directive lines — or a lower-case word. The generator
// writes keywords in upper case and calls without a space before the
// parenthesis, so any other word is a relation, CTE, alias or column.
var nullNameRe = regexp.MustCompile(`'[^']*'|:\w+|(?m:^@.*$)|\b[a-z][a-z0-9_]*\b\(?`)

func isNullName(tok string) bool {
	return tok[0] >= 'a' && tok[0] <= 'z' && !strings.HasSuffix(tok, "(")
}

// respell varies the case of each name occurrence on its own.
func (g *nullGen) respell(sql string) string {
	if len(g.spell) == 0 {
		return sql
	}
	i := 0
	return nullNameRe.ReplaceAllStringFunc(sql, func(tok string) string {
		if !isNullName(tok) {
			return tok
		}
		choice := g.spell[(i/4)%len(g.spell)] >> (i % 4 * 2) & 3
		i++
		switch choice {
		case 2:
			return strings.ToUpper(tok)
		case 3:
			return strings.ToUpper(tok[:1]) + tok[1:]
		default:
			return tok
		}
	})
}

// cteReadsPrefix opens an input decoded with nullGen.cteReads.
var cteReadsPrefix = []byte{0xC7, 0xE5}

// namedPrefix opens an input decoded with nullGen.named; cteReadsPrefix may
// follow it.
var namedPrefix = []byte("name")

// implicitPrefix opens an input decoded with nullGen.implicit; namedPrefix
// and cteReadsPrefix may follow it.
var implicitPrefix = []byte("aggr")

// blocksPrefix opens an input decoded with nullGen.blocks; the prefixes above
// may precede it.
var blocksPrefix = []byte("pair")

// blocksCore emits a grouped query out of @choose blocks. The first cases go
// together, and with any one other case, so that every verified rendering is
// valid; the shapes that combine two other cases need not be.
func (g *nullGen) blocksCore(vis []nullRel, from, where string) (string, []nullCol) {
	column := g.intCol(vis)
	switch {
	case column == "1":
		column = "1 + 0"
	case g.pick(4) == 3:
		column = "coalesce(" + column + ", 0)"
	}
	groupings := []string{column}
	if g.d.rollup != "" && g.pick(4) != 0 {
		groupings = append(groupings, fmt.Sprintf(g.d.rollup, column))
	}
	if g.pick(3) == 2 {
		groupings = append(groupings, column+", "+cmp.Or(strings.TrimPrefix(g.intCol(vis), "1"), "1 + 0"))
	}
	if g.pick(4) == 3 { // a block that starts with ROLLUP hides nothing
		slices.Reverse(groupings)
	}
	ungrouped := g.pick(4) == 3
	kinds := make([]nullCol, 1+g.pick(3))
	items := make([]string, len(kinds))
	for i := range kinds {
		kinds[i].name = fmt.Sprintf("o%d", i)
		if g.pick(3) == 2 {
			kinds[i].name = []string{"id", "n", "r"}[i]
		}
		count := []string{"count(*)", "count(" + g.intCol(vis) + ")"}[g.pick(2)]
		item := column
		if g.pick(3) == 2 {
			item = g.agg(vis)
		}
		switch g.pick(6) {
		case 4:
			items[i] = count
		case 5:
			items[i] = item
			if ungrouped {
				items[i] = g.agg(vis)
			}
		default:
			items[i] = fmt.Sprintf("\n@choose(v%d)\n@case(count)\n%s\n@case(item)\n%s\n@end", i, count, item)
			if item == column && g.d.rollup != "" && slices.Index(groupings, fmt.Sprintf(g.d.rollup, column)) > 0 {
				g.reads["a column and grouping sets from two blocks"] = true
			}
		}
		items[i] += " AS " + kinds[i].name
	}
	tail := "\n@choose(g)"
	for i, by := range groupings {
		tail += fmt.Sprintf("\n@case(by%d)\nGROUP BY %s", i, by)
	}
	if ungrouped {
		g.reads["@choose of a GROUP BY or none"] = true
		tail += "\n@default"
	}
	tail += "\n@end"
	if g.pick(4) == 3 {
		g.reads["@choose of an ORDER BY"] = true
		tail += "\n@choose(s)\n@case(few)\nORDER BY count(*)\n@default\n@end"
	}
	return "SELECT " + strings.Join(items, ", ") + "\nFROM " + from + where + tail, kinds
}

// implicitAgg emits an integer expression with an aggregate that belongs to
// the query over rels, or to a subquery if that has the column it reads.
func (g *nullGen) implicitAgg(rels []nullRel) string {
	sub := func(sel string) string { // a FROM clause the aggregate may belong to instead
		a := g.fresh("t")
		if r := rels[g.pick(len(rels))].name; r != "" && g.pick(4) == 3 {
			a = r
		}
		return "(SELECT " + sel + " FROM " + g.baseTable() + " AS " + a + " LIMIT 1)"
	}
	fn := func(arg string) string { return []string{"count", "max", "sum"}[g.pick(3)] + "(" + arg + ")" }
	c := g.intCol(rels)
	switch g.pick(9) {
	case 1:
		return "coalesce(" + g.agg(rels) + ", 0)"
	case 2:
		g.reads["aggregate in a window"] = true
		return "sum(count(" + c + ")) OVER ()"
	case 3:
		g.reads["aggregate in a window"] = true
		return "row_number() OVER (ORDER BY " + g.agg(rels) + ")"
	case 4, 5:
		g.reads["aggregate in a subquery"] = true
		return sub(fn(c))
	case 6:
		g.reads["aggregate two subqueries down"] = true
		return sub(sub(fn(c)))
	case 7:
		g.reads["aggregate over a subquery"] = true
		if g.pick(2) == 1 {
			return sub(fn(sub(c)))
		}
		return sub(fn(sub("1") + " + " + c))
	case 8:
		if g.d.name == "mysql" && g.pick(2) == 1 {
			return g.barredAgg(rels)
		}
		g.reads["aggregate over a subquery's star"] = true
		a := g.fresh("t")
		if g.pick(2) == 1 {
			a = cmp.Or(rels[g.pick(len(rels))].name, a)
		}
		if g.pick(2) == 1 {
			c = a + "." + []string{"id", "n", "r"}[g.pick(3)]
		}
		return "(SELECT " + fn(c) + " FROM (SELECT * FROM " + g.baseTable() + ") AS " + a + " LIMIT 1)"
	default:
		return g.agg(rels)
	}
}

// barredAgg emits a subquery with an aggregate where the subquery cannot
// aggregate. MySQL then gives it to a query further out, if it reads no
// column of the subquery.
func (g *nullGen) barredAgg(rels []nullRel) string {
	g.reads["aggregate where a subquery cannot aggregate"] = true
	call := []string{"count(*)", "coalesce(max(1), 0)", "count(" + g.intCol(rels) + ")"}[g.pick(3)]
	from := " FROM " + g.baseTable() + " AS " + g.fresh("t")
	switch g.pick(5) {
	case 1:
		return "(SELECT 1" + from + " LEFT JOIN " + g.baseTable() + " AS " + g.fresh("t") + " ON " + call + " >= 0 LIMIT 1)"
	case 2:
		return "(VALUES ROW(" + call + "))"
	case 3:
		return "(SELECT (SELECT 1" + from + " WHERE " + call + " >= 0 LIMIT 1) FROM " + g.baseTable() + " AS " + g.fresh("t") + " LIMIT 1)"
	case 4:
		return "(SELECT 1" + from + " WHERE EXISTS (SELECT 1 FROM " + g.baseTable() + " AS " + g.fresh("t") + " WHERE " + call + " >= 0) LIMIT 1)"
	default:
		return "(SELECT 1" + from + " WHERE " + call + " >= 0 LIMIT 1)"
	}
}

// implicitCore emits a query that aggregates without GROUP BY; ok is false
// when no output can hold the aggregate.
func (g *nullGen) implicitCore(depth int, kinds []nullCol, extend bool, vis []nullRel, from, where string) (string, []nullCol, bool) {
	having := g.d.name == "mysql" && g.pick(3) == 2 // SQLite wants an aggregate elsewhere, too
	at := slices.IndexFunc(kinds, func(c nullCol) bool { return !c.blob })
	if !having && extend {
		at, kinds = len(kinds), append(slices.Clone(kinds), nullCol{"k", false})
	}
	if !having && at < 0 {
		return "", nil, false
	}
	items := make([]string, len(kinds))
	for i, k := range kinds {
		if i == at && !having {
			items[i] = g.implicitAgg(vis)
		} else {
			items[i] = g.expr(vis, k.blob, depth)
		}
		if depth == 0 && !k.blob && g.pick(5) == 4 {
			g.reads["@choose of an aggregate or a column"] = true
			items[i] = fmt.Sprintf("\n@choose(o%d)\n@case(one)\n1\n@default\n%s\n@end", i, items[i])
		}
		items[i] += " AS " + k.name
	}
	tail := ""
	if depth == 0 && g.pick(5) == 4 {
		g.reads["@choose of a GROUP BY"] = true
		tail = "\n@choose(g)\n@case(grouped)\nGROUP BY " + g.intCol(vis) + "\n@default\n@end"
	}
	if having {
		g.reads["aggregate in HAVING"] = true
		cond := "count(*) >= 0"
		if g.pick(3) == 2 {
			cond = g.barredAgg(vis) + " IS NOT NULL"
		}
		tail += "\nHAVING " + cond
	}
	if depth > 0 {
		g.reads["aggregate below the statement"] = true
	}
	return "SELECT " + strings.Join(items, ", ") + "\nFROM " + from + where + tail, kinds, true
}

// mergesPrefix opens an input decoded with nullGen.merges; cteReadsPrefix
// may follow it.
var mergesPrefix = []byte("merg")

// sharesPrefix opens an input decoded with nullGen.merges and nullGen.shares.
var sharesPrefix = []byte("same")

// laterPrefix opens an input decoded with nullGen.merges, nullGen.shares and
// nullGen.later.
var laterPrefix = []byte("late")

// listsPrefix opens an input decoded with nullGen.merges and nullGen.lists;
// outerReadsPrefix may precede it, and blocksPrefix follow it.
var listsPrefix = []byte("list")

// merge joins r to rels on columns that both sides name unambiguously. ok is
// false when there is none. The merged columns become a nameless relation:
// they are reachable by their bare names, too.
func (g *nullGen) merge(sql, kind, right string, rels []nullRel, r nullRel) (string, []nullRel, bool) {
	var shared []nullCol
	natural := true
	first := rels[0].name
	if g.later {
		first = ""
		if named := namedRels(rels[1:]); len(named) > 0 {
			first = named[g.pick(len(named))].name
		}
	}
	if g.shares && g.d.name == "sqlite" && first != "" && (g.later || g.pick(2) == 1) {
		right = strings.TrimSuffix(right, r.name) + first
		r.name, g.twin = first, first
		g.reads["two items of one name"] = true
	}
	for _, c := range r.cols {
		if !slices.ContainsFunc(rels, func(l nullRel) bool { return hasCol(l, c.name) }) {
			continue
		}
		if !bareCol(rels, c.name) {
			natural = false
			continue
		}
		shared = append(shared, c)
	}
	if len(shared) == 0 {
		return "", nil, false
	}
	if natural && g.pick(3) == 2 {
		sql += " NATURAL" + kind + right
		g.reads["NATURAL"] = true
	} else {
		i := g.pick(len(shared))
		shared = shared[i:min(len(shared), i+1+g.pick(2))]
		names := make([]string, len(shared))
		for i, c := range shared {
			names[i] = c.name
		}
		sql += kind + right + " USING (" + strings.Join(names, ", ") + ")"
	}
	for _, c := range mergedRel(rels).cols {
		if !hasCol(r, c.name) { // otherwise merged again, or ambiguous now
			shared = append(shared, c)
		}
	}
	return sql, append(namedRels(rels), r, nullRel{"", shared}), true
}

// bareCol reports whether the bare name denotes one column of rels.
func bareCol(rels []nullRel, name string) bool {
	if hasCol(mergedRel(rels), name) {
		return true
	}
	n := 0
	for _, r := range rels {
		if hasCol(r, name) {
			n++
		}
	}
	return n == 1
}

// mergedRel is the nameless relation of rels, namedRels the others.
func mergedRel(rels []nullRel) nullRel {
	for _, r := range rels {
		if r.name == "" {
			return r
		}
	}
	return nullRel{}
}

func namedRels(rels []nullRel) []nullRel {
	return slices.DeleteFunc(slices.Clone(rels), func(r nullRel) bool { return r.name == "" })
}

// mergedFilter emits `c IS NOT NULL` on a merged column's bare name.
func (g *nullGen) mergedFilter(rels []nullRel) (string, bool) {
	cols := slices.DeleteFunc(slices.Clone(mergedRel(rels).cols), func(c nullCol) bool { return c.blob })
	if g.group != "" && g.twin != "" { // instead, one that the group has, too
		cols = nil
		for _, c := range baseCols() {
			if !c.blob && !slices.ContainsFunc(rels, func(r nullRel) bool { return (r.name == g.group || r.name == g.twin) && !hasCol(r, c.name) }) {
				cols = append(cols, c)
			}
		}
	}
	if len(cols) == 0 || g.pick(3) == 0 {
		return "", false
	}
	g.reads["filter on a merged column"] = true
	g.filtered = cols[g.pick(len(cols))].name
	if g.twin != "" {
		return g.twin + "." + g.filtered + " IS NOT NULL", true
	}
	return g.filtered + " IS NOT NULL", true
}

// filteredCol picks one of the columns behind the filtered merged name.
func (g *nullGen) filteredCol(rels []nullRel) (string, bool) {
	if g.filtered == "" || g.pick(2) == 0 {
		return "", false
	}
	switch {
	case g.group != "" && g.twin != "":
		return g.group + "." + g.filtered, true
	case g.twin != "":
		return g.twin + "._rowid_", true // the qualified name reads the first item
	}
	rels = slices.DeleteFunc(namedRels(rels), func(r nullRel) bool { return !hasCol(r, g.filtered) })
	return rels[g.pick(len(rels))].name + "." + g.filtered, true
}

// twinCols returns the merged columns that the twin's name qualifies, with later.
func (g *nullGen) twinCols(rels []nullRel) []nullCol {
	if !g.later || g.twin == "" {
		return nil
	}
	return slices.DeleteFunc(slices.Clone(mergedRel(rels).cols), func(c nullCol) bool {
		return c.blob || !slices.ContainsFunc(rels, func(r nullRel) bool { return r.name == g.twin && hasCol(r, c.name) })
	})
}

// outerReadsPrefix opens an input decoded with nullGen.outerReads;
// castCallsPrefix, then namedPrefix or listsPrefix, and cteReadsPrefix may
// follow it.
var outerReadsPrefix = []byte("latr")

// castCallsPrefix opens an input decoded with nullGen.castCalls, where
// outerReadsPrefix comes before it.
var castCallsPrefix = []byte("cast")

// fromAlias names a FROM item.
func (g *nullGen) fromAlias() string {
	if a := g.hidden; a != "" {
		g.hidden = ""
		g.reads["item named like a hidden relation"] = true
		return a
	}
	if g.named && g.pick(3) == 2 {
		if a := g.baseTable(); !slices.Contains(g.aliases, a) {
			g.aliases = append(g.aliases, a)
			g.reads["alias named like a table"] = true
			return a
		}
	}
	return g.fresh("t")
}

// columnList renames a body's columns; "" keeps them.
func (g *nullGen) columnList(kind string, cols []nullCol) (string, []nullCol) {
	if !g.named || g.pick(2) == 0 {
		return "", cols
	}
	var out []nullCol
	names := make([]string, len(cols))
	for i, c := range cols {
		names[i] = []string{"n", "id", "r"}[g.pick(3)]
		if c.blob {
			names[i] = "b"
		}
		if hasCol(nullRel{"", out}, names[i]) {
			names[i] = fmt.Sprintf("l%d", i)
		}
		out = append(out, nullCol{names[i], c.blob})
	}
	g.reads[kind] = true
	return "(" + strings.Join(names, ", ") + ")", out
}

// itemList gives a FROM item's columns new names, mostly those of other
// columns. A list may stop before the columns that keep their names.
func (g *nullGen) itemList(kind string, r nullRel) (string, nullRel) {
	var out []nullCol
	names := make([]string, len(r.cols))
	n := 0
	for i, c := range r.cols {
		names[i] = []string{"id", "n", "r", c.name}[g.pick(4)]
		if c.blob {
			names[i] = "b"
		}
		if hasCol(nullRel{"", out}, names[i]) {
			names[i] = fmt.Sprintf("l%d", i)
		}
		if names[i] != c.name {
			n = i + 1
		}
		out = append(out, nullCol{names[i], c.blob})
	}
	if n == 0 || g.pick(3) == 0 {
		n = len(names)
	} else if n < len(names) {
		g.reads["column list shorter than the table"] = true
	}
	g.reads[kind] = true
	return "(" + strings.Join(names[:n], ", ") + ")", nullRel{r.name, out}
}

// listFilter emits `c IS NOT NULL` in a query that may rename c.
func (g *nullGen) listFilter(rels []nullRel) (string, bool) {
	if !g.lists || g.pick(3) == 0 {
		return "", false
	}
	var bare []string
	for _, r := range rels {
		for _, c := range r.cols {
			if hasCol(nullRel{"", baseCols()}, c.name) && !c.blob && bareCol(rels, c.name) {
				bare = append(bare, c.name)
			}
		}
	}
	if len(bare) > 0 && g.pick(4) != 0 {
		return bare[g.pick(len(bare))] + " IS NOT NULL", true
	}
	return g.intCol(rels) + " IS NOT NULL", true
}

// cteRead picks a CTE for a sublink to read and one of its columns.
func (g *nullGen) cteRead(blob bool) (cte nullRel, col string, ok bool) {
	if !g.cteReads || len(g.ctes) == 0 || g.pick(4) == 0 {
		return nullRel{}, "", false
	}
	cte = g.ctes[g.pick(len(g.ctes))]
	var cols []string
	for _, c := range cte.cols {
		if c.blob == blob {
			cols = append(cols, c.name)
		}
	}
	if len(cols) == 0 {
		return nullRel{}, "", false
	}
	g.fromCTE++
	g.reads["sublink reads a CTE"] = true
	if g.level > 1 {
		g.reads["sublink in a nested body reads a CTE"] = true
	}
	if g.chained[cte.name] {
		g.reads["sublink reads a chained CTE"] = true
	}
	if !strings.HasPrefix(cte.name, "c") {
		g.reads["sublink reads a CTE shadowing a table"] = true
	}
	return cte, cols[g.pick(len(cols))], true
}

func (g *nullGen) pick(n int) int {
	if g.i >= len(g.b) {
		return 0
	}
	v := int(g.b[g.i]) % n
	g.i++
	return v
}

func (g *nullGen) fresh(prefix string) string {
	g.alias++
	return fmt.Sprintf("%s%d", prefix, g.alias)
}

func baseCols() []nullCol {
	return []nullCol{{"id", false}, {"n", false}, {"r", false}, {"b", true}}
}

func (g *nullGen) baseTable() string {
	// te is empty; keep it rare or most queries return no row.
	t := []string{"ta", "tb", "tc", "ta", "tb", "tc", "ta", "te"}[g.pick(8)]
	return t + g.d.sfx
}

// col picks a column of rels of the wanted kind, qualified except where
// the bare name is unambiguous.
func (g *nullGen) col(rels []nullRel, blob bool) (string, bool) {
	type cand struct{ rel, col string }
	var cs []cand
	count := map[string]int{}
	for _, r := range rels {
		for _, c := range r.cols {
			count[c.name]++
			if c.blob == blob {
				cs = append(cs, cand{r.name, c.name})
			}
		}
	}
	if len(cs) == 0 {
		return "", false
	}
	c := cs[g.pick(len(cs))]
	if c.rel == "" || (count[c.col] == 1 && g.pick(3) == 1) {
		return c.col, true
	}
	return c.rel + "." + c.col, true
}

func (g *nullGen) intCol(rels []nullRel) string {
	if c, ok := g.col(rels, false); ok {
		return c
	}
	return "1"
}

// item emits one FROM item.
func (g *nullGen) item(depth int, laterals []nullRel) (string, nullRel) {
	if !g.lists {
		return g.unlistedItem(depth, laterals)
	}
	if depth < 2 && g.pick(3) == 2 {
		var before []nullRel
		if g.outerReads {
			before = laterals
		}
		left, l := g.item(depth+1, before)
		right, r := g.item(depth+1, before)
		kind := []string{" JOIN ", " LEFT JOIN "}[g.pick(2)]
		group := nullRel{g.fresh("t"), append(slices.Clone(l.cols), r.cols...)}
		list, renamed := g.itemList("column list on a join group", group)
		return "(" + left + kind + right + " ON " + g.on([]nullRel{l, r}) + ") AS " + group.name + list, renamed
	}
	sql, r := g.unlistedItem(depth, laterals)
	if g.pick(3) == 0 {
		return sql, r
	}
	kind := "column list on a table"
	if strings.Contains(sql, "(") {
		kind = "column list on a subquery"
	}
	list, r := g.itemList(kind, r)
	return sql + list, r
}

func (g *nullGen) unlistedItem(depth int, laterals []nullRel) (string, nullRel) {
	a := g.fromAlias()
	if len(g.ctes) > 0 && (g.pick(3) == 2 || g.cteReads && g.pick(2) == 1) {
		c := g.ctes[g.pick(len(g.ctes))]
		g.fromCTE++
		return c.name + " AS " + a, nullRel{a, c.cols}
	}
	n := 8
	if depth >= 3 {
		n = 5
	}
	k := g.pick(n)
	if g.named {
		switch c := g.pick(4); {
		case depth < 2 && c > 1:
			k = 3 + c // a derived table, LATERAL half the time
		case k == 3:
			k = 0 // a view switches narrowing off for the statement
		}
	}
	if g.merges {
		switch {
		case depth < 2 && g.pick(2) == 1:
			k = 5
		case k == 3:
			k = 0
		case k == 6:
			k = 5 // LATERAL has its own rules
		}
	}
	if g.outerReads && depth < 3 {
		switch c := g.pick(4); {
		case len(laterals) > 0 && c > 1:
			k = 6
		case len(g.outer) > 0 && c == 1:
			k = 5
		}
	}
	switch k {
	case 3:
		if g.pick(2) == 1 {
			return "vw" + g.d.sfx + " AS " + a, nullRel{a, baseCols()}
		}
	case 4:
		if g.d.inherit && g.pick(2) == 1 {
			only := []string{"", "ONLY "}[g.pick(2)]
			return only + "th" + g.d.sfx + " AS " + a, nullRel{a, baseCols()}
		}
	case 5, 6:
		lat := ""
		outer := g.outer // a body that is not LATERAL sees them, too
		if k == 6 && g.d.lateral && len(laterals) > 0 {
			lat, outer = "LATERAL ", laterals
			if g.outerReads {
				g.laterals[a] = true
			}
		}
		body, cols := g.query(depth+1, nil, outer)
		list := ""
		if lat != "" { // the frontend parses a list only here
			list, cols = g.columnList("LATERAL column list", cols)
		}
		return lat + "(" + body + ") AS " + a + list, nullRel{a, cols}
	}
	return g.baseTable() + " AS " + a, nullRel{a, baseCols()}
}

func (g *nullGen) on(rels []nullRel) string {
	switch g.pick(5) {
	case 1:
		return "1 = 1"
	case 2:
		return g.intCol(rels) + " = " + g.intCol(rels) + " AND " + g.pred(rels, 2)
	case 3:
		return "1 = 0"
	case 4:
		if g.named { // keeps every row
			return "1 = 1"
		}
		fallthrough
	default:
		return g.intCol(rels) + " = " + g.intCol(rels)
	}
}

// from emits a join tree. The relations are returned with USING-merged
// columns moved to a nameless relation (reachable only as a bare name).
func (g *nullGen) from(depth int, outer []nullRel) (string, []nullRel) {
	sql, first := g.item(depth, append(slices.Clone(g.outer), outer...))
	rels := []nullRel{first}
	joins := g.pick(4)
	if g.later && depth == 0 {
		joins = max(joins, 2)
	}
	if g.outerReads { // few relations: a table read twice hides a verdict
		joins = min(joins, g.pick(3))
		if depth == 0 {
			joins = max(joins, 1)
		}
	}
	if depth > 0 {
		joins = min(joins, g.pick(3))
	}
	if g.named || g.lists || g.blocks { // with blocks, a slow join runs once per shape
		joins = min(joins, g.pick(2))
	}
	for range joins {
		var right string
		var rrels []nullRel
		hide := g.shares && g.d.name == "postgres" && depth == 0
		if (g.pick(6) == 5 || hide && g.group == "") && depth < 3 && (!g.outerReads || g.pick(3) == 2) {
			// A parenthesized join group, null-extended as a whole.
			var before []nullRel
			kinds := []string{" JOIN ", " LEFT JOIN "}
			if g.outerReads {
				before = append(slices.Clone(rels), g.outer...)
				if g.d.fullJoin {
					kinds = append(kinds, " FULL JOIN ")
				}
			}
			l, lr := g.item(depth+1, before)
			r, rr := g.item(depth+1, before)
			kind := kinds[g.pick(len(kinds))]
			rrels = []nullRel{lr, rr}
			right = "(" + l + kind + r + " ON " + g.on(rrels) + ")"
			if hide {
				group := nullRel{name: g.fresh("t")}
				g.twin, g.group, g.hidden = "", group.name, rr.name
				for _, c := range append(slices.Clone(lr.cols), rr.cols...) {
					if hasCol(lr, c.name) != hasCol(rr, c.name) {
						group.cols = append(group.cols, c)
					}
				}
				right += " AS " + group.name
				rrels = []nullRel{group}
			}
		} else {
			var r nullRel
			h := g.hidden
			right, r = g.item(depth, append(slices.Clone(rels), g.outer...))
			g.twin = cmp.Or(h, g.twin)
			rrels = []nullRel{r}
		}
		kinds := []string{" JOIN ", " LEFT JOIN ", " CROSS JOIN ", " LEFT JOIN "}
		// A LATERAL item may read across an inner or left join only.
		if inner := g.outerReads && strings.Contains(right, "LATERAL"); !inner {
			if g.d.rightJoin {
				kinds = append(kinds, " RIGHT JOIN ")
			}
			if g.d.fullJoin {
				kinds = append(kinds, " FULL JOIN ")
			}
		}
		kind := kinds[g.pick(len(kinds))]
		if g.merges && kind != " CROSS JOIN " && len(rrels) == 1 && g.pick(4) != 0 {
			if s, all, ok := g.merge(sql, kind, right, rels, rrels[0]); ok {
				sql, rels = s, all
				continue
			}
		}
		all := append(slices.Clone(rels), rrels...)
		if g.merges { // a name the right side also has is ambiguous from here on
			var kept []nullCol
			for _, c := range mergedRel(rels).cols {
				if !slices.ContainsFunc(rrels, func(r nullRel) bool { return hasCol(r, c.name) }) {
					kept = append(kept, c)
				}
			}
			all = append(append(namedRels(rels), rrels...), nullRel{"", kept})
		}
		switch {
		case kind == " CROSS JOIN ":
			sql += kind + right
		case g.pick(5) == 4 && len(rels) == 1 && len(rrels) == 1 && hasCol(rels[0], "id") && hasCol(rrels[0], "id"):
			sql += kind + right + " USING (id)"
		default:
			sql += kind + right + " ON " + g.on(all)
		}
		rels = all
	}
	return sql, rels
}

func hasCol(r nullRel, name string) bool {
	return slices.ContainsFunc(r.cols, func(c nullCol) bool { return c.name == name })
}

func (g *nullGen) pred(rels []nullRel, depth int) string {
	c := g.intCol(rels)
	n := 12
	if depth >= 3 {
		n = 7
	}
	switch g.pick(n) {
	case 0:
		return c + " IS NOT NULL"
	case 1:
		return c + " >= 0"
	case 2:
		return "NOT " + c + " IS NULL"
	case 3:
		return c + " IS NULL"
	case 4:
		return "coalesce(" + c + ", 1) >= 0"
	case 5:
		return "(" + c + ") IS NOT NULL"
	case 6:
		return "1 = 0"
	case 7:
		return "(" + g.pred(rels, depth+1) + " OR " + g.pred(rels, depth+1) + ")"
	case 8:
		return "NOT (" + g.pred(rels, depth+1) + ")"
	case 9:
		if cte, col, ok := g.cteRead(false); ok {
			return "EXISTS (SELECT 1 FROM " + cte.name + " AS e WHERE e." + col + " = " + c + ")"
		}
		return "EXISTS (SELECT 1 FROM " + g.baseTable() + " AS e WHERE e.id = " + c + ")"
	case 10:
		return "(" + g.pred(rels, depth+1) + ")"
	default:
		if cte, col, ok := g.cteRead(false); ok {
			return c + " IN (SELECT e." + col + " FROM " + cte.name + " AS e)"
		}
		return c + " IN (SELECT e.r FROM " + g.baseTable() + " AS e)"
	}
}

func (g *nullGen) where(rels []nullRel, top bool) string {
	if g.implicit && g.pick(2) == 1 {
		return "\nWHERE 1 = 0"
	}
	if (g.named || g.outerReads) && g.pick(4) != 0 {
		return ""
	}
	n := max(0, g.pick(5)-2) // mostly unfiltered: a NULL needs a row to sit in
	if n == 0 && (!g.merges || !top) && (!top || g.pick(2) == 0) {
		return ""
	}
	parts := make([]string, 0, n+1)
	for range n {
		parts = append(parts, g.pred(rels, 1))
	}
	if g.merges {
		if p, ok := g.mergedFilter(rels); ok {
			parts = append(parts, p)
		}
		if p, ok := g.listFilter(rels); ok {
			parts = append(parts, p)
		}
	}
	if len(parts) == 0 {
		parts = append(parts, "1 = 1")
	}
	sql := "\nWHERE " + strings.Join(parts, " AND ")
	if top {
		switch g.pick(4) {
		case 1:
			p := g.param()
			sql += "\n@if-present(" + p + ")\n  AND " + g.intCol(rels) + " = :" + p + "\n@endif"
		case 2:
			sql += "\n@when(mode = 1)\n  AND " + g.pred(rels, 1) + "\n@end"
		}
	}
	return sql
}

func (g *nullGen) param() string {
	g.guards++
	p := fmt.Sprintf("p%d", g.guards)
	typ := "integer"
	if g.d.name == "mysql" {
		typ = "bigint"
	}
	g.hints = append(g.hints, "-- @param "+p+": "+typ)
	return p
}

// expr emits a projection item of the wanted kind.
func (g *nullGen) expr(rels []nullRel, blob bool, depth int) string {
	if blob {
		if g.pick(3) == 2 {
			return g.scalarSub(rels, true, depth)
		}
		if c, ok := g.col(rels, true); ok {
			return c
		}
		return g.scalarSub(rels, true, depth)
	}
	c := g.intCol(rels)
	if t, name, ok := strings.Cut(c, "."); ok && g.outerReads && g.d.rowField && g.pick(6) == 5 {
		c = "(" + t + ")." + name
	}
	c = g.castCall(c)
	if (g.named || g.outerReads) && g.pick(4) != 0 {
		return c
	}
	switch g.pick(18) {
	case 6:
		return "coalesce(" + c + ", 0)"
	case 7:
		return "coalesce(" + c + ", " + g.intCol(rels) + ")"
	case 8:
		return "1"
	case 9:
		return g.scalarSub(rels, false, depth)
	case 10:
		return "CASE WHEN " + g.pred(rels, 2) + " THEN " + c + " END"
	case 11:
		return c + " + 1"
	case 12:
		return "sum(" + c + ") OVER ()"
	case 13:
		return "count(" + c + ") OVER (PARTITION BY " + g.intCol(rels) + ")"
	case 14:
		return "lag(" + c + ") OVER (ORDER BY " + g.intCol(rels) + ")"
	case 15:
		return "nullif(" + c + ", 1)"
	case 16:
		return "NULL"
	case 17:
		return "(" + c + ")"
	default:
		return c
	}
}

func (g *nullGen) scalarSub(rels []nullRel, blob bool, depth int) string {
	if cte, col, ok := g.cteRead(blob); ok {
		cond := "1 = 0"
		if i := slices.IndexFunc(cte.cols, func(c nullCol) bool { return !c.blob }); i >= 0 {
			cond = "s." + cte.cols[i].name + " = " + g.intCol(rels)
		}
		return "(SELECT s." + col + " FROM " + cte.name + " AS s WHERE " + cond + " LIMIT 1)"
	}
	col := []string{"id", "n", "r"}[g.pick(3)]
	if blob {
		col = "b"
	}
	if !blob && g.pick(3) == 2 {
		agg := []string{"count", "max", "sum"}[g.pick(3)]
		return "(SELECT " + agg + "(s." + col + ") FROM " + g.baseTable() + " AS s WHERE s.id = " + g.intCol(rels) + ")"
	}
	return "(SELECT s." + col + " FROM " + g.baseTable() + " AS s WHERE s.id = " + g.intCol(rels) + " ORDER BY s.id LIMIT 1)"
}

func (g *nullGen) agg(rels []nullRel) string {
	c := g.intCol(rels)
	filter := ""
	if g.d.filterAgg && g.pick(4) == 3 {
		filter = " FILTER (WHERE " + g.pred(rels, 2) + ")"
	}
	switch g.pick(6) {
	case 1:
		return "count(*)" + filter
	case 2:
		return "count(" + c + ")" + filter
	case 3:
		return "max(" + c + ")" + filter
	case 4:
		return "min(DISTINCT " + c + ")" + filter
	case 5:
		return "avg(" + c + ")" + filter
	default:
		return "sum(" + c + ")" + filter
	}
}

// query emits a query expression. want fixes the output kinds (a
// set-operation branch must match its sibling); nil chooses freely.
// Output columns are named after base columns half the time, so the
// analyzer's name-based resolution meets shadowed names.
func (g *nullGen) query(depth int, want []nullCol, outer []nullRel) (string, []nullCol) {
	saved, aliases, enclosing := len(g.ctes), g.aliases, g.outer
	g.level++
	g.aliases = nil
	if g.outerReads {
		g.outer = outer
	}
	defer func() { g.ctes = g.ctes[:saved:saved]; g.level--; g.aliases = aliases; g.outer = enclosing }()
	with := ""
	if want == nil && (g.pick(5) == 4 || g.cteReads && depth == 0) && depth < 3 && (depth == 0 || g.d.nestedWith) {
		var defs []string
		recursive := g.pick(6) == 5 || g.cteReads && g.pick(3) == 2
		n := 1 + g.pick(2)
		if g.cteReads {
			n++
		}
		for range n {
			name := g.fresh("c")
			if g.pick(5) == 4 || g.cteReads && g.pick(3) == 2 { // a CTE named like a base table shadows it
				name = g.baseTable()
			}
			if slices.ContainsFunc(g.ctes[saved:], func(r nullRel) bool { return r.name == name }) {
				continue
			}
			var body string
			var cols []nullCol
			readsBefore := g.fromCTE
			fixed := recursive && (!g.cteReads || g.pick(2) == 1)
			switch {
			case fixed:
				t := g.baseTable()
				cols = []nullCol{{"id", false}, {"n", false}}
				body = "SELECT s.id AS id, s.n AS n FROM " + t + " AS s UNION SELECT s.id + 1, CASE WHEN s.id > 2 THEN NULL ELSE s.n END FROM " + name + " AS s WHERE s.id < 4"
			case g.d.dmlCTE && depth == 0 && g.pick(4) == 3:
				t := g.baseTable()
				cols = baseCols()
				body = "UPDATE " + t + " AS u SET r = NULL FROM ta" + g.d.sfx + " AS x LEFT JOIN tb" + g.d.sfx + " AS y ON y.id = x.r WHERE u.id = x.id RETURNING u.id, y.n, u.r, y.b"
			default:
				var want []nullCol
				if g.cteReads && (!strings.HasPrefix(name, "c") || g.pick(3) != 0) {
					want = baseCols() // readable wherever a base table is
				}
				body, cols = g.query(depth+1, want, g.outer)
			}
			if g.cteReads {
				// SQLite reads a body's own name as recursion, which here has
				// no end condition.
				if !fixed && strings.Contains(body, " "+name+" AS ") {
					name = g.fresh("c")
				}
				if g.fromCTE > readsBefore {
					g.chained[name] = true
				}
			}
			list := ""
			if !fixed {
				list, cols = g.columnList("CTE column list", cols)
			}
			defs = append(defs, name+list+" AS ("+body+")")
			g.ctes = append(g.ctes, nullRel{name, cols})
		}
		if len(defs) > 0 {
			with = "WITH "
			if recursive {
				with = "WITH RECURSIVE "
			}
			with += strings.Join(defs, ", ") + "\n"
		}
	}
	core, cols := g.core(depth, want, outer)
	if g.pick(7) == 6 && depth < 3 {
		op := []string{"\nUNION ALL ", "\nUNION ", "\nEXCEPT ", "\nINTERSECT "}[g.pick(4)]
		rhs, _ := g.core(3, cols, nil)
		return with + core + op + rhs, cols
	}
	return with + core, cols
}

// joinStar emits a star over a join that may merge or reorder its columns.
// The columns are listed as written, so a column list over them, or a report
// matched by position, meets the order the server uses instead.
func (g *nullGen) joinStar(depth int) (string, []nullCol) {
	left, l := g.item(depth+1, nil)
	if g.pick(3) == 2 { // no column in common
		l = nullRel{g.fresh("t"), []nullCol{{"k", false}}}
		left = "(SELECT DISTINCT s.id AS k FROM " + g.baseTable() + " AS s) AS " + l.name
	}
	right, r := g.item(depth+1, nil)
	kind := []string{"JOIN ", "LEFT JOIN ", "RIGHT JOIN "}[g.pick(3)]
	cols := slices.Clone(l.cols)
	using := hasCol(l, "id") && hasCol(r, "id") && g.pick(2) == 1
	for _, c := range r.cols {
		if merged := hasCol(l, c.name) && (!using || c.name == "id"); !merged {
			cols = append(cols, c)
		}
	}
	if using {
		g.reads["star over USING"] = true
		return "SELECT DISTINCT *\nFROM " + left + " " + kind + right + " USING (id)", cols
	}
	g.reads["star over NATURAL"] = true
	return "SELECT DISTINCT *\nFROM " + left + " NATURAL " + kind + right, cols
}

func (g *nullGen) core(depth int, want []nullCol, outer []nullRel) (string, []nullCol) {
	if g.named && want == nil && depth < 3 && g.pick(6) == 5 {
		return g.joinStar(depth)
	}
	top := depth == 0
	defer func(twin, group string) { g.twin, g.group = twin, group }(g.twin, g.group)
	g.twin, g.group = "", ""
	from, rels := g.from(depth, nil)
	g.filtered, g.hidden = "", ""
	if top && g.pick(5) == 4 {
		p := g.param()
		a := g.fresh("g")
		kind := []string{"JOIN ", "LEFT JOIN "}[g.pick(2)]
		from += "\n@if-present(" + p + ")\n" + kind + g.baseTable() + " AS " + a + " ON " + a + ".id = " + g.intCol(rels) + " AND " + a + ".id = :" + p + "\n@endif"
	}
	vis := rels
	if len(outer) > 0 {
		vis = append(slices.Clone(rels), outer...)
	}
	where := g.where(vis, top)
	if g.blocks && top {
		return g.blocksCore(vis, from, where)
	}

	if want == nil && g.pick(9) == 8 { // star
		var cols []nullCol
		seen := map[string]bool{}
		dup := false
		for _, r := range rels {
			for _, c := range r.cols {
				dup = dup || seen[c.name]
				seen[c.name] = true
				cols = append(cols, c)
			}
		}
		proj := "*"
		if len(rels) > 0 && rels[0].name != "" && (dup || g.pick(2) == 1) {
			proj, cols = rels[0].name+".*", slices.Clone(rels[0].cols)
		}
		if g.d.rowField && len(g.outer) > 0 && g.pick(2) == 1 { // MySQL has no such star
			r := g.outer[g.pick(len(g.outer))]
			proj, cols = r.name+".*", slices.Clone(r.cols)
			g.reads["star of an outer relation"] = true
		}
		if g.pick(2) == 1 && !hasCol(nullRel{"", cols}, "sb") {
			proj += ", " + g.scalarSub(rels, true, depth) + " AS sb"
			cols = append(cols, nullCol{"sb", true})
		}
		return "SELECT " + proj + "\nFROM " + from + where, cols
	}

	kinds := want
	if kinds == nil {
		n := 1 + g.pick(3)
		for i := range n {
			c := nullCol{name: fmt.Sprintf("o%d", i), blob: g.pick(4) == 3}
			if g.named || g.merges || g.pick(2) == 1 {
				names := []string{"id", "n", "r"}
				c.name = names[i%3]
				if c.blob {
					c.name = "b"
				}
			}
			if hasCol(nullRel{"", kinds}, c.name) {
				c.name = fmt.Sprintf("o%d", i)
			}
			kinds = append(kinds, c)
		}
	}
	if g.implicit && g.pick(3) != 2 {
		if sql, cols, ok := g.implicitCore(depth, kinds, want == nil, vis, from, where); ok {
			return sql, cols
		}
	}
	items := make([]string, len(kinds))
	tail := ""
	mode := g.pick(6) // 4 = aggregate, 5 = GROUP BY
	twins := g.twinCols(rels)
	if len(twins) > 0 && mode < 4 {
		mode = 5
	}
	if slices.ContainsFunc(kinds, func(c nullCol) bool { return c.blob }) || g.named && g.pick(3) != 0 {
		mode = 0
	}
	switch mode {
	case 4:
		for i := range kinds {
			items[i] = g.agg(vis)
		}
	case 5:
		gc := g.intCol(g.readable(rels, vis))
		switch {
		case gc == "1":
			gc = "1 + 0"
		case g.pick(4) == 3: // a total grouping expression
			gc = "coalesce(" + gc + ", 0)"
		default:
			gc = g.castCall(gc)
		}
		for i := range kinds {
			items[i] = gc
			if g.pick(3) != 0 {
				items[i] = g.agg(vis)
			}
			if len(twins) > 0 && i == 0 {
				g.reads["aggregate of a merged column under a shared name"] = true
				items[i] = "max(" + g.twin + "." + twins[g.pick(len(twins))].name + ")"
			}
		}
		tail = "\nGROUP BY " + gc
		if g.d.rollup != "" && g.pick(4) == 3 {
			tail = "\nGROUP BY " + fmt.Sprintf(g.d.rollup, gc)
		}
		if g.pick(4) == 3 {
			tail += "\nHAVING " + gc + " IS NOT NULL"
		}
	default:
		for i, k := range kinds {
			if c, ok := g.filteredCol(vis); ok && !k.blob {
				items[i] = c
				continue
			}
			items[i] = g.expr(g.readable(rels, vis), k.blob, depth)
		}
	}
	for i, k := range kinds {
		items[i] += " AS " + k.name
	}
	distinct := ""
	if g.pick(8) == 7 || g.named && depth > 0 && g.pick(2) == 1 { // MySQL materializes the body
		distinct = "DISTINCT "
	}
	return "SELECT " + distinct + strings.Join(items, ", ") + "\nFROM " + from + where + tail, kinds
}

// readable narrows what a select item reads, with outerReads: to the columns
// of the enclosing levels, or without any to those of the LATERAL items.
func (g *nullGen) readable(rels, vis []nullRel) []nullRel {
	if !g.outerReads || g.pick(4) == 0 {
		return vis
	}
	if len(g.outer) > 0 {
		return g.outer
	}
	if g.pick(2) == 0 { // a column that keeps its verdict beside them
		return vis
	}
	var out []nullRel
	for _, r := range rels {
		if g.laterals[r.name] {
			out = append(out, r)
		}
	}
	if len(out) == 0 {
		return vis
	}
	return out
}

// castCall calls int4 on the column c, with castCalls.
func (g *nullGen) castCall(c string) string {
	if !g.castCalls || !g.d.rowField {
		return c
	}
	return []string{c, "int4(" + c + ")", "(" + c + ").int4"}[g.pick(3)]
}

func (g *nullGen) dml() string {
	t := g.baseTable()
	ret := "\nRETURNING id, n, r, b"
	self := []nullRel{{"", baseCols()}}
	switch g.pick(5) {
	case 1:
		return "DELETE FROM " + t + g.where(self, true) + ret
	case 2:
		return "INSERT INTO " + t + " (id, n, r, b) SELECT s.id + 100, s.n, s.r, s.b FROM " + g.baseTable() + " AS s" + g.where([]nullRel{{"s", baseCols()}}, false) + ret
	case 3:
		return "INSERT INTO " + t + " (id, n, r, b) VALUES (1, 1, 1, 'z') ON CONFLICT (id) DO UPDATE SET r = NULL" + ret
	case 4:
		from, rels := g.from(2, nil)
		rels = append(rels, nullRel{"u", baseCols()})
		return "UPDATE " + t + " AS u SET r = " + g.intCol(rels) + " FROM " + from + "\nWHERE " + g.pred(rels, 1) + " AND " + g.pred(rels, 1) +
			"\nRETURNING u.id, u.r AS ur, " + g.expr(rels, false, 3) + " AS x, " + g.expr(rels, true, 3) + " AS y"
	default:
		return "UPDATE " + t + " SET r = NULL" + g.where(self, true) + ret
	}
}

// generate returns a one-query template and whether it writes.
func (g *nullGen) generate() (string, bool) {
	if bytes.HasPrefix(g.b, implicitPrefix) {
		g.i, g.implicit, g.reads = len(implicitPrefix), true, map[string]bool{}
	}
	if bytes.HasPrefix(g.b, outerReadsPrefix) {
		g.i, g.outerReads = len(outerReadsPrefix), true
		g.reads, g.laterals = map[string]bool{}, map[string]bool{}
		if bytes.HasPrefix(g.b[g.i:], castCallsPrefix) {
			g.i, g.castCalls = g.i+len(castCallsPrefix), true
		}
	}
	if bytes.HasPrefix(g.b[g.i:], namedPrefix) {
		g.i += len(namedPrefix)
		g.named, g.reads = true, map[string]bool{}
	}
	if bytes.HasPrefix(g.b, mergesPrefix) {
		g.i, g.merges, g.reads = len(mergesPrefix), true, map[string]bool{}
	}
	if bytes.HasPrefix(g.b, sharesPrefix) {
		g.i, g.merges, g.shares, g.reads = len(sharesPrefix), true, true, map[string]bool{}
	}
	if bytes.HasPrefix(g.b, laterPrefix) {
		g.i, g.merges, g.shares, g.later, g.reads = len(laterPrefix), true, true, true, map[string]bool{}
	}
	if (g.i == 0 || g.outerReads && !g.named) && bytes.HasPrefix(g.b[g.i:], listsPrefix) {
		g.i, g.merges, g.lists, g.reads = g.i+len(listsPrefix), true, g.d.tableLists, map[string]bool{}
	}
	if bytes.HasPrefix(g.b[g.i:], cteReadsPrefix) {
		g.i += len(cteReadsPrefix)
		g.cteReads = true
		g.chained = map[string]bool{}
		if g.reads == nil {
			g.reads = map[string]bool{}
		}
	}
	if bytes.HasPrefix(g.b[g.i:], blocksPrefix) {
		g.i += len(blocksPrefix)
		g.blocks = true
		if g.reads == nil {
			g.reads = map[string]bool{}
		}
	}
	dml := !g.blocks && g.d.returning && g.pick(8) == 7
	var body string
	if dml {
		body = g.dml()
	} else {
		body, _ = g.query(0, nil, nil)
	}
	body = g.respell(body)
	head := "-- name: Q :many\n"
	for _, h := range g.hints {
		head += h + "\n"
	}
	return head + body + "\n", dml || strings.Contains(body, "RETURNING")
}

// nullCase is what one generated input established.
type nullCase struct {
	src      string
	usable   bool // accepted, and at least one shape ran
	nonNull  bool // some column was claimed non-null and a row was read
	sawNulls bool // some column returned NULL
	refusal  string
	reads    map[string]bool // nullGen.reads
}

// checkVerdictSound is the property.
func checkVerdictSound(t *testing.T, d nullDialect, eng nullEngine, raw []byte) nullCase {
	t.Helper()
	g := newNullGen(raw, d)
	src, writes := g.generate()
	if d.name == "mysql" {
		// ONLY_FULL_GROUP_BY rejects most columns beside an aggregate.
		mode := "DEFAULT"
		if g.implicit {
			mode = "''"
		}
		if err := eng.exec("SET SESSION sql_mode = "+mode, nil); err != nil {
			t.Fatal(err)
		}
	}
	c := checkVerdictSoundSrc(t, d, eng, src, writes)
	c.src, c.reads = src, g.reads
	return c
}

func checkVerdictSoundSrc(t testing.TB, d nullDialect, eng nullEngine, src string, writes bool) nullCase {
	t.Helper()
	refuse := func(format string, a ...any) nullCase { return nullCase{refusal: fmt.Sprintf(format, a...)} }
	drv := driverFor(config.Config{Dialect: d.name})
	f, diags := template.NewScanner(drv.profile).ScanFile("q.sql", []byte(src))
	if diagnostics.HasErrors(diags) || len(f.Queries) != 1 {
		return refuse("scan: %+v", diags)
	}
	q := f.Queries[0]
	_, rs, diags, err := scanChecks(drv, nil, q, 0, false)
	if err != nil || diagnostics.HasErrors(diags) || len(rs) == 0 {
		return refuse("checks: %v %+v", err, diags)
	}
	tree, err := drv.frontend.Parse(rs[0].SQL)
	if err != nil {
		return refuse("parse: %v", err)
	}
	if diags := rules.CheckResolved(drv.profile, q, rs[0], tree, eng.cat); diagnostics.HasErrors(diags) {
		return refuse("resolve: %+v", diags)
	}
	descs := make([]dialect.Desc, len(rs))
	for i := range rs {
		if descs[i], err = eng.oracle.Describe(context.Background(), rs[i].SQL); err != nil {
			eng.requireAlive(t, err)
			return refuse("describe: %v", err)
		}
	}
	verdicts, err := nullability.AnalyzeAllVerdicts(drv.profile, drv.frontend, rs, descs, eng.cat, nil)
	if err != nil {
		t.Fatalf("analyze: %v\n%s", err, src)
	}

	var out nullCase
	keys, _ := shape.Enumerate(q, 64)
	for _, k := range keys {
		r, err := ast.RenderShape(drv.profile, q, k.Guards, k.Selection(), k.OrderSelection(), k.InSelection())
		if err != nil {
			t.Fatalf("shape %s: render: %v\n%s", k, err, src)
		}
		if writes {
			if err := eng.exec("BEGIN", nil); err != nil {
				t.Fatal(err)
			}
		}
		_, rows, err := eng.query(r.SQL, leakArgsNull(r.ParamsSeq))
		if writes {
			if err := eng.exec("ROLLBACK", nil); err != nil {
				t.Fatal(err)
			}
		}
		if err != nil {
			eng.requireAlive(t, err)
			out.refusal = fmt.Sprintf("execute: %v", err)
			continue // a data-dependent runtime error, e.g. a key collision
		}
		out.usable = true
		for _, row := range rows {
			if len(row) != len(verdicts) {
				t.Fatalf("shape %s returned %d columns, the analyzer judged %d\n%s", k, len(row), len(verdicts), src)
			}
			for i, v := range verdicts {
				out.nonNull = out.nonNull || !v.Nullable
				if row[i] != nullCell {
					continue
				}
				out.sawNulls = true
				if !v.Nullable {
					t.Fatalf("UNSOUND VERDICT: column %d %q is claimed non-null (%s) but %s returned NULL\ntemplate:\n%s\nshape %s:\n%s",
						i, descs[0].Columns[i].Name, v.Reason, d.name, src, k, r.SQL)
				}
			}
		}
	}
	return out
}

// leakArgsNull binds every guard parameter to 1, an id every seeded
// table but tc has.
func leakArgsNull(seq []string) []any {
	args := make([]any, len(seq))
	for i := range seq {
		args[i] = int64(1)
	}
	return args
}

// sqliteNullEngine bounds every statement. SQLite treats a CTE that
// names itself as recursive even without RECURSIVE, so a generated body
// over a same-named base table can run forever and stall a fuzz worker.
type sqliteNullEngine struct{ sqliteLeakEngine }

func (e sqliteNullEngine) query(sql string, args []any) ([]string, [][]string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancel()
	old := e.conn.SetInterrupt(ctx)
	defer e.conn.SetInterrupt(old)
	return e.sqliteLeakEngine.query(sql, args)
}

func (e sqliteNullEngine) exec(sql string, args []any) error {
	// An interrupted write has already rolled its transaction back.
	if sql == "ROLLBACK" && e.conn.GetAutocommit() {
		return nil
	}
	return e.sqliteLeakEngine.exec(sql, args)
}

func newSQLiteNullEngine(tb testing.TB) nullEngine {
	tb.Helper()
	d := sqliteNullDialect
	conn, cleanup, err := devdb.AcquireSQLite(context.Background(), devdb.Config{
		SchemaSQL: []string{strings.Join(nullSchema(d), ";\n") + ";"},
	})
	if err != nil {
		tb.Fatal(err)
	}
	tb.Cleanup(cleanup)
	return seedNullEngine(tb, d, sqliteNullEngine{sqliteLeakEngine{conn}}, sqlite.NewOracle(conn))
}

func seedNullEngine(tb testing.TB, d nullDialect, eng leakEngine, oracle dialect.Oracle) nullEngine {
	tb.Helper()
	for _, s := range nullData(d) {
		if err := eng.exec(s, nil); err != nil {
			tb.Fatalf("%s: %v", s, err)
		}
	}
	cat, err := oracle.Snapshot(context.Background())
	if err != nil {
		tb.Fatal(err)
	}
	return nullEngine{leakEngine: eng, oracle: oracle, cat: cat}
}

// nullInput is the i-th pseudo-random input: fixed seed, so a failure
// reproduces.
func nullInput(i int) []byte {
	r := rand.New(rand.NewPCG(uint64(i), 0x5e1f))
	// Long enough that a CTE body does not starve the query around it.
	b := make([]byte, 32+r.IntN(400))
	for j := range b {
		b[j] = byte(r.Uint32())
	}
	return b
}

// nullSpellInput is nullInput with spelling choices in front.
func nullSpellInput(i int) []byte { return respelledInput(i, nullInput(i)) }

// nullSpellCTEInput carries both markers: WITH lists read by sublinks, in
// varying spellings.
func nullSpellCTEInput(i int) []byte { return respelledInput(i, nullCTEInput(i)) }

func respelledInput(i int, input []byte) []byte {
	r := rand.New(rand.NewPCG(uint64(i), 0xca5e))
	b := []byte(nullSpellMark)
	for range nullSpellLen {
		b = append(b, byte(r.Uint32()))
	}
	return append(b, input...)
}

// nullCTEInput is nullInput(i) with sublinks reading CTEs.
func nullCTEInput(i int) []byte {
	return append(slices.Clone(cteReadsPrefix), nullInput(i)...)
}

// nullNamedInput is nullInput(i) with nullGen.named, and sublinks reading
// CTEs in every second one.
func nullNamedInput(i int) []byte {
	b := slices.Clone(namedPrefix)
	if i%2 == 1 {
		b = append(b, cteReadsPrefix...)
	}
	return append(b, nullInput(i)...)
}

// nullImplicitInput is nullInput(i) with nullGen.implicit, and sublinks
// reading CTEs in every second one.
func nullImplicitInput(i int) []byte {
	b := slices.Clone(implicitPrefix)
	if i%2 == 1 {
		b = append(b, cteReadsPrefix...)
	}
	return append(b, nullInput(i)...)
}

// nullOuterInput is nullInput(i) with nullGen.outerReads, and sublinks
// reading CTEs in every fourth one.
func nullOuterInput(i int) []byte {
	b := slices.Clone(outerReadsPrefix)
	if i%4 == 3 {
		b = append(b, cteReadsPrefix...)
	}
	return append(b, nullInput(i)...)
}

// nullBlocksInput is nullInput(i) with nullGen.blocks.
func nullBlocksInput(i int) []byte {
	return append(slices.Clone(blocksPrefix), nullInput(i)...)
}

var nullBlocksKinds = []string{"@choose of a GROUP BY or none", "@choose of an ORDER BY", "@if-present", "FROM (SELECT", "WITH "}

var nullImplicitKinds = []string{
	"aggregate in a window", "aggregate in a subquery", "aggregate two subqueries down", "aggregate over a subquery",
	"aggregate over a subquery's star", "aggregate below the statement", "@choose of an aggregate or a column", "@choose of a GROUP BY",
}

// nullMergedInput is nullInput(i) with nullGen.merges.
func nullMergedInput(i int) []byte {
	return append(slices.Clone(mergesPrefix), nullInput(i)...)
}

// nullSharedInput is nullInput(i) with nullGen.shares.
func nullSharedInput(i int) []byte {
	return append(slices.Clone(sharesPrefix), nullInput(i)...)
}

// nullLaterInput is nullInput(i) with nullGen.later.
func nullLaterInput(i int) []byte {
	return append(slices.Clone(laterPrefix), nullInput(i)...)
}

// nullListInput is nullInput(i) with nullGen.lists.
func nullListInput(i int) []byte {
	return append(slices.Clone(listsPrefix), nullInput(i)...)
}

// nullListOuterInput is nullInput(i) with nullGen.outerReads and nullGen.lists.
func nullListOuterInput(i int) []byte {
	return slices.Concat(outerReadsPrefix, listsPrefix, nullInput(i))
}

// nullListBlocksInput is nullInput(i) with nullGen.lists and nullGen.blocks.
func nullListBlocksInput(i int) []byte {
	return slices.Concat(listsPrefix, blocksPrefix, nullInput(i))
}

var nullListKinds = []string{
	"column list on a table", "column list on a subquery", "column list on a join group", "column list shorter than the table",
}

var nullMergedKinds = []string{"filter on a merged column", "NATURAL", " USING ("}

// nullCastInput is nullInput(i) with nullGen.outerReads and nullGen.castCalls.
func nullCastInput(i int) []byte {
	return slices.Concat(outerReadsPrefix, castCallsPrefix, nullInput(i))
}

var nullCTEReadKinds = []string{
	"sublink reads a CTE", "sublink in a nested body reads a CTE",
	"sublink reads a chained CTE", "sublink reads a CTE shadowing a table",
}

// checkNullGeneratorLive runs n generated inputs through the property
// and fails when too few reach it.
func checkNullGeneratorLive(t *testing.T, d nullDialect, eng nullEngine, input func(int) []byte, n int, constructs ...string) {
	t.Helper()
	checkNullInputsLive(t, d, eng, n, input, func(c nullCase, k string) bool {
		return strings.Contains(c.src, k) || c.reads[k]
	}, constructs...)
}

// checkNullInputsLive is checkNullGeneratorLive with has deciding whether
// a case contains a construct.
func checkNullInputsLive(t *testing.T, d nullDialect, eng nullEngine, n int, input func(int) []byte,
	has func(c nullCase, construct string) bool, constructs ...string) {

	t.Helper()
	usable, judged := 0, 0
	refusals, seen := map[string]int{}, map[string]int{}
	for i := range n {
		c := checkVerdictSound(t, d, eng, input(i))
		if c.usable {
			usable++
		} else {
			refusals[c.refusal[:min(len(c.refusal), 90)]]++
		}
		if c.nonNull && c.sawNulls {
			judged++
			for _, k := range constructs {
				if has(c, k) {
					seen[k]++
				}
			}
		}
	}
	for _, k := range constructs {
		if seen[k] == 0 {
			t.Errorf("no query with %q reached the property; the generator no longer covers it", k)
		}
	}
	t.Logf("%s: constructs reaching the property: %v", d.name, seen)
	t.Logf("%s: usable %d/%d, with a non-null claim beside a NULL %d", d.name, usable, n, judged)
	if usable < n/2 {
		t.Errorf("only %d/%d generated queries are usable; refusals: %v", usable, n, refusals)
	}
	minJudged := n / 20
	if d.name == "mysql" {
		// MySQL reports a column read through a merged derived table under
		// the alias inside it, so fewer columns have a source to judge.
		minJudged = n / 40
	}
	if judged < minJudged {
		t.Errorf("only %d/%d queries both claim a non-null column and return a NULL; the property is close to vacuous", judged, n)
	}
}

// historicNull are the proven unsound narrowings, written out so that
// they keep their meaning when the generator changes. "{}" is the
// dialect's table suffix.
var historicNull = []struct {
	name   string
	only   string // "" = every dialect
	writes bool
	src    string
}{
	{name: "guarded IS NOT NULL (F1a)", src: `-- name: Q :many
SELECT x.id, x.r FROM ta{} AS x
WHERE 1 = 1
@when(mode = 1)
  AND x.r IS NOT NULL
@end
`},
	{name: "guarded inner join (F1b)", src: `-- name: Q :many
-- @param p1: integer
SELECT x.id, x.r FROM ta{} AS x
@if-present(p1)
JOIN tb{} AS g ON g.id = x.r AND g.id = :p1
@endif
`},
	{name: "UPDATE RETURNING yields the new row", writes: true, src: `-- name: Q :many
UPDATE ta{} SET r = NULL WHERE r IS NOT NULL RETURNING id, r
`},
	{name: "outer join", src: `-- name: Q :many
SELECT x.id, y.n FROM ta{} AS x LEFT JOIN tb{} AS y ON y.id = x.r
`},
	{name: "outer join around a CTE", src: `-- name: Q :many
WITH c AS (SELECT y.id AS id, y.n AS n FROM tb{} AS y)
SELECT x.id, c.n FROM ta{} AS x LEFT JOIN c ON c.id = x.r
`},
	{name: "scalar subquery", src: `-- name: Q :many
SELECT x.id, (SELECT s.b FROM ta{} AS s WHERE s.id = x.r) AS sb FROM ta{} AS x
`},
	{name: "star beside a scalar subquery", src: `-- name: Q :many
SELECT x.*, (SELECT s.b FROM ta{} AS s WHERE s.id = x.r) AS sb FROM ta{} AS x
`},
	{name: "scalar subquery in a derived table", src: `-- name: Q :many
SELECT q.id, q.sb FROM (SELECT x.id AS id, (SELECT s.b FROM ta{} AS s WHERE s.id = x.r) AS sb FROM ta{} AS x) AS q
`},
	{name: "view body with an outer join", src: `-- name: Q :many
SELECT v.id, v.n FROM vw{} AS v JOIN tb{} AS y ON 1 = 1
`},
	{name: "set operation, column", src: `-- name: Q :many
SELECT x.id AS v FROM ta{} AS x UNION ALL SELECT y.r FROM tb{} AS y
`},
	{name: "set operation, total expression", src: `-- name: Q :many
SELECT count(*) AS v FROM ta{} AS x UNION ALL SELECT y.r FROM tb{} AS y
`},
	{name: "ROLLUP, column", only: "postgres", src: `-- name: Q :many
SELECT x.n, count(*) AS c FROM ta{} AS x GROUP BY ROLLUP (x.n)
`},
	{name: "ROLLUP, total expression", only: "postgres", src: `-- name: Q :many
SELECT coalesce(x.r, 0) AS v, count(*) AS c FROM ta{} AS x GROUP BY ROLLUP (coalesce(x.r, 0))
`},
	{name: "LATERAL under an outer join", only: "postgres", src: `-- name: Q :many
SELECT x.id, l.n FROM ta{} AS x LEFT JOIN LATERAL (SELECT y.n AS n FROM tb{} AS y WHERE y.id = x.r) AS l ON 1 = 1
`},
	{name: "inheritance child without NOT NULL", only: "postgres", src: `-- name: Q :many
SELECT h.id, h.n FROM th{} AS h
`},
}

// checkHistoricNull runs the property on every historic counterexample
// and requires each to return the NULL that makes it one.
func checkHistoricNull(t *testing.T, d nullDialect, eng nullEngine) {
	t.Helper()
	for _, h := range historicNull {
		if h.only != "" && h.only != d.name {
			continue
		}
		t.Run(h.name, func(t *testing.T) {
			c := checkVerdictSoundSrc(t, d, eng, strings.ReplaceAll(h.src, "{}", d.sfx), h.writes)
			if !c.usable || !c.sawNulls {
				t.Errorf("the counterexample is vacuous (usable %v, returned a NULL %v): %s", c.usable, c.sawNulls, c.refusal)
			}
		})
	}
}

func TestNullabilitySound_SQLiteHistoric(t *testing.T) {
	checkHistoricNull(t, sqliteNullDialect, newSQLiteNullEngine(t))
}

// A query that never ends is refused, and the engine stays usable.
func TestNullabilitySound_SQLiteRunawayQueryIsRefused(t *testing.T) {
	eng := newSQLiteNullEngine(t)
	c := checkVerdictSoundSrc(t, sqliteNullDialect, eng, `-- name: Q :many
WITH ta AS (SELECT y.n AS id FROM tb AS y UNION ALL SELECT x.id AS id FROM ta AS x)
SELECT q.id FROM ta AS q
`, false)
	if c.usable || !strings.Contains(c.refusal, "interrupted") {
		t.Errorf("want the endless query interrupted, got usable %v, refusal %q", c.usable, c.refusal)
	}
	if c := checkVerdictSoundSrc(t, sqliteNullDialect, eng, "-- name: Q :many\nSELECT x.id, x.r FROM ta AS x\n", false); !c.usable {
		t.Errorf("the engine is unusable after an interrupt: %s", c.refusal)
	}
}

// fatalTB records a Fatalf instead of failing the enclosing test.
type fatalTB struct {
	testing.TB
	msg string
}

func (f *fatalTB) Fatalf(format string, args ...any) {
	f.msg = fmt.Sprintf(format, args...)
	runtime.Goexit()
}

// A lost engine must fail the run: refusals are skipped, so every later
// input would otherwise pass without being checked.
func TestNullabilitySound_LostEngineFails(t *testing.T) {
	src := "-- name: Q :many\nSELECT x.nope FROM ta AS x\n" // the engine refuses it
	run := func(eng nullEngine) string {
		tb := &fatalTB{TB: t}
		done := make(chan struct{})
		go func() {
			defer close(done)
			checkVerdictSoundSrc(tb, sqliteNullDialect, eng, src, false)
		}()
		<-done
		return tb.msg
	}
	eng := newSQLiteNullEngine(t)
	if msg := run(eng); msg != "" {
		t.Errorf("a refused query on a live engine must not fail: %s", msg)
	}
	eng.lost = func() error { return errors.New("connection closed") }
	if msg := run(eng); !strings.Contains(msg, "connection closed") {
		t.Errorf("a lost engine must fail the run, got %q", msg)
	}
}

func FuzzNullabilitySound_SQLite(f *testing.F) {
	for i := range 64 {
		f.Add(nullInput(i))
		f.Add(nullSpellInput(i))
		f.Add(nullCTEInput(i))
		f.Add(nullSpellCTEInput(i))
		f.Add(nullImplicitInput(i))
		f.Add(nullMergedInput(i))
		f.Add(nullBlocksInput(i))
	}
	// Inputs that catch an analyzer blind to an aggregate without GROUP BY: in
	// any place (30), in a derived table or CTE (5113), beside a column of
	// another @choose block (1268), with a subquery as argument (4548).
	for _, i := range []int{30, 5113, 1268, 4548} {
		f.Add(nullImplicitInput(i))
	}
	f.Add(nullMergedInput(8326)) // IS NOT NULL on a name USING merges with the null-extended column
	f.Add(nullSharedInput(6172)) // the same, qualified with a name that two FROM items share
	f.Add(nullLaterInput(7469))  // max over such a name, whose first item is null-extended and whose second is not
	// Inputs that catch an analyzer comparing names exactly: any of them
	// (81), the view lookup (1227), poisoning (19636), CTE lookup (28972).
	for _, i := range []int{81, 1227, 19636, 28972} {
		f.Add(nullSpellInput(i))
	}
	// Generator-form seeds of historic bugs the first 64 miss: UPDATE …
	// RETURNING, F1a, null extension into a CTE. A generator change
	// re-decodes them; historicNull holds the durable form.
	for _, i := range []int{3684, 13587, 25462} {
		f.Add(nullInput(i))
	}
	f.Add(nullCTEInput(18387)) // a CTE body whose sublink reads a BLOB of another, shadowing CTE
	// Inputs that catch poisoning that compares CTE names exactly.
	f.Add(nullSpellCTEInput(18387))
	f.Add(nullSpellCTEInput(47527))
	eng := newSQLiteNullEngine(f)
	f.Fuzz(func(t *testing.T, raw []byte) {
		checkVerdictSound(t, sqliteNullDialect, eng, raw)
	})
}

func TestNullabilitySound_SQLiteGeneratorIsLive(t *testing.T) {
	checkNullGeneratorLive(t, sqliteNullDialect, newSQLiteNullEngine(t), nullInput, 2000,
		"@if-present", "@when", "LEFT JOIN", "WITH ", "FROM (SELECT", "UNION", "GROUP BY", "RETURNING", "FROM vw", "OVER (",
		"WITH RECURSIVE", "USING (id)", "SELECT DISTINCT", "FILTER", "HAVING", "SELECT *", "INTERSECT", "ON CONFLICT", "DELETE FROM")
}

// nullNameKinds sorts the generated names; a schema name counts as varied
// when it is not spelled as declared, a query's own name when the query
// spells it in two ways.
var nullNameKinds = map[string]*regexp.Regexp{
	"table":  regexp.MustCompile(`^t[abce]$`),
	"view":   regexp.MustCompile(`^vw$`),
	"column": regexp.MustCompile(`^(id|n|r|b)$`),
	"CTE":    regexp.MustCompile(`^c\d+$`),
	"alias":  regexp.MustCompile(`^t\d+$`),
}

func hasNameVariant(src, kind string) bool {
	first := map[string]string{}
	for _, tok := range regexp.MustCompile(`(?m)^(--|@).*$|'[^']*'|:\w+|\w+`).FindAllString(src, -1) {
		low := strings.ToLower(tok)
		if !nullNameKinds[kind].MatchString(low) {
			continue
		}
		if kind != "CTE" && kind != "alias" {
			first[low] = low
		} else if first[low] == "" {
			first[low] = tok
		}
		if tok != first[low] {
			return true
		}
	}
	return false
}

func spellsApart(c nullCase, kind string) bool { return hasNameVariant(c.src, kind) }

func TestNullabilitySound_SQLiteSpellingsAreLive(t *testing.T) {
	checkNullInputsLive(t, sqliteNullDialect, newSQLiteNullEngine(t), 2000, nullSpellInput, spellsApart,
		"table", "view", "column", "CTE", "alias")
}

func TestNullabilitySound_SQLiteMergedColumnsAreLive(t *testing.T) {
	checkNullGeneratorLive(t, sqliteNullDialect, newSQLiteNullEngine(t), nullMergedInput, 2000, nullMergedKinds...)
}

func TestNullabilitySound_SQLiteSharedNamesAreLive(t *testing.T) {
	checkNullGeneratorLive(t, sqliteNullDialect, newSQLiteNullEngine(t), nullSharedInput, 2000, "two items of one name")
}

func TestNullabilitySound_SQLiteLaterSharedNamesAreLive(t *testing.T) {
	checkNullGeneratorLive(t, sqliteNullDialect, newSQLiteNullEngine(t), nullLaterInput, 8000,
		"two items of one name", "aggregate of a merged column under a shared name")
}

func TestNullabilitySound_SQLiteCTEReadsAreLive(t *testing.T) {
	checkNullGeneratorLive(t, sqliteNullDialect, newSQLiteNullEngine(t), nullCTEInput, 2000, nullCTEReadKinds...)
}

func TestNullabilitySound_SQLiteImplicitAggregatesAreLive(t *testing.T) {
	checkNullGeneratorLive(t, sqliteNullDialect, newSQLiteNullEngine(t), nullImplicitInput, 2000, nullImplicitKinds...)
}

func TestNullabilitySound_SQLiteChooseBlocksAreLive(t *testing.T) {
	checkNullGeneratorLive(t, sqliteNullDialect, newSQLiteNullEngine(t), nullBlocksInput, 2000, nullBlocksKinds...)
}

// The spellings must vary the CTE names, in every kind of CTE read.
func TestNullabilitySound_SQLiteSpelledCTEReadsAreLive(t *testing.T) {
	checkNullInputsLive(t, sqliteNullDialect, newSQLiteNullEngine(t), 2000, nullSpellCTEInput,
		func(c nullCase, kind string) bool { return c.reads[kind] && spellsApart(c, "CTE") }, nullCTEReadKinds...)
}
