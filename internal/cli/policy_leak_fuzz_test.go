package cli

import (
	"context"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"testing"

	sqlite3 "github.com/ncruces/go-sqlite3"

	"github.com/moznion/go-sqletch/internal/ast"
	"github.com/moznion/go-sqletch/internal/config"
	"github.com/moznion/go-sqletch/internal/devdb"
	"github.com/moznion/go-sqletch/internal/diagnostics"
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

// leakSchema returns the DDL for d, quoting the quirk columns.
func leakSchema(d leakDialect, quote func(string) string) []string {
	var extra strings.Builder
	for _, c := range d.quirkCols {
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
	for _, c := range d.quirkCols {
		fmt.Fprintf(&qcols, ", %s", quote(c))
	}
	id := 1
	for _, tenant := range []int{1, 2} {
		for _, acc := range []string{"1", "2", "NULL"} {
			for _, k := range []string{"0", "1", "NULL"} {
				for _, v := range []string{"0", "1"} {
					qvals.Reset()
					for range d.quirkCols {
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
	return &leakGen{b: raw[1:], d: d, crWhere: sel == 0xF2 || sel == 0xF6, crTail: sel == 0xF4 || sel == 0xF6, nest: nest, sub: sub}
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

// from returns a FROM clause and the relations it exposes.
func (g *leakGen) from() (string, []rel) {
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

func projection(rels []rel) string {
	var parts []string
	n := 0
	for _, r := range rels {
		if r.designated {
			parts = append(parts, fmt.Sprintf("%s.secret AS s%d", r.name, n))
			n++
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
	// influence: the designated reads are not projected (sublinks), so
	// a leak shows as tenant-2 rows changing the tenant-1 answer.
	influence bool
}

func (g *leakGen) generate() leakCase {
	if g.lists != nil {
		return g.withColumnLists()
	}
	hdr := "-- name: Q :many\n-- @param f: " + g.d.paramType + "\n"
	if g.nest > 0 {
		return leakCase{src: hdr + g.nested() + "\n"}
	}
	if g.sub > 0 {
		return leakCase{src: hdr + g.sublinked() + "\n", influence: true}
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
		return leakCase{src: hdr + "SELECT " + projection(rels) + "\nFROM " + fromSQL + g.where(rels) + g.tail(rels) + "\n"}
	}
}

// nested emits a SELECT whose designated reads all sit in a nested core
// (design 14 §14). The inner query carries no construct — constructs
// are top-level only (R1) — so its WHERE is a plain expression; the
// outer query adds an optional tail.
func (g *leakGen) nested() string {
	inner := func() string {
		fromSQL, rels := g.from()
		s := "SELECT " + projection(rels) + "\nFROM " + fromSQL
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
		s += "\nLIMIT 1000"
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

// tenant2Influence reports the first perturbation of tenant 2's rows
// that changes the answer of sql (rows compared as a multiset), each
// run inside a rolled-back transaction; "" when none does.
func tenant2Influence(t *testing.T, d leakDialect, eng leakEngine, sql string, args []any) (string, error) {
	t.Helper()
	canon := func(rows [][]string) string {
		ss := make([]string, len(rows))
		for i, r := range rows {
			ss[i] = strings.Join(r, "\x01")
		}
		slices.Sort(ss)
		return strings.Join(ss, "\x02")
	}
	_, base, err := eng.query(sql, args)
	if err != nil {
		return "", err
	}
	for _, pert := range tenant2Perturbations {
		pert = d.rename(pert)
		if err := eng.exec("BEGIN", nil); err != nil {
			t.Fatal(err)
		}
		if err := eng.exec(pert, nil); err != nil {
			t.Fatal(err)
		}
		_, rows, qerr := eng.query(sql, args)
		if err := eng.exec("ROLLBACK", nil); err != nil {
			t.Fatal(err)
		}
		if qerr != nil {
			return "", qerr
		}
		if canon(rows) != canon(base) {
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

const tenant2Rows = "SELECT id, v FROM orders WHERE tenant_id = 2 ORDER BY id"

// checkNoLeak is the property. It returns true when the input was
// usable (the pipeline accepted it and the unwoven query runs).
func checkNoLeak(t *testing.T, d leakDialect, eng leakEngine, raw []byte) bool {
	t.Helper()
	if len(raw) == 0 {
		return false
	}
	g := newLeakGen(raw, d)
	lc := g.generate()
	lc.src = d.rename(lc.src)
	pols := leakPolicies(d, int(raw[0]))
	drv := driverFor(config.Config{Dialect: d.name})

	f, diags := template.NewScanner(drv.profile).ScanFile("q.sql", []byte(lc.src))
	if diagnostics.HasErrors(diags) || len(f.Queries) != 1 {
		return false
	}
	q := f.Queries[0]
	wres, rs, diags, err := scanChecks(drv, pols, q, 0, false)
	if err != nil || diagnostics.HasErrors(diags) || len(rs) == 0 {
		return false // refused loudly (incl. SQLETCH125): not a leak
	}
	tree, err := drv.frontend.Parse(rs[0].SQL)
	if err != nil {
		t.Fatalf("woven maximal rendering does not parse: %v\n%s", err, rs[0].SQL)
	}
	if ed := policy.Enforce(drv.profile, drv.frontend, pols, wres.Query, tree, rs[0]); diagnostics.HasErrors(ed) {
		// Weave accepted and woven it, enforcement disagrees: one of
		// the two misreads the query.
		t.Fatalf("Weave/Enforce disagree on\n%s\nwoven:\n%s\nenforce: %+v", lc.src, rs[0].SQL, ed)
	}

	keys, _ := shape.Enumerate(wres.Query, 64)
	usable := false
	for _, k := range keys {
		plain, err1 := ast.RenderShape(drv.profile, q, k.Guards, k.Selection(), k.OrderSelection(), k.InSelection())
		woven, err2 := ast.RenderShape(drv.profile, wres.Query, k.Guards, k.Selection(), k.OrderSelection(), k.InSelection())
		if err1 != nil || err2 != nil {
			continue
		}
		if lc.dml {
			if checkDMLShape(t, eng, d.rename(tenant2Rows), lc.src, plain, woven) {
				usable = true
			}
			continue
		}
		if _, _, err := eng.query(plain.SQL, leakArgs(plain.ParamsSeq)); err != nil {
			continue // the generator wrote something this engine rejects
		}
		usable = true
		cols, rows, err := eng.query(woven.SQL, leakArgs(woven.ParamsSeq))
		if err != nil {
			t.Fatalf("unwoven query runs but the woven one fails: %v\ntemplate:\n%s\nwoven:\n%s", err, lc.src, woven.SQL)
		}
		for _, row := range rows {
			for i, c := range cols {
				if strings.HasPrefix(c, "s") && row[i] == "T2" {
					t.Fatalf("TENANT LEAK: tid=1 read a tenant-2 row (column %s)\ntemplate:\n%s\nwoven shape %s:\n%s",
						c, lc.src, k, woven.SQL)
				}
			}
		}
		if lc.influence {
			pert, err := tenant2Influence(t, d, eng, woven.SQL, leakArgs(woven.ParamsSeq))
			if err != nil {
				t.Fatalf("woven query fails under a tenant-2 perturbation: %v\ntemplate:\n%s\nwoven:\n%s", err, lc.src, woven.SQL)
			}
			if pert != "" {
				t.Fatalf("TENANT LEAK: tenant 2's rows change tid=1's answer (after %q)\ntemplate:\n%s\nwoven shape %s:\n%s",
					pert, lc.src, k, woven.SQL)
			}
		}
	}
	return usable
}

// checkDMLShape runs the unwoven and the woven statement each in a
// rolled-back transaction and requires the woven one to leave tenant
// 2's rows untouched.
func checkDMLShape(t *testing.T, eng leakEngine, tenant2Rows, src string, plain, woven ast.Rendering) bool {
	t.Helper()
	_, before, err := eng.query(tenant2Rows, nil)
	if err != nil {
		t.Fatal(err)
	}
	run := func(r ast.Rendering) error {
		if err := eng.exec("BEGIN", nil); err != nil {
			t.Fatal(err)
		}
		defer func() {
			if err := eng.exec("ROLLBACK", nil); err != nil {
				t.Fatal(err)
			}
		}()
		if err := eng.exec(r.SQL, leakArgs(r.ParamsSeq)); err != nil {
			return err
		}
		_, after, err := eng.query(tenant2Rows, nil)
		if err != nil {
			t.Fatal(err)
		}
		if fmt.Sprint(after) != fmt.Sprint(before) {
			return errLeak
		}
		return nil
	}
	if err := run(plain); err != nil && err != errLeak {
		return false
	}
	switch err := run(woven); {
	case err == errLeak:
		t.Fatalf("TENANT LEAK: tid=1 modified tenant-2 rows\ntemplate:\n%s\nwoven:\n%s", src, woven.SQL)
	case err != nil:
		t.Fatalf("unwoven statement runs but the woven one fails: %v\ntemplate:\n%s\nwoven:\n%s", err, src, woven.SQL)
	}
	return true
}

var errLeak = fmt.Errorf("tenant-2 rows changed")

// ---- SQLite: in process, so this target runs in the plain suite and CI.

var sqliteLeakDialect = leakDialect{
	name:       "sqlite",
	paramType:  "integer",
	quirkCols:  []string{"offset", "window", "fetch", "end"},
	updateFrom: true,
	orReplace:  true,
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

var mysqlLeakDialect = leakDialect{
	name:          "mysql",
	paramType:     "bigint",
	quirkCols:     []string{"offset", "returning", "end"},
	rightJoin:     true,
	mysqlOps:      true,
	multiTableDML: true,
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
	for _, s := range leakSeeds() {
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
