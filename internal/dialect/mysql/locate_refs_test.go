package mysql

import (
	"fmt"
	"math/rand/v2"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/moznion/go-sqletch/internal/dialect"
)

// marked splits a statement whose relations are marked by a `^` before
// the name into the statement and the offsets of the names.
func marked(s string) (sql string, locs []int) {
	var b strings.Builder
	for _, part := range strings.SplitAfter(s, "^") {
		b.WriteString(strings.TrimSuffix(part, "^"))
		if strings.HasSuffix(part, "^") {
			locs = append(locs, b.Len())
		}
	}
	return b.String(), locs
}

// Every relation is located at its own name, and at no other word of the
// statement that is spelled like it.
func TestLocateRelations_AtTheirOwnName(t *testing.T) {
	cases := []struct{ name, sql string }{
		// TiDB swaps the operands of a RIGHT JOIN in parentheses.
		{"swapped RIGHT JOIN, same table later", "SELECT 1 FROM ^acc x CROSS JOIN (^orders o1 RIGHT JOIN ^acc p ON o1.a = p.id) LEFT JOIN ^orders o2 ON o2.a = p.id"},
		{"swapped RIGHT JOIN, qualifier spelled like the table", "SELECT 1 FROM ^acc x CROSS JOIN (^orders o RIGHT JOIN ^acc p ON o.a = p.id) LEFT JOIN orders.^items i ON i.a = p.id"},
		{"nested swapped RIGHT JOINs", "SELECT 1 FROM ^x JOIN ((^a RIGHT JOIN ^b ON 1) RIGHT JOIN ^c ON 1) LEFT JOIN ^a a2 ON 1"},
		{"swapped RIGHT JOIN of a derived table", "SELECT 1 FROM ^x JOIN ((SELECT 1 FROM a) d RIGHT JOIN ^a ON 1) LEFT JOIN ^a a2 ON 1"},

		// A word of a name is no keyword.
		{"column named from", "SELECT m.from, m.id, b.name, t.secret FROM ^m RIGHT JOIN (^b LEFT JOIN ^t ON t.b_id = b.id) ON b.m_id = m.id"},
		{"column named join in an ON", "SELECT 1 FROM ^a JOIN ^b ON a.join = b.id, ^id"},
		{"columns named like clauses in an ON", "SELECT 1 FROM ^a JOIN ^b ON a.order = b.group, ^c"},
		{"qualifier named like a clause", "SELECT 1 FROM ^a JOIN ^b AS `limit` ON limit.id = a.id, ^c"},
		{"table named like a clause after a qualifier", "SELECT 1 FROM db.^order JOIN ^c ON 1"},
		{"variable named from", "SELECT @from, t FROM ^t"},
		{"quoted keywords", "SELECT `from`, `t` FROM ^`t` `where`, ^`a``b` AS `join`, ^c"},

		// Derived tables are skipped whole, groups are entered.
		{"derived table that starts with an operand", "SELECT 1 FROM ^users u JOIN ((SELECT 1, 1) UNION SELECT o.from, orders FROM m o JOIN r ON 1) d ON 1 LEFT JOIN ^orders o ON 1"},
		{"derived table in doubled parentheses", "SELECT 1 FROM ((SELECT orders FROM m, orders)) d, ^orders o"},
		{"derived table with an operand and a LIMIT", "SELECT 1 FROM ((SELECT orders FROM orders) LIMIT 1) d, ^orders o"},
		{"group that starts with a derived table", "SELECT 1 FROM ((SELECT 1 FROM orders) d JOIN ^orders o ON 1), ^t"},
		{"group in groups", "SELECT 1 FROM (((^orders o))), ((^a JOIN ^b ON 1), ^c)"},
		{"TABLE and VALUES as derived tables", "SELECT 1 FROM (TABLE orders) a, (VALUES ROW(orders)) b, ^orders c"},
		{"LATERAL with a column list", "SELECT 1 FROM ^a, LATERAL (SELECT 1 FROM orders) AS d (orders), ^orders"},
		{"expression parentheses in an ON", "SELECT 1 FROM ^a JOIN ^b ON (a.x, 1) IN (SELECT orders, 1 FROM orders), ^orders"},

		// Index hints and the ODBC join.
		{"USE INDEX FOR ORDER BY", "SELECT 1 FROM ^tasks t USE INDEX FOR ORDER BY (ix), (^products p LEFT JOIN ^orders o ON 1) LEFT JOIN ^products s ON 1 LEFT JOIN orders.^items i ON 1 WHERE 1"},
		{"USE INDEX FOR JOIN", "SELECT 1 FROM ^a USE INDEX FOR JOIN (orders), ^orders"},
		{"several hints", "SELECT 1 FROM ^a x FORCE INDEX FOR GROUP BY (orders) IGNORE KEY FOR JOIN (orders, PRIMARY) JOIN ^orders USE INDEX () ON 1"},
		{"ODBC join in a group", "SELECT 1 FROM ^acc p LEFT JOIN ({ OJ ^orders h LEFT JOIN ^acc y ON 1 }, ^acc z) ON 1 LEFT JOIN orders.^items i ON 1"},
		{"ODBC join and another operand", "SELECT 1 FROM { OJ ^orders h LEFT JOIN ^acc a ON 1 }, { OJ ^orders o }"},
		{"partitions", "SELECT 1 FROM ^a PARTITION (orders) AS b, ^orders"},

		// Every kind of statement.
		{"clauses after the references", "SELECT a FROM ^t WHERE a > 1 GROUP BY a, t HAVING a WINDOW w AS (ORDER BY a), t AS (w) ORDER BY a, t LIMIT 1, 2 FOR UPDATE"},
		{"UPDATE with modifiers", "UPDATE LOW_PRIORITY IGNORE ^orders o JOIN ^acc orders ON 1 SET o.v = 1, orders.k = 2"},
		{"UPDATE after a CTE", "WITH x AS (SELECT 1 FROM orders) UPDATE ^orders, ^x SET v = 1"},
		{"DELETE", "DELETE LOW_PRIORITY QUICK IGNORE FROM ^orders WHERE id = 1 ORDER BY id LIMIT 1"},
		{"DELETE before FROM", "DELETE orders, o2.* FROM ^orders JOIN ^orders o2 ON 1 WHERE 1"},
		{"DELETE with USING", "DELETE FROM orders, o2 USING ^orders JOIN ^orders o2 USING (id) WHERE 1"},
		{"INSERT", "INSERT INTO ^orders (orders) VALUES (1)"},
		{"INSERT without INTO", "INSERT LOW_PRIORITY IGNORE ^orders SELECT orders FROM orders"},
		{"REPLACE", "REPLACE ^orders SET id = 1"},
		{"INSERT into a qualified name", "INSERT INTO orders.^orders VALUES (1)"},
		{"no FROM but DUAL", "SELECT 1 FROM DUAL"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			sql, want := marked(tc.sql)
			var got []int
			for _, r := range relationsOf(t, sql) {
				if r.Table == "" {
					continue
				}
				got = append(got, r.Loc)
				name := strings.ReplaceAll(r.Table, "`", "``")
				if r.Loc < 0 || !strings.HasPrefix(strings.TrimPrefix(sql[r.Loc:], "`"), name) {
					t.Errorf("%s %s is located at %d (%q)", r.Table, r.Alias, r.Loc, sliceAt(sql, r.Loc))
				}
			}
			slices.Sort(got)
			if !slices.Equal(got, want) {
				t.Errorf("locations = %v, want %v in %q", got, want, sql)
			}
		})
	}
}

// The operands of a swapped RIGHT JOIN keep their own locations.
func TestLocateRelations_SwappedOperands(t *testing.T) {
	sql := "SELECT 1 FROM acc x CROSS JOIN (orders o1 RIGHT JOIN orders o2 ON 1) LEFT JOIN orders o3 ON 1"
	for _, r := range relationsOf(t, sql) {
		if want := strings.Index(sql, r.Table+" "+r.Alias); r.Loc != want {
			t.Errorf("%s is located at %d, want %d", r.Alias, r.Loc, want)
		}
	}
}

// When the text and the tree do not hold the same table references, no
// relation is located, the ones that do match included.
func TestLocateRelations_AllOrNone(t *testing.T) {
	sql := "SELECT 1 FROM acc a LEFT JOIN orders o ON 1 LEFT JOIN db.items i ON 1"
	good := relationsOf(t, sql)
	for i, r := range good {
		if r.Loc < 0 {
			t.Fatalf("relation %d is not located", i)
		}
	}
	change := []struct {
		name string
		do   func([]dialect.RelRef) []dialect.RelRef
	}{
		{"alias", func(r []dialect.RelRef) []dialect.RelRef { r[1].Alias = "x"; return r }},
		{"no alias", func(r []dialect.RelRef) []dialect.RelRef { r[1].Alias = ""; return r }},
		{"name", func(r []dialect.RelRef) []dialect.RelRef { r[1].Table = "db"; return r }},
		{"qualifier", func(r []dialect.RelRef) []dialect.RelRef { r[2].Schema = ""; return r }},
		{"one more", func(r []dialect.RelRef) []dialect.RelRef { return append(r, dialect.RelRef{Table: "acc", Loc: -1}) }},
		{"one less", func(r []dialect.RelRef) []dialect.RelRef { return r[:2] }},
		{"the same one twice", func(r []dialect.RelRef) []dialect.RelRef { r[1] = r[0]; return r }},
		{"derived table", func(r []dialect.RelRef) []dialect.RelRef { r[1].Table = ""; return r }},
	}
	for _, c := range change {
		rels := slices.Clone(good)
		for i := range rels {
			rels[i].Loc = -1
		}
		rels = c.do(rels)
		for i := range rels {
			rels[i].Loc = -1
		}
		locateRelations(sql, refsAfterFrom, rels)
		for _, r := range rels {
			if r.Loc != -1 {
				t.Errorf("%s: %s %s is located at %d, want none located", c.name, r.Table, r.Alias, r.Loc)
			}
		}
	}

	// Swapped operands that are spelled alike cannot be told apart.
	rels := []dialect.RelRef{{Table: "b", Loc: -1}, {Table: "a", Loc: -1}, {Table: "a", Loc: -1}}
	locateRelations("SELECT 1 FROM a, a, b", refsAfterFrom, rels)
	for _, r := range rels {
		if r.Loc != -1 {
			t.Errorf("%s is located at %d although two references are spelled alike", r.Table, r.Loc)
		}
	}
}

// refsWriter writes random table references and records where each name
// stands. Aliases are unique, so they identify a relation in the tree.
type refsWriter struct {
	rng  *rand.Rand
	b    strings.Builder
	want map[string]int // alias -> offset of the name
}

func (w *refsWriter) pick(s ...string) string { return s[w.rng.IntN(len(s))] }

func (w *refsWriter) expr() {
	w.b.WriteString(w.pick("1", "a.from = b.join", "LEFT(a.x, 2) = 'FROM t'", "a.x IN (1, orders, 2)",
		"EXISTS (SELECT orders FROM orders, acc)", "a.order = @limit", "`from` = \"x, t\"",
		"CASE WHEN a.x THEN orders ELSE 2 END", "a.x BETWEEN 1 AND orders", "{d '2020-01-01'} < a.set"))
}

func (w *refsWriter) table() {
	w.b.WriteString(w.pick("", "", "", "db.", "orders.", "`from`."))
	name := w.pick("orders", "acc", "`orders`", "offset", "`from`")
	loc := w.b.Len()
	w.b.WriteString(name)
	if w.rng.IntN(8) == 0 {
		w.b.WriteString(" PARTITION (orders, acc)")
	}
	alias := fmt.Sprintf("t%d", len(w.want))
	w.want[alias] = loc
	w.b.WriteString(w.pick(" ", " AS ") + alias)
	if w.rng.IntN(4) == 0 {
		w.b.WriteString(w.pick(" USE INDEX (orders)", " FORCE INDEX FOR JOIN (orders)",
			" IGNORE KEY FOR ORDER BY (orders, acc)", " USE INDEX FOR GROUP BY (acc) USE INDEX (orders)"))
	}
}

func (w *refsWriter) operand(depth int) {
	switch n := w.rng.IntN(10); {
	case depth > 0 && n < 3:
		w.b.WriteString("(")
		w.refs(depth - 1)
		w.b.WriteString(")")
	case n == 3:
		w.b.WriteString(w.pick("(SELECT orders FROM acc, orders)", "((SELECT 1) UNION SELECT o.from, orders FROM acc o JOIN orders)",
			"((SELECT orders FROM orders))", "LATERAL (SELECT 1 FROM orders)", "(WITH orders AS (SELECT 1) SELECT 1 FROM orders)"))
		fmt.Fprintf(&w.b, " AS d%d", w.b.Len())
	default:
		w.table()
	}
}

func (w *refsWriter) join(depth int) {
	w.operand(depth)
	for range w.rng.IntN(4) {
		kind := w.pick(" JOIN ", " INNER JOIN ", " CROSS JOIN ", " STRAIGHT_JOIN ", " LEFT JOIN ", " LEFT OUTER JOIN ",
			" RIGHT JOIN ", " RIGHT JOIN ", " NATURAL JOIN ", " NATURAL LEFT JOIN ")
		w.b.WriteString(kind)
		w.operand(depth)
		outer := strings.Contains(kind, "LEFT") || strings.Contains(kind, "RIGHT")
		switch {
		case strings.Contains(kind, "NATURAL"):
		case w.rng.IntN(5) == 0:
			w.b.WriteString(" USING (orders, id)")
		case outer || w.rng.IntN(2) == 0:
			w.b.WriteString(" ON ")
			w.expr()
		}
	}
}

func (w *refsWriter) refs(depth int) {
	for i := range 1 + w.rng.IntN(3) {
		if i > 0 {
			w.b.WriteString(", ")
		}
		if w.rng.IntN(8) == 0 {
			w.b.WriteString("{ OJ ")
			w.join(depth)
			w.b.WriteString(" }")
		} else {
			w.join(depth)
		}
	}
}

// Whatever table references the parser accepts, every relation is located
// at its own name: no valid statement loses its locations to the check
// against the tree. The writer, not the reader, says where a name stands.
func TestLocateRelations_RandomReferences(t *testing.T) {
	parsed := 0
	for seed := range uint64(5000) {
		w := &refsWriter{rng: rand.New(rand.NewPCG(seed, 1)), want: map[string]int{}}
		tail := ""
		switch w.rng.IntN(6) {
		case 0:
			w.b.WriteString("UPDATE IGNORE ")
			tail = " SET orders = 1, acc = 2"
		case 1:
			w.b.WriteString("DELETE FROM orders, db.acc USING ")
		case 2:
			w.b.WriteString("DELETE orders.*, acc FROM ")
		default:
			w.b.WriteString("WITH acc AS (SELECT 1 FROM orders) SELECT STRAIGHT_JOIN a.from, orders, @from, acc FROM ")
			tail = w.pick("", " WHERE a IN (1, orders) ORDER BY orders, acc", " GROUP BY acc, orders", " FOR UPDATE", " LOCK IN SHARE MODE")
		}
		w.refs(3)
		w.b.WriteString(tail)
		sql := w.b.String()
		tree, err := Frontend{}.Parse(sql)
		if err != nil {
			continue
		}
		parsed++
		n := 0
		for _, r := range tree.Relations() {
			if r.Table == "" {
				continue
			}
			n++
			if want, ok := w.want[r.Alias]; !ok || r.Loc != want {
				t.Fatalf("seed %d: %s AS %s is located at %d (%q), want %d\n%s", seed, r.Table, r.Alias, r.Loc, sliceAt(sql, r.Loc), want, sql)
			}
		}
		if n != len(w.want) {
			t.Fatalf("seed %d: %d relations, want %d\n%s", seed, n, len(w.want), sql)
		}
	}
	if parsed < 2500 {
		t.Errorf("only %d statements parsed", parsed)
	}
}

// A '(' asks what the next one encloses, so each is classified once:
// 30,000 of them take milliseconds, and took many seconds when each one
// walked to the innermost.
func TestLocateRelations_NestedGroupsAreLinear(t *testing.T) {
	const n = 30_000
	sql := "SELECT 1 FROM " + strings.Repeat("(", n) + "orders" + strings.Repeat(")", n)
	rels := []dialect.RelRef{{Table: "orders", Loc: -1}}
	start := time.Now()
	locateRelations(sql, refsAfterFrom, rels)
	if d := time.Since(start); d > 5*time.Second {
		t.Errorf("locating took %v", d)
	}
	if want := strings.Index(sql, "orders"); rels[0].Loc != want {
		t.Errorf("located at %d, want %d", rels[0].Loc, want)
	}
}
