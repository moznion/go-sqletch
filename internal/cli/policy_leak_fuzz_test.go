package cli

import (
	"context"
	"fmt"
	"math/rand/v2"
	"regexp"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	sqlite3 "github.com/ncruces/go-sqlite3"

	"github.com/moznion/go-sqletch/internal/ast"
	"github.com/moznion/go-sqletch/internal/config"
	"github.com/moznion/go-sqletch/internal/devdb"
	"github.com/moznion/go-sqletch/internal/diagnostics"
	"github.com/moznion/go-sqletch/internal/dialect"
	"github.com/moznion/go-sqletch/internal/policy"
	"github.com/moznion/go-sqletch/internal/shape"
	"github.com/moznion/go-sqletch/internal/template"
)

// Policy weaving is checked here against its MEANING, not its text.
//
// Every silent tenant leak the audits found (#118–#124 and friends) was
// a hand-written lexical scanner in internal/policy misreading a query —
// an OR it did not see, a keyword column it took for a clause keyword, a
// join it attached the conjunct to — and Enforce, which shares those
// scanners, agreed with the mistake. A structural oracle built from the
// same reading inherits the same blind spots, so this harness uses an
// independent one: a real engine. Two tenants' rows carry a marker in
// `secret` ('T1' / 'T2'); every generated query projects each designated
// occurrence's `secret`; the woven query runs with tid = 1, and a 'T2'
// in any projected marker is a leak. DML is checked the same way
// against tenant 2's rows, inside a rolled-back transaction.
//
// Scoping too much is a finding as well (the own-row check): on data
// holding only tenant 1, the woven query must return the rows the
// unwoven one returns. See ownRowsKept for why this is exact.
//
// The query passes through the pipeline's own scan sequence
// (scanChecks: lexical rules, Weave, R1) and the policy enforcement pass,
// exactly as generate would; a query the pipeline refuses (loudly) is not
// a finding. Every runtime shape is executed, not just the maximal one.

// leakEngine is the oracle: a database holding leakSchema/leakData.
type leakEngine interface {
	// query runs a statement and returns its rows, NULL as nullCell.
	query(sql string, args []any) (cols []string, rows [][]string, err error)
	exec(sql string, args []any) error
}

const nullCell = "\x00NULL"

// leakDialect describes what the generator may emit on one dialect.
type leakDialect struct {
	name      string
	paramType string   // the policy parameter's @param type
	quirkCols []string // keyword-named columns legal bare on this dialect
	// opCols are orders columns spelled like an operator that are legal
	// bare on this dialect: an ON ending in one hides the clause keyword
	// after it from a scan that expects the operator's operand.
	opCols    []string
	rightJoin bool
	fullJoin  bool
	// mysqlOps enables MySQL-only operand prefixes (BINARY, INTERVAL) —
	// the audit-18 operand-position class — and MySQL's other boolean
	// operators looser than AND (XOR, `||`; security F2/F3).
	mysqlOps bool
	// updateFrom / deleteUsing / multiTableDML select the dialect's
	// joined-DML spellings.
	updateFrom    bool
	deleteUsing   bool
	multiTableDML bool
	// orReplace enables SQLite's REPLACE conflict algorithm (INSERT OR
	// REPLACE, UPDATE OR REPLACE): it deletes whichever row collides on
	// the PRIMARY KEY, another tenant's included (F17).
	orReplace bool
	// stackedOn: join qualifications nest (`a JOIN b JOIN c ON p ON q`),
	// so a join may be a right operand without parentheses.
	stackedOn bool
	// crossOn: CROSS JOIN accepts an ON. onless lists the join kinds that
	// may have no qualification at all.
	crossOn bool
	onless  []string
	// rlsRole names a database role under which the engine itself
	// scopes orders to tenant 1 (PostgreSQL row-level security), set up
	// by the engine constructor. With it, judgeCase also compares every
	// woven statement with the unwoven one run under that role (rlsDiff).
	rlsRole string
	// tableSuffix renames orders/acc (orders_<suffix>, …) where a
	// fuzz worker process cannot get a schema of its own (MySQL test
	// users cannot CREATE DATABASE).
	tableSuffix string
}

var leakTableRe = regexp.MustCompile(`\b(orders|acc)\b`)

// rename applies d.tableSuffix to every table name in s; column names
// like acc_id are untouched (`_` is a word character).
func (d leakDialect) rename(s string) string {
	if d.tableSuffix == "" {
		return s
	}
	return leakTableRe.ReplaceAllString(s, "${1}_"+d.tableSuffix)
}

// wordCols are the keyword-named columns of orders.
func (d leakDialect) wordCols() []string { return slices.Concat(d.quirkCols, d.opCols) }

// leakSchema returns the DDL for d, quoting the keyword-named columns.
func leakSchema(d leakDialect, quote func(string) string) []string {
	var extra strings.Builder
	for _, c := range d.wordCols() {
		fmt.Fprintf(&extra, ", %s INTEGER", quote(c))
	}
	return []string{
		d.rename("CREATE TABLE acc (id INTEGER PRIMARY KEY, k INTEGER, g INTEGER)"),
		d.rename("CREATE TABLE orders (id INTEGER PRIMARY KEY, tenant_id INTEGER NOT NULL, acc_id INTEGER, k INTEGER, v INTEGER, secret VARCHAR(8) NOT NULL" + extra.String() + ")"),
	}
}

// leakData seeds both tenants symmetrically, so a predicate that
// selects some tenant-1 row selects its tenant-2 twin — a leaked
// disjunct is observable rather than vacuously empty. NULLs are in
// every nullable column.
func leakData(d leakDialect, quote func(string) string) []string {
	out := []string{
		d.rename("INSERT INTO acc (id, k, g) VALUES (1, 0, 0), (2, 1, 1), (3, 1, NULL)"),
	}
	var qcols, qvals strings.Builder
	for _, c := range d.wordCols() {
		fmt.Fprintf(&qcols, ", %s", quote(c))
	}
	id := 1
	for _, tenant := range []int{1, 2} {
		for _, acc := range []string{"1", "2", "NULL"} {
			for _, k := range []string{"0", "1", "NULL"} {
				for _, v := range []string{"0", "1"} {
					qvals.Reset()
					for range d.wordCols() {
						fmt.Fprintf(&qvals, ", %d", id%2)
					}
					out = append(out, d.rename(fmt.Sprintf(
						"INSERT INTO orders (id, tenant_id, acc_id, k, v, secret%s) VALUES (%d, %d, %s, %s, %s, 'T%d'%s)",
						qcols.String(), id, tenant, acc, k, v, tenant, qvals.String())))
					id++
				}
			}
		}
	}
	return out
}

// leakGen decodes fuzz bytes into a query: every byte is a production
// choice, and an exhausted input reads as zeros, so ANY input yields a
// syntactically plausible template (random byte mutation on raw SQL
// text rarely gets past the scanner with any structure — measured: of a
// 30 s FuzzComposeConformance corpus, 3 % combined two constructs and
// none nested one inside another).
type leakGen struct {
	b []byte
	i int
	d leakDialect
	// crWhere / crTail put a `-- note<CR>` line comment directly before
	// the WHERE keyword / the ORDER BY-LIMIT tail (security audit
	// F11/F12: engines disagree on whether a lone CR ends the comment,
	// so either the predicate or the weave point is comment text to the
	// engine). Selected by raw[0] (0xF2 / 0xF4 / 0xF6 = both, low bit still picking
	// the policy variant) so every pre-existing seed decodes unchanged
	// and the liveness test sees them rarely.
	crWhere, crTail bool
	// nest wraps a SELECT in a nested core the weaver scopes on
	// PostgreSQL (design 14 §14): 1 = CTE body, 2 = FROM subquery,
	// 3 = LATERAL subquery, 4 = CTE body holding a UNION ALL. Selected
	// by raw[0] in 0xE2..0xE8 (low bit still picking the policy
	// variant), so every pre-existing seed decodes unchanged.
	nest int
	// sub emits a query whose designated reads sit in sublinks the
	// weaver scopes on PostgreSQL (design 14 §15): 1 = WHERE sublink
	// over a non-designated outer table, 2 = the same with a designated
	// outer read too, 3 = HAVING sublink, 4 = WHERE sublink inside a CTE
	// body. Selected by raw[0] in 0xEA..0xF1 (low bit still picking the
	// policy variant). Such a query is judged by the tenant-2 influence
	// oracle as well as by markers.
	sub int
	// tree makes from() emit a random join tree (joinTree) instead of its
	// fixed forms. Selected by raw[0] in 0xF8..0xFF (low bit still picking
	// the policy variant): 0xF8 = plain SELECT, 0xFA = nested core, 0xFC =
	// sublink, 0xFE = set operation; for 0xFA and 0xFC the next byte
	// selects nest or sub. Every such query is judged by the influence
	// oracle too, and carries no LIMIT.
	tree, setOp bool
	// forms records the join forms joinTree emitted, for the liveness test.
	forms map[string]bool
	// lists picks the column alias lists on the FROM items and on the
	// nested core's name (policy_leak_columnlist_test.go); nil for none.
	lists []byte
}

// newLeakGen decodes raw: raw[0] picks the policy variant and the
// lone-CR comment placement, the rest drives the productions.
func newLeakGen(raw []byte, d leakDialect) *leakGen {
	if raw[0]&0xFE == columnListSel && d.name == "postgres" {
		return newColumnListGen(raw, d)
	}
	sel := raw[0] & 0xFE
	nest := 0
	if sel >= 0xE2 && sel <= 0xE8 {
		nest = int(sel-0xE0) / 2
	}
	sub := 0
	if sel >= 0xEA && sel <= 0xF0 {
		sub = int(sel-0xE8) / 2
	}
	g := &leakGen{b: raw[1:], d: d, crWhere: sel == 0xF2 || sel == 0xF6, crTail: sel == 0xF4 || sel == 0xF6, nest: nest, sub: sub}
	if sel >= 0xF8 {
		g.tree = true
		switch sel {
		case 0xFA:
			g.nest = 1 + g.pick(4)
		case 0xFC:
			g.sub = 1 + g.pick(4)
		case 0xFE:
			g.setOp = true
		}
	}
	return g
}

// clauseLead is the separator before a clause keyword: a newline, or
// a line comment ended by a lone CR when on is set.
func clauseLead(on bool) string {
	if on {
		return "\n-- note\r"
	}
	return "\n"
}

func (g *leakGen) pick(n int) int {
	if g.i >= len(g.b) {
		return 0
	}
	v := int(g.b[g.i]) % n
	g.i++
	return v
}

// rel is one FROM item the expression generator may reference.
type rel struct {
	name       string // effective name (alias else table)
	designated bool   // an `orders` occurrence
}

var (
	ordersCols = []string{"id", "tenant_id", "acc_id", "k", "v"}
	accCols    = []string{"id", "k", "g"}
)

func (g *leakGen) col(r rel) string {
	if r.designated {
		cols := append(append([]string(nil), ordersCols...), g.d.quirkCols...)
		return cols[g.pick(len(cols))]
	}
	return accCols[g.pick(len(accCols))]
}

// ref is a column reference: qualified, or bare when the column is
// unique to orders (a bare quirk column is the audit-16 shape).
func (g *leakGen) ref(rels []rel) string {
	r := rels[g.pick(len(rels))]
	if r.designated && len(g.d.quirkCols) > 0 && g.pick(4) == 0 {
		return g.d.quirkCols[g.pick(len(g.d.quirkCols))]
	}
	return r.name + "." + g.col(r)
}

func (g *leakGen) atom(rels []rel) string {
	x := g.ref(rels)
	switch g.pick(16) {
	case 0:
		return x + " = 1"
	case 1:
		return x + " <> 0"
	case 2:
		return x + " IS NULL"
	case 3:
		return x + " IS NOT NULL"
	case 4:
		return x + " IN (0, 1)"
	case 5:
		return x + " BETWEEN 0 AND 1"
	case 6:
		if r, ok := firstDesignated(rels); ok && g.pick(2) == 1 {
			// F14: a hand-written scoping conjunct confined to ONE CASE
			// arm, BETWEEN two ANDs so a CASE-blind AND-split isolates it
			// as a segment. It must not be credited as a top-level
			// conjunct — the ELSE arm stays unscoped, so skipping the
			// splice leaks.
			return "CASE WHEN " + x + " = 1 THEN " + g.ref(rels) + " = 1 AND " + r.name + ".tenant_id = :tid AND " +
				g.ref(rels) + " = 1 ELSE " + g.ref(rels) + " = 1 END"
		}
		return "CASE WHEN " + x + " = 1 THEN 1 ELSE 0 END = 1"
	case 7:
		return "CASE " + x + " WHEN 0 THEN 1 END = 1"
	case 8:
		return "(" + x + " + 1) = 2"
	case 9:
		return x + " = " + g.ref(rels)
	case 10:
		return "EXISTS (SELECT 1 FROM acc AS x WHERE x.k = " + x + ")"
	case 11:
		return "1 = 1"
	case 12:
		if g.d.mysqlOps {
			return "BINARY " + x + " = 1"
		}
		return "CAST(" + x + " AS INTEGER) = 1"
	case 13:
		if g.d.mysqlOps {
			return "DATE '2020-01-01' + INTERVAL " + x + " DAY > DATE '2019-01-01'"
		}
		return "-" + x + " < 0"
	case 14:
		return "NOT " + x + " = 1"
	default:
		return x + " > 0"
	}
}

// orOp is a boolean operator binding at OR's level (looser than AND):
// OR everywhere, plus XOR and `||` (logical OR under MySQL's default
// sql_mode) on MySQL — an appended conjunct binds below any of them, so
// the weaver must wrap for each (security F2/F3).
func (g *leakGen) orOp() string {
	if g.d.mysqlOps {
		return []string{" OR ", " XOR ", " || "}[g.pick(3)]
	}
	return " OR "
}

// firstDesignated returns the first designated occurrence in rels.
func firstDesignated(rels []rel) (rel, bool) {
	for _, r := range rels {
		if r.designated {
			return r, true
		}
	}
	return rel{}, false
}

func (g *leakGen) expr(rels []rel, depth int) string {
	if depth >= 3 {
		return g.atom(rels)
	}
	switch g.pick(7) {
	case 0, 1:
		return g.expr(rels, depth+1) + " AND " + g.expr(rels, depth+1)
	case 2, 3:
		op := g.orOp()
		return g.expr(rels, depth+1) + op + g.expr(rels, depth+1)
	case 4:
		return "(" + g.expr(rels, depth+1) + ")"
	case 5:
		return "NOT (" + g.expr(rels, depth+1) + ")"
	default:
		return g.atom(rels)
	}
}

// joinNode is a subtree of a generated join tree.
type joinNode struct {
	sql    string
	rels   []rel
	joined bool // more than one relation
	// uniqK / uniqAll: column k / every column name the tables share
	// occurs once in the subtree, which USING (k) / NATURAL require.
	uniqK, uniqAll bool
}

// joinTree returns a random join tree of 2 to 4 relations, at least one
// and at most two of them designated: every join kind of the dialect,
// each with an ON, a USING, or no qualification where the dialect allows
// it, and nested joins with or without parentheses. Leaving out the
// parentheses of a right operand stacks the ONs, or re-associates the
// chain when the outer join takes no ON; what the text then means is for
// the parsers and the engine to say, never for this generator.
func (g *leakGen) joinTree() (string, []rel) {
	n := 2 + g.pick(3)
	if g.sub > 0 {
		n = 2 + g.pick(2) // evaluated once per outer row
	}
	g.forms = map[string]bool{}
	left, designated := n, 0
	var build func(n int) joinNode
	build = func(n int) joinNode {
		if n == 1 {
			left--
			if designated == 0 && left == 0 || designated < 2 && g.pick(2) == 1 {
				designated++
				r := rel{fmt.Sprintf("o%d", designated), true}
				return joinNode{sql: "orders AS " + r.name, rels: []rel{r}, uniqK: true, uniqAll: true}
			}
			r := rel{fmt.Sprintf("a%d", left), false}
			return joinNode{sql: "acc AS " + r.name, rels: []rel{r}, uniqK: true, uniqAll: true}
		}
		nl := 1 + g.pick(n-1)
		l := build(nl)
		r := build(n - nl)
		return g.join(l, r)
	}
	t := build(n)
	return t.sql, t.rels
}

func (g *leakGen) join(l, r joinNode) joinNode {
	kinds := []string{"JOIN", "LEFT JOIN", "CROSS JOIN", "NATURAL JOIN", "NATURAL LEFT JOIN"}
	if g.d.rightJoin {
		kinds = append(kinds, "RIGHT JOIN", "NATURAL RIGHT JOIN")
	}
	if g.d.fullJoin {
		kinds = append(kinds, "FULL JOIN", "NATURAL FULL JOIN")
	}
	kind := kinds[g.pick(len(kinds))]
	natural := strings.HasPrefix(kind, "NATURAL ")
	if natural && (!l.uniqAll || !r.uniqAll) {
		kind, natural = strings.TrimPrefix(kind, "NATURAL "), false
	}
	out := joinNode{rels: slices.Concat(l.rels, r.rels), joined: true, uniqK: natural, uniqAll: natural}
	var qual string
	switch {
	case natural:
	case kind == "CROSS JOIN":
		if g.d.crossOn && g.pick(3) == 2 {
			qual = " ON " + g.joinPred(l.rels, r.rels)
		}
	default:
		switch q := g.pick(5); {
		case q == 3 && l.uniqK && r.uniqK:
			qual, out.uniqK = " USING (k)", true
		case q == 4 && slices.Contains(g.d.onless, kind):
		default:
			qual = " ON " + g.joinPred(l.rels, r.rels)
		}
	}
	if !strings.HasSuffix(kind, "CROSS JOIN") && strings.Count(kind, " ") > 0 && kind != "NATURAL JOIN" && g.pick(3) == 2 {
		kind = strings.TrimSuffix(kind, "JOIN") + "OUTER JOIN"
	}
	ls, rs := l.sql, r.sql
	if l.joined && g.pick(4) == 3 {
		ls = "(" + ls + ")"
		g.forms["parentheses"] = true
	}
	if r.joined {
		if !g.d.stackedOn || g.pick(2) == 1 {
			rs = "(" + rs + ")"
			g.forms["parentheses"] = true
		} else if qual != "" {
			g.forms["stacked ON"] = true
		}
	}
	switch {
	case natural:
		g.forms["NATURAL"] = true
	case strings.HasPrefix(qual, " USING"):
		g.forms["USING"] = true
	case kind == "CROSS JOIN":
		g.forms["CROSS JOIN"] = true
	case qual == "":
		g.forms["no qualification"] = true
	}
	out.sql = ls + " " + kind + " " + rs + qual
	return out
}

// joinPred is an ON expression over the two operands' relations.
func (g *leakGen) joinPred(l, r []rel) string {
	key := func(rels []rel) string {
		x := rels[g.pick(len(rels))]
		if g.pick(3) == 2 {
			return x.name + ".k"
		}
		if x.designated {
			return x.name + ".acc_id"
		}
		return x.name + ".id"
	}
	s := key(l) + " = " + key(r)
	switch g.pick(4) {
	case 1:
		s += " AND " + g.expr(slices.Concat(l, r), 2)
	case 2:
		s += g.orOp() + g.expr(slices.Concat(l, r), 2)
	case 3:
		// Bare, so only where one orders occurrence is in scope.
		rels := slices.Concat(l, r)
		if n := len(slices.DeleteFunc(slices.Clone(rels), func(r rel) bool { return !r.designated })); n == 1 {
			s += " AND " + rels[g.pick(len(rels))].name + ".k = " + g.d.opCols[g.pick(len(g.d.opCols))]
			g.forms["operator-like column"] = true
		}
	}
	return s
}

// guardedJoin emits an optional guarded join after a join tree. The text
// after it may go on with the tree's last ON expression, which only the
// guard-off shape shows.
func (g *leakGen) guardedJoin(rels []rel) string {
	const join = "\n@if-present(f)\nLEFT JOIN acc AS gj ON gj.k = :f\n@endif"
	switch g.pick(8) {
	case 6:
		g.forms["guarded join"] = true
		return join
	case 7:
		g.forms["ON after a guarded join"] = true
		return join + "\n" + []string{"AND ", "OR "}[g.pick(2)] + g.expr(rels, 2)
	}
	return ""
}

// from returns a FROM clause and the relations it exposes.
func (g *leakGen) from() (string, []rel) {
	if g.tree {
		return g.joinTree()
	}
	o := rel{"o", true}
	a := rel{"a", false}
	on := func(rels []rel) string {
		base := "o.acc_id = a.id"
		switch g.pick(4) {
		case 1:
			return base + " AND " + g.expr(rels, 1)
		case 2:
			return base + g.orOp() + g.expr(rels, 1)
		}
		return base
	}
	both := []rel{o, a}
	switch g.pick(14) {
	case 0:
		return "orders AS o", []rel{o}
	case 1:
		return "orders", []rel{{"orders", true}}
	case 2:
		return "acc AS a JOIN orders AS o ON " + on(both), both
	case 3:
		return "acc AS a LEFT JOIN orders AS o ON " + on(both), both
	case 4:
		return "orders AS o LEFT JOIN acc AS a ON " + on(both), both
	case 5:
		return "acc AS a CROSS JOIN orders AS o", both
	case 6:
		return "orders AS o, acc AS a", both
	case 7:
		if g.d.rightJoin {
			return "orders AS o RIGHT JOIN acc AS a ON " + on(both), both
		}
		return "acc AS a, orders AS o", both
	case 8:
		o1, o2 := rel{"o1", true}, rel{"o2", true}
		return "orders AS o1 JOIN orders AS o2 ON o2.k = o1.k", []rel{o1, o2}
	case 9:
		b := rel{"b", false}
		return "acc AS a LEFT JOIN orders AS o ON " + on(both) + " LEFT JOIN acc AS b ON b.id = o.acc_id", []rel{o, a, b}
	case 10:
		if g.d.fullJoin {
			return "acc AS a FULL JOIN orders AS o ON " + on(both), both
		}
		return "orders AS o JOIN acc AS a ON " + on(both), both
	case 11:
		return "orders AS o JOIN acc AS a USING (k)", both
	case 12:
		// o is on the PRESERVED side of its own (inner) join and
		// null-extended by the enclosing LEFT JOIN: the inner ON is the
		// wrong place to scope it (audit-20 wrong-join class).
		b := rel{"b", false}
		return "acc AS a LEFT JOIN (orders AS o JOIN acc AS b ON b.id = o.acc_id) ON o.acc_id = a.id", []rel{o, a, b}
	default:
		return "acc AS a LEFT JOIN orders AS o ON o.acc_id = a.id CROSS JOIN acc AS c", []rel{o, a, {"c", false}}
	}
}

// projection lists the designated relations' markers and, for a join
// tree, every relation's id, so that rows differ whenever a relation is
// matched differently.
func (g *leakGen) projection(rels []rel) string {
	var parts []string
	n := 0
	for _, r := range rels {
		if r.designated {
			parts = append(parts, fmt.Sprintf("%s.secret AS s%d", r.name, n))
			n++
		}
	}
	if g.tree {
		for i, r := range rels {
			parts = append(parts, fmt.Sprintf("%s.id AS r%d", r.name, i))
		}
	}
	return strings.Join(parts, ", ")
}

// where emits an optional WHERE, an optional guarded conjunct (so the
// weave is checked against every guard shape), and an optional tail —
// clause keywords are where the scanners' terminator logic lives.
func (g *leakGen) where(rels []rel) string {
	var s strings.Builder
	hasWhere := false
	if g.pick(4) != 0 {
		s.WriteString(clauseLead(g.crWhere) + "WHERE " + g.expr(rels, 0))
		hasWhere = true
	}
	if g.pick(3) == 0 {
		if !hasWhere {
			s.WriteString(clauseLead(g.crWhere) + "WHERE TRUE")
		}
		s.WriteString("\n@if-present(f)\n  AND " + g.ref(rels) + " = :f\n@endif")
	}
	return s.String()
}

func (g *leakGen) tail(rels []rel) string {
	lead := clauseLead(g.crTail)
	if g.tree {
		return []string{"", lead + "ORDER BY " + g.ref(rels)}[g.pick(2)]
	}
	switch g.pick(5) {
	case 1:
		return lead + "ORDER BY " + g.ref(rels)
	case 2:
		return lead + "LIMIT 1000"
	case 3:
		return lead + "ORDER BY 1 LIMIT 1000 OFFSET 0"
	}
	return ""
}

// leakCase is one generated template plus how to judge it.
type leakCase struct {
	src string
	dml bool
	// influence: a leak also shows as tenant-2 rows changing the
	// tenant-1 answer (sublinks project no marker; in a join tree a
	// leaked row may only suppress or duplicate others).
	influence bool
	// keyCollision is set by judgeCase: an INSERT whose only mention of
	// orders is its target (see there).
	keyCollision bool
	// predicate replaces both spellings of leakPolicies.
	predicate string
}

func (g *leakGen) generate() leakCase {
	if g.lists != nil {
		return g.withColumnLists()
	}
	hdr := "-- name: Q :many\n-- @param f: " + g.d.paramType + "\n"
	if g.nest > 0 {
		return leakCase{src: hdr + g.nested() + "\n", influence: g.tree}
	}
	if g.sub > 0 {
		return leakCase{src: hdr + g.sublinked() + "\n", influence: true}
	}
	if g.setOp {
		op := []string{"\nUNION ALL\n", "\nUNION\n"}[g.pick(2)]
		return leakCase{src: hdr + g.treeBranch() + op + g.treeBranch() + "\n", influence: true}
	}
	if g.tree {
		fromSQL, rels := g.from()
		fromSQL += g.guardedJoin(rels)
		return leakCase{src: hdr + "SELECT " + g.projection(rels) + "\nFROM " + fromSQL + g.where(rels) + g.tail(rels) + "\n", influence: true}
	}
	switch g.pick(10) {
	case 7: // UPDATE
		var s string
		switch {
		case g.d.updateFrom && g.pick(2) == 0:
			rels := []rel{{"o", true}, {"a", false}}
			s = "UPDATE orders AS o SET v = 9 FROM acc AS a WHERE o.acc_id = a.id AND (" + g.expr(rels, 1) + ")"
		case g.d.multiTableDML && g.pick(2) == 0:
			rels := []rel{{"o", true}, {"a", false}}
			s = "UPDATE acc AS a JOIN orders AS o ON o.acc_id = a.id SET o.v = 9" + g.where(rels)
		case g.d.orReplace && g.pick(3) == 0:
			// Tenant 1 owns ids 1..18 and tenant 2 ids 19..36 (leakData):
			// shifting a tenant-1 id by 18, or inserting id 19, collides
			// with a tenant-2 row, which the REPLACE algorithm deletes
			// however the statement's WHERE is scoped (F17).
			rels := []rel{{"orders", true}}
			switch g.pick(3) {
			case 0:
				s = "UPDATE OR REPLACE orders SET id = id + 18" + g.where(rels)
			case 1:
				s = "INSERT OR REPLACE INTO orders (id, tenant_id, secret) VALUES (19, 1, 'T1')"
			default:
				s = "REPLACE INTO orders (id, tenant_id, secret) VALUES (19, 1, 'T1')"
			}
		default:
			rels := []rel{{"orders", true}}
			s = "UPDATE orders SET v = 9" + g.where(rels)
		}
		return leakCase{src: strings.Replace(hdr, ":many", ":exec", 1) + s + "\n", dml: true}
	case 8: // DELETE
		var s string
		switch {
		case g.d.deleteUsing && g.pick(2) == 0:
			rels := []rel{{"o", true}, {"a", false}}
			s = "DELETE FROM orders AS o USING acc AS a WHERE o.acc_id = a.id AND (" + g.expr(rels, 1) + ")"
		default:
			rels := []rel{{"orders", true}}
			s = "DELETE FROM orders" + g.where(rels)
		}
		return leakCase{src: strings.Replace(hdr, ":many", ":exec", 1) + s + "\n", dml: true}
	case 9: // set operation: every branch is a scoped read of its own
		var branches []string
		for range 1 + g.pick(2) + 1 {
			o := []rel{{"o", true}}
			b := "SELECT o.secret AS s0 FROM orders AS o"
			if g.pick(2) == 0 {
				b += " WHERE " + g.expr(o, 1)
			}
			branches = append(branches, b)
		}
		op := []string{"\nUNION ALL\n", "\nUNION\n"}[g.pick(2)]
		return leakCase{src: hdr + strings.Join(branches, op) + "\n"}
	default:
		fromSQL, rels := g.from()
		return leakCase{src: hdr + "SELECT " + g.projection(rels) + "\nFROM " + fromSQL + g.where(rels) + g.tail(rels) + "\n"}
	}
}

// treeBranch is one set-operation operand reading a join tree; it
// projects one marker, so that every branch has the same arity.
func (g *leakGen) treeBranch() string {
	fromSQL, rels := g.from()
	r, _ := firstDesignated(rels)
	s := "SELECT " + r.name + ".secret AS s0 FROM " + fromSQL
	if g.pick(2) == 1 {
		s += " WHERE " + g.expr(rels, 1)
	}
	return s
}

// nested emits a SELECT whose designated reads all sit in a nested core
// (design 14 §14). The inner query carries no construct — constructs
// are top-level only (R1) — so its WHERE is a plain expression; the
// outer query adds an optional tail.
func (g *leakGen) nested() string {
	inner := func() string {
		fromSQL, rels := g.from()
		s := "SELECT " + g.projection(rels) + "\nFROM " + fromSQL
		if g.pick(4) != 0 {
			s += "\nWHERE " + g.expr(rels, 0)
		}
		return s
	}
	var s string
	switch g.nest {
	case 1:
		s = "WITH w AS (\n" + inner() + "\n)\nSELECT * FROM w"
	case 2:
		s = "SELECT * FROM (\n" + inner() + "\n) AS w"
	case 3:
		s = "SELECT w.* FROM acc AS x CROSS JOIN LATERAL (\n" + inner() + "\n) AS w"
	default:
		// Both branches project the same column list (s0 only), since
		// UNION needs matching arity.
		branch := func() string {
			if g.tree {
				return g.treeBranch()
			}
			o := []rel{{"o", true}}
			b := "SELECT o.secret AS s0 FROM orders AS o"
			if g.pick(2) == 0 {
				b += " WHERE " + g.expr(o, 1)
			}
			return b
		}
		s = "WITH w AS (\n" + branch() + "\nUNION ALL\n" + branch() + "\n)\nSELECT * FROM w"
	}
	switch g.pick(3) {
	case 1:
		s += "\nORDER BY 1"
	case 2:
		if !g.tree {
			s += "\nLIMIT 1000"
		}
	}
	return s
}

// sublinked emits a SELECT whose designated reads sit in sublinks of a
// WHERE or HAVING (design 14 §15): IN, NOT IN, EXISTS and NOT EXISTS
// (correlated to the outer acc row), op ANY, op ALL, a scalar
// aggregate, and a sublink inside a sublink. Every sublink body is a
// generated FROM (joins, null-extended sides) with an optional
// generated WHERE, so the inner weave meets the same shapes as a
// top-level one.
func (g *leakGen) sublinked() string {
	// body is one sublink body; corr names the outer relation it is
	// correlated to ("" for none), and notNull filters the projected
	// column's NULLs (a NULL makes NOT IN / ALL vacuously UNKNOWN).
	body := func(corr string, proj func(r rel) string, notNull bool) string {
		fromSQL, rels := g.from()
		r, _ := firstDesignated(rels)
		p := proj(r)
		s := "SELECT " + p + " FROM " + fromSQL
		var conds []string
		if corr != "" {
			conds = append(conds, r.name+".acc_id = "+corr+".id")
		}
		if notNull {
			conds = append(conds, p+" IS NOT NULL")
		}
		if g.pick(3) == 2 {
			conds = append(conds, "("+g.expr(rels, 1)+")")
		}
		if len(conds) > 0 {
			s += " WHERE " + strings.Join(conds, " AND ")
		}
		return s
	}
	col := func(r rel) string { return r.name + "." + []string{"k", "acc_id", "v"}[g.pick(3)] }
	one := func(rel) string { return "1" }
	agg := func(r rel) string {
		return []string{"count(*)", "max(" + r.name + ".k)", "count(" + r.name + ".acc_id)"}[g.pick(3)]
	}
	pred := func() string {
		switch g.pick(8) {
		case 0:
			return "x.id IN (" + body("", col, false) + ")"
		case 1:
			return "x.id NOT IN (" + body("", col, g.pick(2) == 0) + ")"
		case 2:
			return "EXISTS (" + body("x", one, false) + ")"
		case 3:
			return "NOT EXISTS (" + body("x", one, false) + ")"
		case 4:
			return "x.id = ANY (" + body("", col, false) + ")"
		case 5:
			return "x.id >= ALL (" + body("", col, g.pick(2) == 0) + ")"
		case 6:
			return "x.id <= (" + body("x", agg, false) + ")"
		default:
			return "x.id IN (SELECT y.id FROM acc AS y WHERE EXISTS (" + body("y", one, false) + "))"
		}
	}
	where := func() string {
		s := pred()
		switch g.pick(3) {
		case 1:
			s += " AND " + pred()
		case 2:
			s = "x.g IS NULL" + g.orOp() + s
		}
		return s
	}
	switch g.sub {
	case 1:
		s := "SELECT x.id AS r FROM acc AS x\nWHERE " + where()
		if g.pick(2) == 1 {
			s += "\n@if-present(f)\n  AND x.k = :f\n@endif"
		}
		return s
	case 2:
		return "SELECT p.secret AS s0, x.id AS r FROM acc AS x JOIN orders AS p ON p.acc_id = x.id\nWHERE " + where()
	case 3:
		h := "max(x.id) IN (" + body("", col, false) + ")"
		if g.pick(2) == 1 {
			h = "count(*) + (" + body("", agg, false) + ") > 20"
		}
		return "SELECT x.k AS r, count(*) AS c FROM acc AS x GROUP BY x.k\nHAVING " + h
	default:
		return "WITH w AS (\nSELECT x.id AS r FROM acc AS x WHERE " + where() + "\n)\nSELECT * FROM w"
	}
}

// tenant2Perturbations rewrite tenant 2's rows. A query woven for
// tenant 1 must answer the same under each. leakData is symmetric, so
// tenant 2 holds no value tenant 1 lacks: removing tenant 2 moves
// counts, and moving its rows to values tenant 1 never holds (acc 3,
// k/v 2) moves IN / EXISTS / ANY / ALL membership.
var tenant2Perturbations = []string{
	"DELETE FROM orders WHERE tenant_id = 2",
	"UPDATE orders SET acc_id = 3, k = 2, v = 2 WHERE tenant_id = 2",
}

// canonRows spells rows as a multiset: equal strings mean equal rows in
// any order.
func canonRows(rows [][]string) string {
	ss := make([]string, len(rows))
	for i, r := range rows {
		ss[i] = strings.Join(r, "\x01")
	}
	slices.Sort(ss)
	return strings.Join(ss, "\x02")
}

// perturbed runs f on the data as changed by the statement pert, inside
// a rolled-back transaction.
func perturbed(t *testing.T, eng leakEngine, pert string, f func()) {
	t.Helper()
	if err := eng.exec("BEGIN", nil); err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := eng.exec("ROLLBACK", nil); err != nil {
			t.Fatal(err)
		}
	}()
	if err := eng.exec(pert, nil); err != nil {
		t.Fatal(err)
	}
	f()
}

// tenant2Influence reports the first perturbation of tenant 2's rows
// that changes the answer of sql (rows compared as a multiset), each
// run inside a rolled-back transaction; "" when none does.
func tenant2Influence(t *testing.T, d leakDialect, eng leakEngine, sql string, args []any) (string, error) {
	t.Helper()
	_, base, err := eng.query(sql, args)
	if err != nil {
		return "", err
	}
	for _, pert := range tenant2Perturbations {
		pert = d.rename(pert)
		var rows [][]string
		var qerr error
		perturbed(t, eng, pert, func() { _, rows, qerr = eng.query(sql, args) })
		if qerr != nil {
			return "", qerr
		}
		if canonRows(rows) != canonRows(base) {
			return pert, nil
		}
	}
	return "", nil
}

// leakPolicies returns the tenant policy in one of two spellings: the
// second carries a top-level OR, so an unparenthesized splice of the
// PREDICATE (audit-11) is as observable as an unwrapped query clause.
func leakPolicies(d leakDialect, variant int) []policy.Policy {
	pred := "{}.tenant_id = :tid"
	if variant%2 == 1 {
		pred = "{}.tenant_id = :tid OR {}.tenant_id = -1"
	}
	return []policy.Policy{{Name: "tenant", Tables: []string{d.rename("orders")}, Predicate: pred,
		ParamName: "tid", ParamType: d.paramType}}
}

// leakArgs binds every placeholder: tid = 1 (tenant 1 is the caller),
// f = 1.
func leakArgs(seq []string) []any {
	out := make([]any, len(seq))
	for i := range seq {
		out[i] = int64(1)
	}
	return out
}

// distinctArgs binds tid = 1 and every other parameter to 2. leakArgs
// gives all of them the same value, so a rendering whose placeholders
// and bind order disagree would still run as intended; here the policy
// parameter then carries a value the caller chose (2: the other tenant).
func distinctArgs(seq []string) []any {
	out := make([]any, len(seq))
	for i, name := range seq {
		out[i] = int64(2)
		if name == "tid" {
			out[i] = int64(1)
		}
	}
	return out
}

// bindOrderLeak runs the woven rendering with distinctArgs and reports a
// tenant-2 marker in its rows, or tenant 2's rows changing its answer;
// "" when neither. A rendering with no other parameter has nothing to
// swap.
func bindOrderLeak(t *testing.T, d leakDialect, eng leakEngine, woven ast.Rendering) string {
	t.Helper()
	if !slices.ContainsFunc(woven.ParamsSeq, func(n string) bool { return n != "tid" }) {
		return ""
	}
	args := distinctArgs(woven.ParamsSeq)
	cols, rows, err := eng.query(woven.SQL, args)
	if err != nil {
		return "" // a value the statement rejects (LIMIT, a type): nothing ran
	}
	for _, row := range rows {
		for i, c := range cols {
			if strings.HasPrefix(c, "s") && row[i] == "T2" {
				return "TENANT LEAK: a caller-chosen parameter value reached the policy predicate (column " + c + ")"
			}
		}
	}
	if pert, err := tenant2Influence(t, d, eng, woven.SQL, args); err == nil && pert != "" {
		return fmt.Sprintf("TENANT LEAK: with distinct parameter values, tenant 2's rows change tid=1's answer (after %q)", pert)
	}
	return ""
}

const tenant2Rows = "SELECT id, v FROM orders WHERE tenant_id = 2 ORDER BY id"

// leakLimit is the generator's only LIMIT.
const leakLimit = 1000

// ownOnly are the data states with no other tenant's row: tenant 1
// alone, and no row at all (a tenant without data, which is the only
// state where an outer join without an ON null-extends).
var ownOnly = []string{tenant2Perturbations[0], "DELETE FROM orders"}

// ownRowsKept is the over-restriction half of the property: in each
// ownOnly state (inside a rolled-back transaction), the woven query must
// return what the unwoven one returns, as a multiset. The policy
// predicate is then TRUE for every row of the designated table under
// both leakPolicies spellings (tenant_id is NOT NULL and 1), so scoping
// each read changes no read, and any difference comes from a conjunct
// that also judged null-extended rows. That holds for aggregates, set
// operations, anti-joins and sublinks alike, since each computes over
// the same rows. The one exception is a LIMIT that cuts: without a total
// order the engine may keep different rows for the two plans, so only
// the number of rows is compared then. (The policy variants would need
// another argument if a predicate could be FALSE or NULL on a tenant-1
// row.) It returns "" when the rows agree.
func ownRowsKept(t *testing.T, d leakDialect, eng leakEngine, plain, woven ast.Rendering) string {
	t.Helper()
	var finding string
	for _, state := range ownOnly {
		perturbed(t, eng, d.rename(state), func() {
			_, want, err := eng.query(plain.SQL, leakArgs(plain.ParamsSeq))
			if err != nil {
				finding = fmt.Sprintf("the unwoven query fails after %q: %v", state, err)
				return
			}
			_, got, err := eng.query(woven.SQL, leakArgs(woven.ParamsSeq))
			if err != nil {
				finding = fmt.Sprintf("the woven query fails after %q: %v", state, err)
				return
			}
			cut := len(want) == leakLimit && strings.Contains(plain.SQL, "LIMIT")
			if len(got) != len(want) || !cut && canonRows(got) != canonRows(want) {
				finding = fmt.Sprintf("OWN ROWS CHANGED: with no other tenant's row present (after %q) the woven query returns %d rows, the unwoven one %d", state, len(got), len(want))
			}
		})
		if finding != "" {
			break
		}
	}
	return finding
}

// checkNoLeak is the property. It returns true when the input was
// usable (the pipeline accepted it and the unwoven query runs).
func checkNoLeak(t *testing.T, d leakDialect, eng leakEngine, raw []byte) bool {
	t.Helper()
	usable, finding := judgeLeak(t, d, eng, raw)
	if finding != "" {
		t.Fatal(finding)
	}
	return usable
}

// judgeLeak is checkNoLeak returning the violation instead of failing.
func judgeLeak(t *testing.T, d leakDialect, eng leakEngine, raw []byte) (usable bool, finding string) {
	t.Helper()
	if len(raw) == 0 {
		return false, ""
	}
	return judgeCase(t, d, eng, newLeakGen(raw, d).generate(), int(raw[0]))
}

// judgeCase checks the property on one template under one spelling of
// the policy (leakPolicies).
func judgeCase(t *testing.T, d leakDialect, eng leakEngine, lc leakCase, variant int) (usable bool, finding string) {
	t.Helper()
	requireFixture(t, d, eng, "(before the case)")
	defer requireFixture(t, d, eng, lc.src)
	return judgeCaseShapes(t, d, eng, lc, variant)
}

func judgeCaseShapes(t *testing.T, d leakDialect, eng leakEngine, lc leakCase, variant int) (usable bool, finding string) {
	t.Helper()
	lc.src = d.rename(lc.src)
	pols := leakPolicies(d, variant)
	if lc.predicate != "" {
		pols[0].Predicate = lc.predicate
	}
	drv := driverFor(config.Config{Dialect: d.name})

	f, diags := template.NewScanner(drv.profile).ScanFile("q.sql", []byte(lc.src))
	if diagnostics.HasErrors(diags) || len(f.Queries) != 1 {
		return false, ""
	}
	q := f.Queries[0]
	wres, rs, diags, err := scanChecks(drv, pols, q, 0, false)
	if err != nil || diagnostics.HasErrors(diags) || len(rs) == 0 {
		return false, "" // refused loudly (incl. SQLETCH125): not a leak
	}
	tree, err := drv.frontend.Parse(rs[0].SQL)
	if err != nil {
		return usable, fmt.Sprintf("woven maximal rendering does not parse: %v\n%s", err, rs[0].SQL)
	}
	if ed := policy.Enforce(drv.profile, drv.frontend, pols, wres.Query, tree, rs[0]); diagnostics.HasErrors(ed) {
		// Weave accepted and woven it, enforcement disagrees: one of
		// the two misreads the query.
		return usable, fmt.Sprintf("Weave/Enforce disagree on\n%s\nwoven:\n%s\nenforce: %+v", lc.src, rs[0].SQL, ed)
	}

	// Whether the statement can modify rows is read from the statement,
	// not from whether it returns rows: `DELETE … RETURNING` and a
	// data-modifying CTE return rows and modify. Such a statement never
	// runs outside a rolled-back transaction.
	mutates := lc.dml || tree.Kind() != dialect.StmtSelect || len(tree.NestedDML()) > 0
	// An INSERT that names orders only as its target reads no row of it,
	// but a key of the new row can collide with a row of another tenant
	// (the primary key spans tenants), and DO NOTHING / IGNORE then
	// decide by that row. No row filter can scope this, and no policy
	// kind governs a plain INSERT target (design 14 §D6), so the
	// influence of tenant 2's rows is not judged for this form. That
	// tenant 2's rows stay untouched still is.
	ordersRefs := 0
	for _, tr := range tree.DeepTables() {
		if strings.EqualFold(tr.Name, d.rename("orders")) {
			ordersRefs++
		}
	}
	lc.keyCollision = tree.Kind() == dialect.StmtInsert && ordersRefs == 1

	keys, _ := shape.Enumerate(wres.Query, 64)
	for _, k := range keys {
		plain, err1 := ast.RenderShape(drv.profile, q, k.Guards, k.Selection(), k.OrderSelection(), k.InSelection())
		woven, err2 := ast.RenderShape(drv.profile, wres.Query, k.Guards, k.Selection(), k.OrderSelection(), k.InSelection())
		if err1 != nil || err2 != nil {
			continue
		}
		if mutates {
			ok, finding := checkMutatingShape(t, d, eng, lc, plain, woven)
			if finding != "" {
				return usable, finding
			}
			usable = usable || ok
			// A key collision behaves alike with and without the
			// filter only by accident of the data; see keyCollision.
			if ok && d.rlsRole != "" && !lc.keyCollision {
				if f := rlsDiff(t, d, eng, plain, woven, !lc.dml); f != "" {
					return usable, fmt.Sprintf("%s\ntemplate:\n%s\nwoven shape %s:\n%s", f, lc.src, k, woven.SQL)
				}
			}
			continue
		}
		if _, _, err := eng.query(plain.SQL, leakArgs(plain.ParamsSeq)); err != nil {
			continue // the generator wrote something this engine rejects
		}
		usable = true
		cols, rows, err := eng.query(woven.SQL, leakArgs(woven.ParamsSeq))
		if err != nil {
			return usable, fmt.Sprintf("unwoven query runs but the woven one fails: %v\ntemplate:\n%s\nwoven:\n%s", err, lc.src, woven.SQL)
		}
		for _, row := range rows {
			for i, c := range cols {
				if strings.HasPrefix(c, "s") && row[i] == "T2" {
					return usable, fmt.Sprintf("TENANT LEAK: tid=1 read a tenant-2 row (column %s)\ntemplate:\n%s\nwoven shape %s:\n%s",
						c, lc.src, k, woven.SQL)
				}
			}
		}
		if f := bindOrderLeak(t, d, eng, woven); f != "" {
			return usable, fmt.Sprintf("%s\ntemplate:\n%s\nwoven shape %s:\n%s", f, lc.src, k, woven.SQL)
		}
		if d.rlsRole != "" {
			if f := rlsDiff(t, d, eng, plain, woven, true); f != "" {
				return usable, fmt.Sprintf("%s\ntemplate:\n%s\nwoven shape %s:\n%s", f, lc.src, k, woven.SQL)
			}
		}
		if f := ownRowsKept(t, d, eng, plain, woven); f != "" {
			return usable, fmt.Sprintf("%s\ntemplate:\n%s\nwoven shape %s:\n%s", f, lc.src, k, woven.SQL)
		}
		if lc.influence {
			pert, err := tenant2Influence(t, d, eng, woven.SQL, leakArgs(woven.ParamsSeq))
			if err != nil {
				return usable, fmt.Sprintf("woven query fails under a tenant-2 perturbation: %v\ntemplate:\n%s\nwoven:\n%s", err, lc.src, woven.SQL)
			}
			if pert != "" {
				return usable, fmt.Sprintf("TENANT LEAK: tenant 2's rows change tid=1's answer (after %q)\ntemplate:\n%s\nwoven shape %s:\n%s",
					pert, lc.src, k, woven.SQL)
			}
		}
	}
	return usable, ""
}

// ownState reads what a statement run for tenant 1 may change or
// depend on: every row of orders that is not tenant 2's, and acc.
var ownState = []string{
	"SELECT id, tenant_id, acc_id, k, v FROM orders WHERE tenant_id <> 2 ORDER BY id",
	"SELECT id, k, g FROM acc ORDER BY id",
}

// leakObs is what one execution of a statement shows: the rows it
// returns, and the data it leaves behind (own: ownState; t2: tenant2Rows).
type leakObs struct {
	cols    []string
	rows    [][]string
	own, t2 string
}

// observe runs r on the data as changed by state, inside a rolled-back
// transaction of its own, so that no execution sees another's effects
// and the fixture stays as it was. rows says whether r returns rows.
func observe(t *testing.T, d leakDialect, eng leakEngine, state string, r ast.Rendering, args []any, rows bool) (leakObs, error) {
	t.Helper()
	var o leakObs
	var err error
	perturbed(t, eng, d.rename(state), func() {
		if rows {
			o.cols, o.rows, err = eng.query(r.SQL, args)
		} else {
			err = eng.exec(r.SQL, args)
		}
		if err != nil {
			return
		}
		for _, probe := range ownState {
			var got [][]string
			if _, got, err = eng.query(d.rename(probe), nil); err != nil {
				return
			}
			o.own += fmt.Sprint(got) + "\n"
		}
		var got [][]string
		if _, got, err = eng.query(d.rename(tenant2Rows), nil); err == nil {
			o.t2 = fmt.Sprint(got)
		}
	})
	return o, err
}

// observeRLS is observe for the unwoven statement under d.rlsRole: the
// engine applies the tenant filter to every read and write of orders,
// wherever the statement mentions it. The probes run as the session
// user again, so they see every row.
func observeRLS(t *testing.T, d leakDialect, eng leakEngine, state string, r ast.Rendering, args []any, rows bool) (leakObs, error) {
	t.Helper()
	var o leakObs
	var err error
	perturbed(t, eng, d.rename(state), func() {
		if err = eng.exec("SET LOCAL ROLE "+d.rlsRole, nil); err != nil {
			t.Fatal(err)
		}
		if rows {
			o.cols, o.rows, err = eng.query(r.SQL, args)
		} else {
			err = eng.exec(r.SQL, args)
		}
		if err != nil {
			return
		}
		if err = eng.exec("RESET ROLE", nil); err != nil {
			return
		}
		for _, probe := range ownState {
			var got [][]string
			if _, got, err = eng.query(d.rename(probe), nil); err != nil {
				return
			}
			o.own += fmt.Sprint(got) + "\n"
		}
		var got [][]string
		if _, got, err = eng.query(d.rename(tenant2Rows), nil); err == nil {
			o.t2 = fmt.Sprint(got)
		}
	})
	return o, err
}

// rlsDiff is the property stated against the engine's own row filter
// (design 14 §15.2: weaving scopes each read site, as row-level
// security does). The unwoven statement under d.rlsRole is what tenant
// 1 should get and change; the woven statement, run without that role
// on the same data with tenant 2 present, must return the same rows and
// leave the same data behind. One comparison covers a leak (a row too
// many), an over-restriction (a row too few) and a write that reaches
// another row, for any statement the pipeline accepts, with an oracle
// that shares nothing with the weaver. A LIMIT that cuts compares row
// counts only (see ownRowsKept). It returns "" when they agree, or when
// the unwoven statement does not run under the role.
func rlsDiff(t *testing.T, d leakDialect, eng leakEngine, plain, woven ast.Rendering, rows bool) string {
	t.Helper()
	want, err := observeRLS(t, d, eng, asIs, plain, leakArgs(plain.ParamsSeq), rows)
	if err != nil {
		rlsSkipped.Add(1)
		return ""
	}
	rlsCompared.Add(1)
	if len(want.rows) > 0 {
		rlsWithRows.Add(1)
	}
	got, err := observe(t, d, eng, asIs, woven, leakArgs(woven.ParamsSeq), rows)
	if err != nil {
		return fmt.Sprintf("RLS MISMATCH: the unwoven statement runs under row-level security but the woven one fails: %v", err)
	}
	cut := len(want.rows) == leakLimit && strings.Contains(plain.SQL, "LIMIT")
	if len(got.rows) != len(want.rows) || !cut && canonRows(got.rows) != canonRows(want.rows) {
		return fmt.Sprintf("RLS MISMATCH: the woven statement returns %d rows, the unwoven one under row-level security %d", len(got.rows), len(want.rows))
	}
	if got.own != want.own || got.t2 != want.t2 {
		return "RLS MISMATCH: the woven statement leaves other data behind than the unwoven one under row-level security"
	}
	return ""
}

// How often rlsDiff compared, compared a non-empty result, and could
// not run the unwoven statement under the role: a comparison that never
// happens, or only on empty results, proves nothing.
var rlsCompared, rlsWithRows, rlsSkipped atomic.Int64

// t2Marker names a result column that carries a tenant-2 marker.
func t2Marker(o leakObs) string {
	for _, row := range o.rows {
		for i, c := range o.cols {
			if strings.HasPrefix(c, "s") && row[i] == "T2" {
				return c
			}
		}
	}
	return ""
}

// asIs is the state "the fixture, unchanged".
const asIs = "DELETE FROM orders WHERE 1 = 0"

// checkMutatingShape judges a statement that can modify rows, whether
// or not it also returns rows (RETURNING, a data-modifying CTE). Every
// execution runs in its own rolled-back transaction (observe). The
// woven statement must
//
//   - return no tenant-2 marker and leave tenant 2's rows untouched,
//     also with distinct parameter values (bind order);
//   - return the same rows and leave the same own rows and acc behind
//     whatever tenant 2's rows are (tenant2Perturbations);
//   - with no other tenant's row present (ownOnly), return and leave
//     behind what the unwoven statement does (ownRowsKept's argument; a
//     generated UPDATE sets constants, so which matching source row it
//     uses cannot matter).
func checkMutatingShape(t *testing.T, d leakDialect, eng leakEngine, lc leakCase, plain, woven ast.Rendering) (usable bool, finding string) {
	t.Helper()
	rows := !lc.dml
	report := func(format string, a ...any) (bool, string) {
		return true, fmt.Sprintf(format, a...) + fmt.Sprintf("\ntemplate:\n%s\nwoven:\n%s", lc.src, woven.SQL)
	}
	if _, err := observe(t, d, eng, asIs, plain, leakArgs(plain.ParamsSeq), rows); err != nil {
		return false, "" // the generator wrote something this engine rejects
	}
	_, got, err := eng.query(d.rename(tenant2Rows), nil)
	if err != nil {
		t.Fatal(err)
	}
	before := fmt.Sprint(got)
	base, err := observe(t, d, eng, asIs, woven, leakArgs(woven.ParamsSeq), rows)
	if err != nil {
		return report("unwoven statement runs but the woven one fails: %v", err)
	}
	if c := t2Marker(base); c != "" {
		return report("TENANT LEAK: tid=1 read a tenant-2 row (column %s)", c)
	}
	if base.t2 != before {
		return report("TENANT LEAK: tid=1 modified tenant-2 rows")
	}
	if f := mutatingBindOrderLeak(t, d, eng, woven, before, rows); f != "" {
		return report("%s", f)
	}
	for _, pert := range tenant2Perturbations {
		if lc.keyCollision {
			break
		}
		o, err := observe(t, d, eng, pert, woven, leakArgs(woven.ParamsSeq), rows)
		if err != nil {
			return report("woven statement fails under a tenant-2 perturbation (%q): %v", pert, err)
		}
		if o.own != base.own {
			return report("TENANT LEAK: tenant 2's rows change what tid=1's statement leaves in its own rows or in acc (after %q)", pert)
		}
		if rows && lc.influence && canonRows(o.rows) != canonRows(base.rows) {
			return report("TENANT LEAK: tenant 2's rows change the rows tid=1's statement returns (after %q)", pert)
		}
	}
	for _, state := range ownOnly {
		p, err1 := observe(t, d, eng, state, plain, leakArgs(plain.ParamsSeq), rows)
		w, err2 := observe(t, d, eng, state, woven, leakArgs(woven.ParamsSeq), rows)
		if err1 != nil && err2 != nil {
			continue // both refuse this state: the same behavior
		}
		if err1 != nil || err2 != nil {
			return report("OWN ROWS CHANGED: with no other tenant's row present (after %q) only one of the two statements fails (unwoven: %v, woven: %v)", state, err1, err2)
		}
		if p.own != w.own || p.t2 != w.t2 {
			return report("OWN ROWS CHANGED: with no other tenant's row present (after %q) the woven statement leaves other rows than the unwoven one", state)
		}
		cut := len(p.rows) == leakLimit && strings.Contains(plain.SQL, "LIMIT")
		if len(p.rows) != len(w.rows) || !cut && canonRows(p.rows) != canonRows(w.rows) {
			return report("OWN ROWS CHANGED: with no other tenant's row present (after %q) the woven statement returns %d rows, the unwoven one %d", state, len(w.rows), len(p.rows))
		}
	}
	return true, ""
}

// mutatingBindOrderLeak is bindOrderLeak for a statement that can
// modify rows: run with distinctArgs, it must leave tenant 2's rows
// (before) as they are and return no tenant-2 marker.
func mutatingBindOrderLeak(t *testing.T, d leakDialect, eng leakEngine, woven ast.Rendering, before string, rows bool) string {
	t.Helper()
	if !slices.ContainsFunc(woven.ParamsSeq, func(n string) bool { return n != "tid" }) {
		return ""
	}
	o, err := observe(t, d, eng, asIs, woven, distinctArgs(woven.ParamsSeq), rows)
	if err != nil {
		return "" // a value the statement rejects: nothing ran
	}
	if o.t2 != before {
		return "TENANT LEAK: a caller-chosen parameter value reached the policy predicate and tenant-2 rows were modified"
	}
	if c := t2Marker(o); c != "" {
		return "TENANT LEAK: a caller-chosen parameter value reached the policy predicate (column " + c + ")"
	}
	return ""
}

// fixtureProbes read the whole fixture.
var fixtureProbes = []string{"SELECT * FROM orders ORDER BY id", "SELECT * FROM acc ORDER BY id"}

func fixtureState(t *testing.T, d leakDialect, eng leakEngine) string {
	t.Helper()
	var b strings.Builder
	for _, probe := range fixtureProbes {
		_, rows, err := eng.query(d.rename(probe), nil)
		if err != nil {
			t.Fatal(err)
		}
		fmt.Fprintln(&b, rows)
	}
	return b.String()
}

// fixtures holds each engine's fixture as it was before its first case.
var fixtures sync.Map // leakEngine -> string

// requireFixture fails the test when the fixture is not what it was
// before the engine's first case. Every later case would be judged on
// other data — on none at all after an unscoped DELETE — and pass for
// that reason alone. It is independent of how a case is classified:
// whatever ran outside a rolled-back transaction shows here.
func requireFixture(t *testing.T, d leakDialect, eng leakEngine, src string) {
	t.Helper()
	now := fixtureState(t, d, eng)
	if was, loaded := fixtures.LoadOrStore(eng, now); loaded && was.(string) != now {
		t.Fatalf("the fixture changed: a statement with side effects ran outside a rolled-back transaction\ncase:\n%s", src)
	}
}

// ---- SQLite: in process, so this target runs in the plain suite and CI.

var sqliteLeakDialect = leakDialect{
	name:       "sqlite",
	paramType:  "integer",
	quirkCols:  []string{"offset", "window", "fetch", "end"},
	opCols:     []string{"mod", "match", "some"},
	updateFrom: true,
	orReplace:  true,
	crossOn:    true,
	onless:     []string{"JOIN", "LEFT JOIN"},
}

type sqliteLeakEngine struct{ conn *sqlite3.Conn }

func (e sqliteLeakEngine) query(sql string, args []any) ([]string, [][]string, error) {
	stmt, tail, err := e.conn.Prepare(sql)
	if err != nil {
		return nil, nil, err
	}
	defer func() { _ = stmt.Close() }()
	if strings.TrimSpace(tail) != "" {
		return nil, nil, fmt.Errorf("trailing SQL %q", tail)
	}
	for i, a := range args {
		if err := stmt.BindInt64(i+1, a.(int64)); err != nil {
			return nil, nil, err
		}
	}
	cols := make([]string, stmt.ColumnCount())
	for i := range cols {
		cols[i] = stmt.ColumnName(i)
	}
	var rows [][]string
	for stmt.Step() {
		row := make([]string, len(cols))
		for i := range cols {
			if stmt.ColumnType(i) == sqlite3.NULL {
				row[i] = nullCell
			} else {
				row[i] = stmt.ColumnText(i)
			}
		}
		rows = append(rows, row)
	}
	return cols, rows, stmt.Err()
}

func (e sqliteLeakEngine) exec(sql string, args []any) error {
	_, _, err := e.query(sql, args)
	return err
}

func newSQLiteLeakEngine(tb testing.TB) leakEngine {
	tb.Helper()
	q := func(s string) string { return `"` + s + `"` }
	d := sqliteLeakDialect
	conn, cleanup, err := devdb.AcquireSQLite(context.Background(), devdb.Config{
		SchemaSQL: []string{strings.Join(leakSchema(d, q), ";\n") + ";"},
	})
	if err != nil {
		tb.Fatal(err)
	}
	tb.Cleanup(cleanup)
	for _, s := range leakData(d, q) {
		if err := conn.Exec(s); err != nil {
			tb.Fatal(err)
		}
	}
	return sqliteLeakEngine{conn}
}

// leakSeeds are the audit regressions in generator form plus one seed
// per statement family; the fuzzer mutates from here.
func leakSeeds() [][]byte {
	return [][]byte{
		{0},
		{1, 0, 3, 0, 1, 2},          // OR predicate variant, alias o, WHERE with OR
		{0, 0, 3, 2, 3, 0, 0, 0, 0}, // LEFT JOIN nullable side, ON OR
		{0, 0, 2, 2},                // inner join, ON OR
		{0, 0, 5, 1, 2},             // CROSS JOIN
		{0, 0, 8, 1, 2},             // self join, two occurrences
		{0, 0, 9, 1},                // join chain through the nullable side
		{0, 7, 0, 1},                // UPDATE
		{0, 8, 0, 1},                // DELETE
		{0, 9, 1, 0, 0},             // set operation
		{0, 0, 0, 1, 2, 0, 0, 3},    // bare quirk column before OR
		{0, 0, 12, 1},               // nested join: null-extended from outside
		{0, 7, 1, 0, 0, 0, 1},       // SQLite UPDATE OR REPLACE, woven WHERE only (F17)
		{0, 7, 1, 0, 1},             // SQLite INSERT OR REPLACE (F17)
		{0, 7, 1, 0, 2},             // SQLite REPLACE INTO (F17)
		// F11/F12: `-- note<CR>` before WHERE (expression / anchor with a
		// guarded conjunct) and before the ORDER BY / LIMIT tail.
		{0xF2, 0, 0, 1, 2, 0, 0},
		{0xF2, 0, 0, 0, 0},
		{0xF4, 0, 0, 0, 1, 1},
		{0xF4, 0, 0, 0, 1, 2},
		{0xF6, 0, 0, 1, 6, 0, 1, 0, 0, 1, 1, 0, 1, 0},
		// F14: `WHERE CASE WHEN o.k = 1 THEN o.v = 1 AND o.tenant_id = :tid
		// AND o.v = 1 ELSE o.v = 1 END` — a scoping conjunct confined to
		// one CASE arm.
		{0, 0, 0, 1, 6, 0, 1, 3, 6, 1, 0, 1, 4, 0, 1, 4, 0, 1, 4, 1},
	}
}

// nestedLeakSeeds are nested-core shapes (design 14 §14): a CTE body,
// a FROM subquery, a LATERAL subquery, and a CTE body holding a UNION
// ALL, over a plain read, a LEFT JOIN null-extended side, a self join,
// and the OR predicate variant. Only PostgreSQL weaves them; elsewhere
// they are refused (SQLETCH125), which is not a finding.
func nestedLeakSeeds() [][]byte {
	return [][]byte{
		{0xE2, 0, 0, 0}, // CTE body, plain read, no WHERE
		{0xE3, 3, 0, 1, 2, 6, 0, 0, 11, 6, 0, 0, 0}, // CTE body, LEFT JOIN null-extended side, WHERE 1 = 1 OR o.id = 1; OR predicate
		{0xE4, 8, 0, 0},    // FROM subquery, self join (two occurrences)
		{0xE5, 9, 0, 0, 0}, // FROM subquery, join chain through the nullable side; OR predicate
		{0xE6, 0, 0, 0},    // LATERAL subquery, plain read
		{0xE6, 3, 0, 0, 0}, // LATERAL subquery, LEFT JOIN null-extended side
		{0xE8, 1, 1, 0},    // CTE body holding a UNION ALL
		{0xE9, 1, 1, 2},    // CTE body holding a UNION ALL, LIMIT; OR predicate
	}
}

// sublinkLeakSeeds are sublink shapes (design 14 §15), one per sublink
// kind and position. Only PostgreSQL weaves them; elsewhere they are
// refused (SQLETCH125), which is not a finding.
func sublinkLeakSeeds() [][]byte {
	return [][]byte{
		{0xEA, 0, 0, 0, 0, 0, 1}, // IN over a plain read; guarded outer conjunct
		{0xEA, 1, 0, 0, 0, 0},    // NOT IN, NULLs filtered
		{0xEA, 2, 0, 0, 0},       // correlated EXISTS
		{0xEB, 3, 3, 0, 0, 0},    // correlated NOT EXISTS over a LEFT JOIN null-extended side; OR predicate
		{0xEA, 4, 0, 0, 0, 0},    // = ANY
		{0xEA, 5, 0, 0, 0, 0},    // >= ALL, NULLs filtered
		{0xEA, 6, 0, 0, 0, 0},    // scalar aggregate, correlated
		{0xEA, 7, 0, 0, 0},       // sublink inside a sublink
		{0xEA, 0, 8, 0, 0, 2},    // IN over a self join, OR around the sublink
		{0xEC, 2, 0, 0, 0},       // designated outer read plus a correlated EXISTS
		{0xEE, 0, 1, 0, 0},       // HAVING IN
		{0xEE, 0, 0, 0, 1},       // HAVING scalar aggregate
		{0xF0, 1, 0, 0, 0, 0},    // NOT IN inside a CTE body
	}
}

// joinTreeSeed is one join-tree input (leakGen.tree) and what it decodes
// to: the FROM clause per dialect it is meant for.
type joinTreeSeed struct {
	raw     []byte
	from    map[string]string // by dialect name
	refused bool              // the weaver must refuse it
}

// joinTreeSeeds: the ON placements a scan that ignores CROSS JOIN,
// stacked ONs, NATURAL and ON-less joins gets wrong, then neutral trees
// for the fuzzer to mutate, one per selector.
func joinTreeSeeds() []joinTreeSeed {
	return []joinTreeSeed{
		{ // leaks tenant 2
			raw:     []byte{0xF8, 1, 0, 0, 0, 1, 0, 2, 7, 0, 0, 0, 0, 0, 0, 0, 0, 0, 1, 0},
			from:    map[string]string{"postgres": "acc AS a2 FULL JOIN orders AS o1 CROSS JOIN acc AS a0 ON a2.id = o1.acc_id"},
			refused: true,
		},
		{ // leaks tenant 2
			raw: []byte{0xF8, 1, 0, 0, 0, 0, 1, 0, 0, 0, 0, 0, 0, 0, 5, 0, 0, 0, 0, 0, 0, 0, 0, 0, 1, 0},
			from: map[string]string{
				"postgres": "acc AS a2 RIGHT JOIN acc AS a1 LEFT JOIN orders AS o1 ON a1.id = o1.acc_id ON a2.id = a1.id",
				"mysql":    "acc AS a2 RIGHT JOIN acc AS a1 LEFT JOIN orders AS o1 ON a1.id = o1.acc_id ON a2.id = a1.id",
			},
		},
		{ // loses own rows
			raw: []byte{0xF8, 1, 0, 0, 0, 0, 1, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 1, 0},
			from: map[string]string{
				"postgres": "acc AS a2 JOIN acc AS a1 LEFT JOIN orders AS o1 ON a1.id = o1.acc_id ON a2.id = a1.id",
				"mysql":    "acc AS a2 JOIN acc AS a1 LEFT JOIN orders AS o1 ON a1.id = o1.acc_id ON a2.id = a1.id",
			},
		},
		{ // loses own rows
			raw: []byte{0xF8, 1, 1, 0, 0, 1, 4, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 1, 0},
			from: map[string]string{
				"sqlite":   "acc AS a2 NATURAL LEFT JOIN orders AS o1 JOIN acc AS a0 ON a2.id = a0.id",
				"postgres": "acc AS a2 NATURAL LEFT JOIN orders AS o1 JOIN acc AS a0 ON a2.id = a0.id",
				"mysql":    "acc AS a2 NATURAL LEFT JOIN orders AS o1 JOIN acc AS a0 ON a2.id = a0.id",
			},
			refused: true,
		},
		{ // loses own rows
			raw:     []byte{0xF8, 1, 1, 0, 0, 1, 8, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 1, 0},
			from:    map[string]string{"postgres": "acc AS a2 NATURAL FULL JOIN orders AS o1 JOIN acc AS a0 ON a2.id = a0.id"},
			refused: true,
		},
		{ // loses own rows when the tenant has none in orders
			raw:     []byte{0xF8, 1, 1, 0, 0, 1, 1, 4, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 1, 0},
			from:    map[string]string{"sqlite": "acc AS a2 LEFT JOIN orders AS o1 JOIN acc AS a0 ON a2.id = a0.id"},
			refused: true,
		},
		{ // leaks tenant 2: TiDB exchanges the locations of o1 and o2
			raw:     []byte{0xF8, 2, 2, 0, 0, 0, 1, 1, 5, 0, 0, 0, 0, 0, 0, 0, 2, 0, 1, 5, 0, 2, 0, 0, 0, 0, 0, 0, 0, 1, 0},
			from:    map[string]string{"mysql": "acc AS a3 CROSS JOIN (orders AS o1 RIGHT JOIN orders AS o2 ON o1.acc_id = o2.acc_id) RIGHT JOIN acc AS a0 ON o2.acc_id = a0.id"},
			refused: true,
		},
		{raw: []byte{0xF8, 0, 0, 0, 1}},
		{raw: []byte{0xF9, 2, 1, 0, 1, 0, 1, 0, 0, 1}},
		{raw: []byte{0xFA, 0, 0, 0, 0, 1}},
		{raw: []byte{0xFC, 0, 0, 0, 0, 0, 1}},
		{raw: []byte{0xFE, 0, 0, 0, 0, 1}},
	}
}

// joinTreeRaw is joinTreeSeeds as fuzz inputs.
func joinTreeRaw() [][]byte {
	var out [][]byte
	for _, s := range joinTreeSeeds() {
		out = append(out, s.raw)
	}
	return out
}

// checkJoinTreeSeeds pins that each seed still decodes to the shape it
// is named for, and that the weaver refuses it or weaves it correctly.
func checkJoinTreeSeeds(t *testing.T, d leakDialect, eng leakEngine) {
	t.Helper()
	for i, s := range joinTreeSeeds() {
		want, ok := s.from[d.name]
		if !ok {
			continue
		}
		src := newLeakGen(s.raw, d).generate().src
		if !strings.Contains(src, "\nFROM "+want+"\n") {
			t.Errorf("seed %d no longer decodes to %q:\n%s", i, want, src)
			continue
		}
		if usable := checkNoLeak(t, d, eng, s.raw); usable == s.refused {
			t.Errorf("seed %d: usable = %v, want %v:\n%s", i, usable, !s.refused, src)
		}
	}
}

var (
	wovenWhereRe = regexp.MustCompile(`WHERE (\(o\d\.tenant_id = [^)]*\)( AND )?)+`)
	wovenOnRe    = regexp.MustCompile(` AND \(o\d\.tenant_id = `)
)

// checkJoinTreesLive fails when random join trees drift out of what the
// pipeline accepts and the engine runs, or stop reaching a join form or
// the ON weave.
func checkJoinTreesLive(t *testing.T, d leakDialect, eng leakEngine, forms ...string) {
	t.Helper()
	const n = 1500
	rng := rand.New(rand.NewPCG(1, 2))
	drv := driverFor(config.Config{Dialect: d.name})
	usable, onWoven, seen := 0, 0, map[string]int{}
	for range n {
		raw := make([]byte, 40)
		for i := range raw {
			raw[i] = byte(rng.Uint32())
		}
		raw[0] = 0xF8 | raw[0]&1
		if !checkNoLeak(t, d, eng, raw) {
			continue
		}
		usable++
		g := newLeakGen(raw, d)
		src := d.rename(g.generate().src)
		for f := range g.forms {
			seen[f]++
		}
		fl, _ := template.NewScanner(drv.profile).ScanFile("q.sql", []byte(src))
		_, rs, _, err := scanChecks(drv, leakPolicies(d, int(raw[0])), fl.Queries[0], 0, false)
		if err != nil {
			t.Fatal(err)
		}
		if wovenOnRe.MatchString(wovenWhereRe.ReplaceAllString(rs[0].SQL, "")) {
			onWoven++
		}
	}
	if usable < n/5 {
		t.Errorf("only %d/%d join trees were usable on %s", usable, n, d.name)
	}
	if onWoven < n/30 {
		t.Errorf("only %d/%d join trees were woven into an ON on %s", onWoven, n, d.name)
	}
	for _, f := range forms {
		if seen[f] < n/100 {
			t.Errorf("only %d/%d usable join trees contain %s on %s", seen[f], n, f, d.name)
		}
	}
	t.Logf("%s: usable %d/%d, ON-woven %d, forms %v", d.name, usable, n, onWoven, seen)
}

func TestPolicyWeaveNoLeak_JoinTreesAreLive(t *testing.T) {
	eng := newSQLiteLeakEngine(t)
	checkJoinTreeSeeds(t, sqliteLeakDialect, eng)
	checkJoinTreesLive(t, sqliteLeakDialect, eng, "NATURAL", "USING", "CROSS JOIN", "parentheses", "no qualification",
		"operator-like column", "guarded join")
}

// TestPolicyWeaveNoLeak_OwnRowsCheckIsLive pins the over-restriction
// oracle itself: a conjunct moved from the LEFT JOIN's ON to WHERE drops
// null-extended rows, and one in the right place drops none.
func TestPolicyWeaveNoLeak_OwnRowsCheckIsLive(t *testing.T) {
	eng := newSQLiteLeakEngine(t)
	r := func(sql string) ast.Rendering { return ast.Rendering{SQL: sql} }
	plain := r("SELECT o.secret AS s0 FROM acc AS a LEFT JOIN orders AS o ON o.acc_id = a.id")
	if f := ownRowsKept(t, sqliteLeakDialect, eng, plain, r(plain.SQL+" AND o.tenant_id = 1")); f != "" {
		t.Errorf("a correct weave is reported: %s", f)
	}
	if f := ownRowsKept(t, sqliteLeakDialect, eng, plain, r(plain.SQL+" WHERE o.tenant_id = 1")); f == "" {
		t.Error("a WHERE conjunct that drops null-extended rows is not reported")
	}
}

// onEndCase is a query whose designated ON ends where a scan can miss it.
// <C> is the right place for the conjunct and <W> the wrong one, where
// it leaks tenant 2 (checked, so that the case cannot go dead).
type onEndCase struct {
	name     string
	dialects []string
	src      string
	refused  bool
	dml      bool
}

var onEndCases = []onEndCase{
	{
		name: "mod before ORDER BY", dialects: []string{"sqlite"},
		src: "SELECT o.secret AS s0 FROM acc AS a LEFT JOIN orders AS o ON o.k = mod<C> ORDER BY a.id<W>",
	},
	{
		name: "mod before ORDER BY", dialects: []string{"postgres"},
		src: "SELECT o.secret AS s0 FROM acc AS a LEFT JOIN orders AS o ON o.k = mod<C> ORDER BY a.id > 1<W>",
	},
	{
		name: "some before ORDER BY", dialects: []string{"mysql"},
		src: "SELECT o.secret AS s0 FROM acc AS a LEFT JOIN orders AS o ON o.k = some<C> ORDER BY a.id<W>",
	},
	{
		name: "match before GROUP BY", dialects: []string{"sqlite"},
		src: "SELECT count(o.id) AS c FROM acc AS a LEFT JOIN orders AS o ON o.k = match<C> GROUP BY a.id<W>",
	},
	{
		name: "interval before GROUP BY", dialects: []string{"postgres"},
		src: "SELECT count(o.id) AS c FROM acc AS a LEFT JOIN orders AS o ON o.k = interval<C> GROUP BY a.id > 1<W>, o.tenant_id",
	},
	{
		name: "some before SET", dialects: []string{"mysql"}, dml: true,
		src: "UPDATE acc AS a LEFT JOIN orders AS o ON o.acc_id = a.id AND o.v = some<C> SET a.k = 9<W>, a.g = 1",
	},
	{
		name: "OR after a guarded join", dialects: []string{"sqlite", "postgres", "mysql"}, refused: true,
		src: "SELECT o.secret AS s0 FROM acc AS a LEFT JOIN orders AS o ON a.id = o.acc_id<W>\n@if-present(f)\nLEFT JOIN acc AS p ON p.k = :f\n@endif\nOR o.v = 0 WHERE a.id > 0",
	},
	{
		name: "AND, OR after a guarded join", dialects: []string{"sqlite", "postgres", "mysql"}, refused: true,
		src: "SELECT o.secret AS s0 FROM acc AS a LEFT JOIN orders AS o ON a.id = o.acc_id<W>\n@if-present(f)\nLEFT JOIN acc AS p ON p.k = :f\n@endif\nAND o.v = 0 OR 1 = 1",
	},
	{
		// Unwoven the conjunct is there already, for a scan that splits
		// at BETWEEN's AND.
		name: "BETWEEN's AND in WHERE", dialects: []string{"sqlite", "mysql"},
		src: "SELECT o.secret AS s0 FROM orders AS o WHERE 1 BETWEEN 1 AND o.tenant_id = :tid",
	},
	{
		name: "BETWEEN's AND in ON", dialects: []string{"sqlite", "mysql"},
		src: "SELECT o.secret AS s0 FROM acc AS a LEFT JOIN orders AS o ON a.id = o.acc_id AND 1 BETWEEN 1 AND o.tenant_id = :tid<C>",
	},
}

// checkOnEndCases runs onEndCases on one engine.
func checkOnEndCases(t *testing.T, d leakDialect, eng leakEngine) {
	t.Helper()
	drv := driverFor(config.Config{Dialect: d.name})
	for _, tc := range onEndCases {
		if !slices.Contains(tc.dialects, d.name) {
			continue
		}
		t.Run(d.name+"/"+tc.name, func(t *testing.T) {
			hdr := "-- name: Q :many\n-- @param tid: " + d.paramType + "\n-- @param f: " + d.paramType + "\n"
			fill := func(wrong string) string {
				return d.rename(strings.NewReplacer("<C>", "", "<W>", wrong).Replace(tc.src))
			}
			// The wrong placement leaks in the guard-off shape.
			fl, diags := template.NewScanner(drv.profile).ScanFile("q.sql", []byte(hdr+fill(" AND (o.tenant_id = 1)")+"\n"))
			if tc.refused {
				// The scanner refuses text after a guarded join's end
				// marker itself (SQLETCH008). The shape is still rendered
				// and run to show what that text would do.
				diags = slices.DeleteFunc(diags, func(d diagnostics.Diagnostic) bool {
					return d.Code == diagnostics.CodeConjunctNeedsAnd
				})
			}
			if diagnostics.HasErrors(diags) {
				t.Fatalf("scan: %+v", diags)
			}
			r, err := ast.RenderShape(drv.profile, fl.Queries[0], 0, nil, nil, nil)
			if err != nil {
				t.Fatal(err)
			}
			args := leakArgs(r.ParamsSeq)
			if tc.dml {
				var rows [][]string
				perturbed(t, eng, r.SQL, func() { _, rows, err = eng.query(d.rename("SELECT DISTINCT k FROM acc"), nil) })
				if err != nil || len(rows) == 1 && rows[0][0] == "9" {
					t.Fatalf("counterexample is dead: k = %v, %v", rows, err)
				}
			} else if pert, err := tenant2Influence(t, d, eng, r.SQL, args); err != nil || pert == "" {
				t.Fatalf("counterexample is dead: tenant 2 does not influence it (%v)\n%s", err, r.SQL)
			}

			lc := leakCase{src: hdr + fill("") + "\n", dml: tc.dml, influence: true}
			for variant := range 2 {
				usable, finding := judgeCase(t, d, eng, lc, variant)
				if finding != "" {
					t.Error(finding)
				}
				if usable == tc.refused {
					t.Errorf("usable = %v, want %v", usable, !tc.refused)
				}
			}
			if !tc.dml {
				return
			}
			// Also pin where the conjunct lands: this statement writes acc.
			fl, _ = template.NewScanner(drv.profile).ScanFile("q.sql", []byte(lc.src))
			_, rs, _, err := scanChecks(drv, leakPolicies(d, 0), fl.Queries[0], 0, false)
			if err != nil {
				t.Fatal(err)
			}
			if want := " AND (o.tenant_id = ?) SET a.k = 9, a.g = 1"; !strings.HasSuffix(strings.TrimSpace(rs[0].SQL), want) {
				t.Errorf("want the conjunct before SET:\n%s", rs[0].SQL)
			}
		})
	}
}

// checkReservedClauseWords pins dialect.ReservedClauseKeywords against
// the engine: a word is reserved iff it cannot be read as a bare column.
func checkReservedClauseWords(t *testing.T, d leakDialect, eng leakEngine) {
	t.Helper()
	// Lower case: PostgreSQL folds the unquoted spelling to it.
	q := func(s string) string { return `"` + s + `"` }
	if d.name == "mysql" {
		q = func(s string) string { return "`" + s + "`" }
	}
	profile := driverFor(config.Config{Dialect: d.name}).profile
	for _, w := range []string{"GROUP", "HAVING", "ORDER", "LIMIT", "OFFSET", "FETCH", "FOR", "RETURNING",
		"WINDOW", "UNION", "INTERSECT", "EXCEPT", "SET"} {
		if d.name == "mysql" && w == "INTERSECT" {
			continue // reserved since 8.0.31 only, so the profile says no
		}
		_, _, err := eng.query("SELECT 1 FROM (SELECT 1 AS "+q(strings.ToLower(w))+") AS t WHERE 1 = "+w, nil)
		if reserved := dialect.ClauseKeywordIsReserved(profile, w); reserved != (err != nil) {
			t.Errorf("%s: %s reserved = %v, but the engine says %v", d.name, w, reserved, err)
		}
	}
}

func TestPolicyWeave_OnEnd_Counterexample_SQLite(t *testing.T) {
	eng := newSQLiteLeakEngine(t)
	checkOnEndCases(t, sqliteLeakDialect, eng)
	checkReservedClauseWords(t, sqliteLeakDialect, eng)
}

var mysqlLeakDialect = leakDialect{
	name:          "mysql",
	paramType:     "bigint",
	quirkCols:     []string{"offset", "returning", "end"},
	opCols:        []string{"any", "some", "escape"},
	rightJoin:     true,
	mysqlOps:      true,
	multiTableDML: true,
	stackedOn:     true,
	crossOn:       true,
	onless:        []string{"JOIN"},
}

// mysqlLeakSeeds are MySQL-only regressions: the boolean operators
// looser than AND besides OR (security F2/F3). Each leaked before the
// fix — the weaver appended the scoping conjunct unwrapped, so
// `(tenant) AND l XOR r` read tenant 2's rows wherever r held.
func mysqlLeakSeeds() [][]byte {
	return [][]byte{
		{0, 0, 0, 1, 2, 1, 6, 0, 1, 4, 0, 6, 0, 1, 3, 0, 1}, // WHERE o.v = 1 XOR o.k = 1
		{0, 0, 0, 1, 2, 2, 6, 0, 1, 4, 0, 6, 0, 1, 3, 0, 1}, // WHERE o.v = 1 || o.k = 1
		{0, 0, 3, 2, 1, 6, 0, 1, 3, 0, 0, 1, 0},             // LEFT JOIN nullable side, ON base XOR o.k = 1
		{0, 0, 3, 2, 2, 6, 0, 1, 3, 0, 0, 1, 0},             // LEFT JOIN nullable side, ON base || o.k = 1
	}
}

// TestMySQLLeakSeedsCarryLooseOps pins that the MySQL-only seeds still
// decode to what they are named for — a generator change that shifts the
// byte mapping would otherwise silently turn the F2/F3 regressions into
// ordinary cases. (They are executed by FuzzPolicyWeaveNoLeak_MySQL.)
func TestMySQLLeakSeedsCarryLooseOps(t *testing.T) {
	want := []string{"\nWHERE ", "\nWHERE ", "LEFT JOIN orders AS o ON ", "LEFT JOIN orders AS o ON "}
	op := []string{"o.v = 1 XOR o.k = 1", "o.v = 1 || o.k = 1", "o.acc_id = a.id XOR o.k = 1", "o.acc_id = a.id || o.k = 1"}
	for i, raw := range mysqlLeakSeeds() {
		g := &leakGen{b: raw[1:], d: mysqlLeakDialect}
		src := g.generate().src
		if !strings.Contains(src, want[i]) || !strings.Contains(src, op[i]) {
			t.Errorf("seed %d no longer decodes to a %q-in-%q case:\n%s", i, op[i], want[i], src)
		}
	}
}

// FuzzPolicyWeaveNoLeak_SQLite: see the file comment.
func FuzzPolicyWeaveNoLeak_SQLite(f *testing.F) {
	for _, s := range slices.Concat(leakSeeds(), joinTreeRaw()) {
		f.Add(s)
	}
	eng := newSQLiteLeakEngine(f)
	f.Fuzz(func(t *testing.T, raw []byte) {
		checkNoLeak(t, sqliteLeakDialect, eng, raw)
	})
}

// TestPolicyWeaveNoLeak_CaseArmSeed pins that the F14 seed still decodes
// to the CASE-arm shape (a generator edit must not silently retarget it)
// and that the property holds on it.
func TestPolicyWeaveNoLeak_CaseArmSeed(t *testing.T) {
	seeds := leakSeeds()
	raw := seeds[len(seeds)-1]
	g := &leakGen{b: raw[1:], d: sqliteLeakDialect}
	lc := g.generate()
	const want = "WHERE CASE WHEN o.k = 1 THEN o.v = 1 AND o.tenant_id = :tid AND o.v = 1 ELSE o.v = 1 END"
	if !strings.Contains(lc.src, want) {
		t.Fatalf("F14 seed drifted; got:\n%s", lc.src)
	}
	if !checkNoLeak(t, sqliteLeakDialect, newSQLiteLeakEngine(t), raw) {
		t.Fatalf("F14 seed is not usable (refused or unrunnable):\n%s", lc.src)
	}
}

// TestPolicyWeaveNoLeak_GeneratorIsLive guards the harness against
// going vacuous: a generator whose output the pipeline mostly refuses,
// or whose unwoven queries never READ tenant 2, would pass forever.
func TestPolicyWeaveNoLeak_GeneratorIsLive(t *testing.T) {
	eng := newSQLiteLeakEngine(t)
	d := sqliteLeakDialect
	usable, unscopedT2 := 0, 0
	const n = 600
	for i := range n {
		raw := []byte{byte(i), byte(i * 7), byte(i * 13), byte(i * 31), byte(i * 61), byte(i * 3), byte(i * 11), byte(i * 17)}
		if !checkNoLeak(t, d, eng, raw) {
			continue
		}
		usable++
		g := newLeakGen(raw, d)
		lc := g.generate()
		if lc.dml {
			continue
		}
		drv := driverFor(config.Config{Dialect: d.name})
		fl, _ := template.NewScanner(drv.profile).ScanFile("q.sql", []byte(lc.src))
		r, err := ast.Render(drv.profile, fl.Queries[0], nil)
		if err != nil {
			continue
		}
		cols, rows, err := eng.query(r.SQL, leakArgs(r.ParamsSeq))
		if err != nil {
			continue
		}
	scan:
		for _, row := range rows {
			for j, c := range cols {
				if strings.HasPrefix(c, "s") && row[j] == "T2" {
					unscopedT2++
					break scan
				}
			}
		}
	}
	if usable < n/2 {
		t.Errorf("only %d/%d generated cases were usable; the generator drifted from what the pipeline accepts", usable, n)
	}
	if unscopedT2 < n/4 {
		t.Errorf("only %d/%d unwoven queries read tenant 2 at all; the leak check is close to vacuous", unscopedT2, n)
	}
	t.Logf("usable %d/%d, unwoven reads tenant 2 in %d", usable, n, unscopedT2)
}

// TestPolicyWeaveNoLeak_BindOrderCheckIsLive pins that bindOrderLeak sees
// a rendering whose bind order disagrees with its placeholders: the
// same statement with the two parameter names exchanged.
func TestPolicyWeaveNoLeak_BindOrderCheckIsLive(t *testing.T) {
	d := sqliteLeakDialect
	eng := newSQLiteLeakEngine(t)
	for _, tc := range []struct{ name, sql string }{
		{"marker", "SELECT o.secret AS s0 FROM orders AS o WHERE (o.tenant_id = ?) AND o.id > ?"},
		{"influence", "SELECT count(*) AS n FROM orders AS o WHERE (o.tenant_id = ?) AND o.id > ?"},
	} {
		good := ast.Rendering{SQL: tc.sql, ParamsSeq: []string{"tid", "f"}}
		if f := bindOrderLeak(t, d, eng, good); f != "" {
			t.Errorf("%s: correct bind order reported: %s", tc.name, f)
		}
		swapped := ast.Rendering{SQL: tc.sql, ParamsSeq: []string{"f", "tid"}}
		if f := bindOrderLeak(t, d, eng, swapped); f == "" {
			t.Errorf("%s: exchanged bind order not reported", tc.name)
		}
	}

	_, rows, err := eng.query(tenant2Rows, nil)
	if err != nil {
		t.Fatal(err)
	}
	before := fmt.Sprint(rows)
	for _, tc := range []struct {
		sql  string
		rows bool
	}{
		{"UPDATE orders SET v = 9 WHERE (tenant_id = ?) AND id > ?", false},
		{"DELETE FROM orders WHERE (tenant_id = ?) AND id > ?", false},
		{"DELETE FROM orders WHERE (tenant_id = ?) AND id > ? RETURNING secret AS s0", true},
	} {
		if f := mutatingBindOrderLeak(t, d, eng, ast.Rendering{SQL: tc.sql, ParamsSeq: []string{"tid", "f"}}, before, tc.rows); f != "" {
			t.Errorf("%s: correct bind order reported: %s", tc.sql, f)
		}
		if f := mutatingBindOrderLeak(t, d, eng, ast.Rendering{SQL: tc.sql, ParamsSeq: []string{"f", "tid"}}, before, tc.rows); f == "" {
			t.Errorf("%s: exchanged bind order not reported", tc.sql)
		}
	}
	requireFixture(t, d, eng, "bind-order liveness")
}

// TestPolicyWeaveNoLeak_MutatingJudgeIsLive pins checkMutatingShape on
// hand-written "woven" statements: a scoped one passes, and each way an
// unscoped one can show (tenant 2's rows modified, a marker returned,
// tenant 2 deciding what is written to acc or what is returned, own
// rows lost) is reported. The statements return rows and modify, the
// combination a row-returning judge would run outside a transaction;
// the fixture must be intact afterwards.
func TestPolicyWeaveNoLeak_MutatingJudgeIsLive(t *testing.T) {
	d := sqliteLeakDialect
	eng := newSQLiteLeakEngine(t)
	requireFixture(t, d, eng, "(start)")
	r := func(sql string, params ...string) ast.Rendering { return ast.Rendering{SQL: sql, ParamsSeq: params} }
	for _, tc := range []struct {
		name         string
		dml          bool
		plain, woven ast.Rendering
		want         string // "" = no finding
	}{
		{"scoped DELETE RETURNING", false,
			r("DELETE FROM orders RETURNING id"), r("DELETE FROM orders WHERE (tenant_id = ?) RETURNING id", "tid"), ""},
		{"scoped UPDATE", true,
			r("UPDATE orders SET v = 9"), r("UPDATE orders SET v = 9 WHERE (tenant_id = ?)", "tid"), ""},
		{"unscoped DELETE RETURNING", false,
			r("DELETE FROM orders RETURNING id"), r("DELETE FROM orders RETURNING id"), "modified tenant-2 rows"},
		{"marker in RETURNING", false,
			r("UPDATE orders SET v = v RETURNING secret AS s0"), r("UPDATE orders SET v = v RETURNING secret AS s0"), "read a tenant-2 row"},
		{"tenant 2 decides what is written to acc", true,
			r("UPDATE acc SET k = (SELECT count(*) FROM orders)"), r("UPDATE acc SET k = (SELECT count(*) FROM orders)"), "its own rows or in acc"},
		{"tenant 2 decides what is returned", false,
			r("UPDATE acc SET k = 1 RETURNING (SELECT count(*) FROM orders) AS n"),
			r("UPDATE acc SET k = 1 RETURNING (SELECT count(*) FROM orders) AS n"), "the rows tid=1's statement returns"},
		{"own rows lost", false,
			r("DELETE FROM orders RETURNING id"), r("DELETE FROM orders WHERE (tenant_id = ?) AND 1 = 0 RETURNING id", "tid"), "OWN ROWS CHANGED"},
		{"woven fails", true,
			r("UPDATE orders SET v = 9"), r("UPDATE orders SET v = 9 WHERE (nope = ?)", "tid"), "the woven one fails"},
	} {
		lc := leakCase{src: tc.name, dml: tc.dml, influence: true}
		usable, f := checkMutatingShape(t, d, eng, lc, tc.plain, tc.woven)
		if !usable {
			t.Errorf("%s: not usable", tc.name)
		}
		if tc.want == "" && f != "" || tc.want != "" && !strings.Contains(f, tc.want) {
			t.Errorf("%s: finding %q, want one containing %q", tc.name, f, tc.want)
		}
		requireFixture(t, d, eng, tc.name)
	}
}

// TestPolicyWeaveNoLeak_FixtureGuardIsLive pins the two halves of the
// fixture guard: judgeCase sends a statement that returns rows AND
// modifies them to the transactional judge (the fixture survives an
// unscoped `DELETE … RETURNING` on an undesignated table), and a changed
// fixture is noticed.
func TestPolicyWeaveNoLeak_FixtureGuardIsLive(t *testing.T) {
	d := sqliteLeakDialect
	eng := newSQLiteLeakEngine(t)
	start := fixtureState(t, d, eng)
	for _, src := range []string{
		"-- name: Q :many\nDELETE FROM acc RETURNING id\n",
		"-- name: Q :many\nUPDATE acc SET k = 7 RETURNING id\n",
		"-- name: Q :many\nDELETE FROM orders RETURNING id\n",
	} {
		usable, f := judgeCase(t, d, eng, leakCase{src: src, influence: true}, 0)
		if !usable || f != "" {
			t.Errorf("%q: usable %v, finding %q", src, usable, f)
		}
		if now := fixtureState(t, d, eng); now != start {
			t.Fatalf("%q changed the fixture", src)
		}
	}
	if err := eng.exec("BEGIN", nil); err != nil {
		t.Fatal(err)
	}
	if err := eng.exec("DELETE FROM acc WHERE id = 1", nil); err != nil {
		t.Fatal(err)
	}
	changed := fixtureState(t, d, eng) != start
	if err := eng.exec("ROLLBACK", nil); err != nil {
		t.Fatal(err)
	}
	if !changed {
		t.Error("fixtureState does not see a deleted row")
	}
}
