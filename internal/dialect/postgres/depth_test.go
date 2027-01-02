package postgres

import (
	"errors"
	"math/rand/v2"
	"strings"
	"testing"

	pg_query "github.com/pganalyze/pg_query_go/v6"
	"google.golang.org/protobuf/reflect/protoreflect"

	"github.com/moznion/go-sqletch/internal/dialect"
)

func estimate(sql string) int {
	depth, _ := parseDepth(sql, 1<<62)
	return depth
}

func TestParseDepth(t *testing.T) {
	for _, tc := range []struct {
		sql  string
		want int
	}{
		{"", 0},
		{"SELECT 1", 2},
		{"SELECT /* a b c */ 1 -- a b c\n", 2},
		{"SELECT 1+1+1", 6},
		{"SELECT 1, 1+1, 1", 3},
		{"SELECT (1+1+1), (1)", 7}, // SELECT, the bracket, five in it
		{"SELECT ((1+1)+1)+1", 10}, // 4 tokens outside, 3 in each bracket
		{"SELECT (1+1+1), 1+1", 7}, // nor is it part of the next item
		{"SELECT (1+1+1)+(1)", 9},  // only the higher bracket counts
		{"SELECT f(1, 2, 3+4)", 6}, // a comma in a bracket is that list's
		{"SELECT a[1, 2, 3+4]", 6},
		{"SELECT 1, +++1, 2", 4}, // three operators for the parser
		{"SELECT 1, 2 UNION SELECT 1, 2", 4},
		{"SELECT 1, 2 UNION SELECT 1, 2 EXCEPT SELECT 1, 2 INTERSECT SELECT 3", 6},
		{"SELECT 1, 2 union all SELECT 1, 2", 5},
		{"SELECT 1, 2 UNION (SELECT 1, 2)", 5},
		{"SELECT 1, 2 UNION TABLE t UNION SELECT 1, 2 UNION TABLE t UNION SELECT 1, 2", 9},
		{"SELECT 1, 2 UNION (SELECT 1) UNION SELECT 1, 2 UNION (SELECT 1) UNION SELECT 1, 2", 10},
		{"SELECT t.union, t.union, t.union", 4}, // names
		{"SELECT 1 AS union, 1 AS union", 4},
		{"SELECT s.union(1), s.union(1), s . except (1), s.intersect (1)", 6}, // functions
		{"SELECT 1, s.union(1) UNION SELECT 1, s.union(1) UNION SELECT 1, 2", 9},
		{"SELECT 1, 1. UNION SELECT 1, 1. UNION SELECT 1, 1.", 5}, // the point of a number is no qualifier
		{"SELECT 1, 1.UNION SELECT 1, 1.UNION SELECT 1, 1.", 5},
		{"SELECT 1, t.* UNION SELECT 1, t.* UNION SELECT 1, t.*", 7},
		{"SELECT 1, (a).b UNION SELECT 1, (a).b UNION SELECT 1, (a).b", 8},
		{"SELECT 1, a[1:] UNION SELECT 1, a[1:] UNION SELECT 1, 2", 8},
		{"SELECT 1 AS as UNION SELECT 1 AS as UNION SELECT 1", 12}, // a name, then a set operation
		{"SELECT a.as, 1. UNION SELECT a.as, 1. UNION SELECT 1", 7},
		{"SELECT 1, 2 FROM a, b, c", 3}, // PostgreSQL's FROM list is flat
		{"SELECT 1 IS DISTINCT FROM 2, 3, 4, 5, 6", 6},
		{"SELECT 1 FROM a, b; SELECT 1, 2, 3", 4},
		{"SELECT 1; SELECT 1+1; SELECT 1", 4},
		{"SELECT ((((1", 6}, // not closed
		{"SELECT 1))))+1", 4},
		{"SELECT 1 'abc", 6}, // text that the lexer refuses still counts
	} {
		if got := estimate(tc.sql); got != tc.want {
			t.Errorf("%q: got %d, want %d", tc.sql, got, tc.want)
		}
	}
	// The error is at the token that is too much, in a bracket too.
	var pe *dialect.ParseError
	deep := "SELECT (1" + strings.Repeat("+1", maxParseDepth) + ")"
	if err := checkParseDepth(deep); !errors.As(err, &pe) || pe.Pos < 9_000 || pe.Pos > 11_000 {
		t.Errorf("want an error near byte 10,000, got %v", err)
	}
	// Brackets that nobody closed count as soon as they open.
	if err := checkParseDepth(strings.Repeat("(", 50_000)); !errors.As(err, &pe) || pe.Pos != maxParseDepth {
		t.Errorf("want an error at the first bracket that is too much, got %v", err)
	}
}

// The estimate bounds the tree: no path of PostgreSQL's has more than
// three messages per counted token (an operator has two, a Node and its
// content), beyond those that every statement has.
func TestParseDepth_BoundsTheTree(t *testing.T) {
	rng := rand.New(rand.NewPCG(1, 2))
	pick := func(s ...string) string { return s[rng.IntN(len(s))] }
	prefix := func(n int) string { return strings.Repeat(pick("+", "- ", "NOT "), rng.IntN(n)+1) }
	var expr func(n int) string
	query := func(n int) string {
		q := "SELECT " + expr(n/3)
		for range rng.IntN(3) {
			q += ", " + expr(n/3)
		}
		q += " FROM t"
		for range rng.IntN(4) {
			q += pick(", u", " JOIN u ON "+expr(n/4), " LEFT JOIN u ON a", " CROSS JOIN u", " NATURAL JOIN u", ", LATERAL (SELECT "+expr(n/4)+") s")
		}
		if rng.IntN(2) == 0 {
			q += " WHERE " + expr(n/2)
		}
		return q
	}
	expr = func(n int) string {
		if n <= 0 {
			return pick("a", "1", "1.", "'s'", "t.a", "t.union", "s.union(1)", "t.as", "NULL")
		}
		e := expr(0)
		switch rng.IntN(10) {
		case 0:
			e = "(" + expr(n-1) + ")"
		case 1:
			e = "f(" + expr(n/2) + ", " + expr(n/2) + ")"
		case 2:
			e = "CASE WHEN " + expr(n/2) + " THEN " + expr(n/3) + " ELSE " + expr(n/3) + " END"
		case 3:
			e = "(" + query(n/2) + ")"
		case 4:
			e = "ARRAY[" + expr(n/2) + ", " + expr(n/3) + "]"
		case 5:
			e = "(a IN (1, " + expr(n/2) + "))"
		case 7:
			e = "(" + prefix(3*n) + "a)"
		case 6:
			e = "(SELECT 1" + strings.Repeat(pick(", 2 UNION SELECT 1", " EXCEPT ALL SELECT 1", ", t.union UNION SELECT 1", ", 1 AS as UNION SELECT 1", ", 1. UNION VALUES (1)", ", t.* UNION SELECT 1", ", (a).b UNION SELECT 1", ", s.union(1) UNION SELECT 1", ", 1.UNION SELECT 1", ", 1 AS union UNION SELECT 1", ", 2 INTERSECT (SELECT 1)", " UNION TABLE t"), rng.IntN(n)+1) + ", 2)"
		}
		for range rng.IntN(n + 1) {
			e += pick(" + 1", " || a", "::text", " IS NULL", " ISNULL", " AND a", " OR a", "[1]", " AT TIME ZONE 'x'", " COLLATE \"C\"", " - "+expr(0))
		}
		return e
	}
	parsed, highest := 0, 0
	for range 20000 {
		sql := query(1 + rng.IntN(25))
		for range rng.IntN(3) {
			sql += " UNION ALL " + query(3)
		}
		res, err := pg_query.Parse(sql)
		if err != nil {
			continue
		}
		parsed++
		height, bound := messageHeight(res.ProtoReflect()), 3*estimate(sql)+4
		highest = max(highest, height)
		if height > bound {
			t.Fatalf("a tree of %d messages, estimated at most %d: %s", height, bound, sql)
		}
	}
	if parsed < 5000 || highest < 60 {
		t.Errorf("only %d statements parsed, the highest tree has %d messages", parsed, highest)
	}
}

func messageHeight(m protoreflect.Message) int {
	high := 0
	m.Range(func(fd protoreflect.FieldDescriptor, v protoreflect.Value) bool {
		switch {
		case fd.Message() == nil:
		case fd.IsList():
			for i := range v.List().Len() {
				high = max(high, messageHeight(v.List().Get(i).Message()))
			}
		default:
			high = max(high, messageHeight(v.Message()))
		}
		return true
	})
	return high + 1
}

// A comma separates siblings wherever PostgreSQL's grammar has one: a longer
// list makes neither the tree nor the estimate higher.
func TestParseDepth_CommaLists(t *testing.T) {
	for _, form := range []struct{ name, before, item, after string }{
		{"select list", "SELECT 1", ", 2", " FROM t"},
		{"from", "SELECT 1 FROM t", ", t", ""},
		{"straight join", "SELECT 1 FROM t STRAIGHT_JOIN (t", ", t", ")"},
		{"from with conditions", "SELECT 1 FROM t", ", t JOIN t ON t.a IN (1, 2)", ""},
		{"from of a subquery", "SELECT (SELECT 1 FROM t", ", t", ")"},
		{"from behind update", "UPDATE t SET a = 1 FROM t", ", t", ""},
		{"delete using", "DELETE FROM t USING t", ", t", ""},
		{"set", "UPDATE t SET a = 1", ", a = 1", ""},
		{"row set", "UPDATE t SET (a", ", a", ") = (SELECT 1)"},
		{"group by", "SELECT 1 FROM t GROUP BY a", ", a", ""},
		{"rollup", "SELECT 1 FROM t GROUP BY ROLLUP (a", ", a", ")"},
		{"grouping sets", "SELECT 1 FROM t GROUP BY GROUPING SETS ((a)", ", (a)", ")"},
		{"order by", "SELECT 1 FROM t ORDER BY a", ", a", ""},
		{"distinct on", "SELECT DISTINCT ON (a", ", a", ") 1 FROM t"},
		{"in", "SELECT 1 FROM t WHERE a IN (1", ", 1", ")"},
		{"row", "SELECT 1 FROM t WHERE (a", ", a", ") = (1, 2)"},
		{"row behind a modifier", "SELECT STRAIGHT_JOIN (1", ", 1", ") = (1, 2) FROM t"},
		{"arguments", "SELECT f(1", ", 1", ")"},
		{"arguments in from", "SELECT 1 FROM f(1", ", 1", ")"},
		{"coalesce", "SELECT COALESCE(1", ", 1", ")"},
		{"concat order", "SELECT GROUP_CONCAT(a ORDER BY a", ", a", ") FROM t"},
		{"array", "SELECT ARRAY[1", ", 1", "]"},
		{"partition", "SELECT count(a) OVER (PARTITION BY a", ", a", ") FROM t"},
		{"windows", "SELECT 1 FROM t WINDOW w AS (PARTITION BY a)", ", w AS (PARTITION BY a)", ""},
		{"with", "WITH c AS (SELECT 1)", ", c AS (SELECT 1)", " SELECT 1"},
		{"with columns", "WITH c (a", ", a", ") AS (SELECT 1) SELECT 1"},
		{"rows", "INSERT INTO t (a) VALUES (1)", ", (1)", ""},
		{"columns", "INSERT INTO t (a", ", a", ") VALUES (1)"},
		{"values in from", "SELECT 1 FROM (VALUES (1)", ", (1)", ") AS v"},
		{"upsert", "INSERT INTO t (a) VALUES (1) ON CONFLICT (a) DO UPDATE SET a = 1", ", a = 1", ""},
		{"set of expressions", "UPDATE t SET a = a + 1", ", a = a + 1 + 1", ""},
		{"group by behind where", "SELECT 1 FROM t, t WHERE a = 1 GROUP BY a", ", a", ""},
		{"order by behind a group", "SELECT 1 FROM t GROUP BY a HAVING a = 1 ORDER BY a", ", a DESC", " LIMIT 1"},
		{"order by of a join", "SELECT 1 FROM t JOIN t ON a = b ORDER BY a", ", a", ""},
		{"select list behind a union", "SELECT 1 FROM t UNION SELECT 1", ", 1", ""},
		{"rows behind a union", "SELECT 1 FROM t UNION VALUES (1)", ", (1)", ""},
		{"upsert behind a select", "INSERT INTO t (a) SELECT 1 FROM t WHERE 1 = 1 ON CONFLICT (a) DO UPDATE SET a = 1", ", a = 1", ""},
		{"referencing columns", "CREATE TABLE t (a int REFERENCES t (a) ON UPDATE CASCADE", ", a int", ")"},
		{"returning", "DELETE FROM t RETURNING a", ", a", ""},
		{"locking", "SELECT 1 FROM t FOR UPDATE OF t", ", t", ""},
		{"using columns", "SELECT 1 FROM t JOIN t USING (a", ", a", ")"},
		{"table columns", "CREATE TABLE t (a int", ", a int", ")"},
		{"view columns", "CREATE VIEW v (a", ", a", ") AS SELECT 1"},
	} {
		at := func(n int) (height, depth int) {
			sql := form.before + strings.Repeat(form.item, n) + form.after
			res, err := pg_query.Parse(sql)
			if err != nil {
				return -1, 0
			}
			return messageHeight(res.ProtoReflect()), estimate(sql)
		}
		short, estShort := at(3)
		long, estLong := at(103)
		if short < 0 || long < 0 {
			t.Errorf("%s: does not parse", form.name)
			continue
		}
		if long != short || estLong != estShort {
			t.Errorf("%s: 100 more items make the tree %d higher and the estimate %d", form.name, long-short, estLong-estShort)
		}
	}
}

// A chain of set operations counts whatever its select lists end with: a
// number may end in a point, and no such point makes the next word a name.
func TestParseDepth_SetOperationsBehindEveryEnding(t *testing.T) {
	for _, last := range []string{"1", "1.", "1_000.", "0.", "$1", "0x1f", "1e5", ".5", "t.*", "(a).b", "(a).*", "a[1:]", "t.as", "t.union", "s.union(1)", "1 AS as", "1 AS union", "'x'", `"."`, `U&"."`, "$$.$$", "1. /* . */", "1. -- .\n"} {
		for _, op := range []string{" UNION ", " INTERSECT ALL ", " EXCEPT DISTINCT ", "UNION "} {
			sql := func(n int) string { return strings.Repeat("SELECT 1, "+last+op, n) + "SELECT 1, 2" }
			short, err := pg_query.Parse(sql(3))
			if err != nil {
				if op != "UNION " { // some endings need a space
					t.Errorf("%q: %v", sql(1), err)
				}
				continue
			}
			long, err := pg_query.Parse(sql(103))
			if err != nil {
				t.Fatal(err)
			}
			high := messageHeight(long.ProtoReflect()) - messageHeight(short.ProtoReflect())
			if got := estimate(sql(103)) - estimate(sql(3)); high < 100 || got < 100 {
				t.Errorf("%q: 100 more make the tree %d higher, the estimate says %d", sql(1), high, got)
			}
		}
	}
}
