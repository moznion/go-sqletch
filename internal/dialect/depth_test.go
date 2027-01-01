package dialect_test

import (
	"errors"
	"fmt"
	"math/rand/v2"
	"os"
	"os/exec"
	"reflect"
	"strings"
	"testing"

	pg_query "github.com/pganalyze/pg_query_go/v6"
	"github.com/pingcap/tidb/pkg/parser"
	_ "github.com/pingcap/tidb/pkg/parser/test_driver"
	rsql "github.com/rqlite/sql"
	"google.golang.org/protobuf/reflect/protoreflect"

	"github.com/moznion/go-sqletch/internal/dialect"
	"github.com/moznion/go-sqletch/internal/dialect/mysql"
	"github.com/moznion/go-sqletch/internal/dialect/postgres"
	"github.com/moznion/go-sqletch/internal/dialect/sqlite"
)

var depthDialects = []struct {
	name     string
	profile  dialect.LexerProfile
	frontend dialect.Frontend
}{
	{"postgres", postgres.Profile{}, postgres.Frontend{}},
	{"mysql", mysql.Profile{}, mysql.Frontend{}},
	{"sqlite", sqlite.Profile{}, sqlite.Frontend{}},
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
		{"SELECT 1, 2 UNION SELECT 1, 2", 4},
		{"SELECT 1, 2 UNION SELECT 1, 2 EXCEPT SELECT 1, 2 INTERSECT SELECT 3", 6},
		{"SELECT 1, +++1, 2", 4},        // three operators for a parser
		{"SELECT 1, 2 FROM a, b, c", 7}, // SELECT 2 FROM and the join
		{"SELECT 1 FROM (a, b, c)", 9},
		{"SELECT 1 FROM ((a, b), c)", 10},
		{"SELECT 1 FROM a JOIN (b, c)", 9},
		{"SELECT 1 FROM f(1, 2, 3) WHERE a IN (1, 2, 3)", 10}, // lists again
		{"SELECT 1 FROM (VALUES (1, 2), (3, 4)) v", 8},
		{"SELECT 1 FROM (SELECT 1, 2, 3) v", 7},
		{"SELECT 1 FROM (WITH c AS (SELECT 1), d AS (SELECT 1), e AS (SELECT 1) SELECT 1) v", 12},
		{"SELECT 1 FROM a with, b with, c", 10}, // no subquery starts here
		{"select 1 from a, b, c", 8},
		{"SELECT 1 FROM a, b; SELECT 1, 2, 3", 6},
		{"SELECT 1; SELECT 1+1; SELECT 1", 4},
		{"SELECT ((((1", 6}, // not closed
		{"SELECT 1))))+1", 4},
	} {
		for _, d := range depthDialects {
			if got := dialect.ParseDepth(d.profile, tc.sql); got != tc.want {
				t.Errorf("%s: %q: got %d, want %d", d.name, tc.sql, got, tc.want)
			}
		}
	}
	// The error is at the token that is too much, in a bracket too.
	var pe *dialect.ParseError
	deep := "SELECT (1" + strings.Repeat("+1", dialect.MaxParseDepth) + ")"
	if err := dialect.CheckParseDepth(postgres.Profile{}, deep); !errors.As(err, &pe) || pe.Pos < 9_000 || pe.Pos > 11_000 {
		t.Errorf("want an error near byte 10,000, got %v", err)
	}
	// Brackets that nobody closed count as soon as they open.
	if err := dialect.CheckParseDepth(postgres.Profile{}, strings.Repeat("(", 50_000)); !errors.As(err, &pe) || pe.Pos != dialect.MaxParseDepth {
		t.Errorf("want an error at the first bracket that is too much, got %v", err)
	}
	if got := dialect.ParseDepth(postgres.Profile{}, "SELECT a[1, 2, 3+4]"); got != 6 {
		t.Errorf("subscript: got %d, want 6", got)
	}
	// Text that the lexer refuses still counts.
	if got := dialect.ParseDepth(postgres.Profile{}, "SELECT 1 'abc"); got != 6 {
		t.Errorf("unterminated string: got %d, want 6", got)
	}
}

// The estimate bounds the tree: no path of PostgreSQL's has more than
// three messages per counted token (an operator has two, a Node and its
// content), beyond those that every statement has.
func TestParseDepth_BoundsTheTreeOfPostgres(t *testing.T) {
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
			return pick("a", "1", "'s'", "t.a", "NULL")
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
			e = "(SELECT 1" + strings.Repeat(pick(", 2 UNION SELECT 1", " EXCEPT ALL SELECT 1"), rng.IntN(n)+1) + ", 2)"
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
		height, bound := messageHeight(res.ProtoReflect()), 3*dialect.ParseDepth(postgres.Profile{}, sql)+4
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

// Where a comma nests the trees of the parsers, the estimate grows with
// the list; where items are siblings, neither does.
func TestParseDepth_CommaLists(t *testing.T) {
	heights := map[string]func(sql string) (int, error){
		"postgres": func(sql string) (int, error) {
			res, err := pg_query.Parse(sql)
			if err != nil {
				return 0, err
			}
			return messageHeight(res.ProtoReflect()), nil
		},
		"mysql": func(sql string) (int, error) {
			stmts, _, err := parser.New().ParseSQL(sql)
			return pointerHeight(reflect.ValueOf(stmts)), err
		},
		"sqlite": func(sql string) (int, error) {
			stmts, err := rsql.NewParser(strings.NewReader(sql)).ParseStatements()
			return pointerHeight(reflect.ValueOf(stmts)), err
		},
	}
	nesting := map[string]bool{}
	for _, form := range []struct{ name, before, item, after string }{
		{"select list", "SELECT 1", ", 2", " FROM t"},
		{"from", "SELECT 1 FROM t", ", t", ""},
		{"from in a bracket", "SELECT 1 FROM (t", ", t", ")"},
		{"from in a second bracket", "SELECT 1 FROM t, (t", ", t", ")"},
		{"from in a joined bracket", "SELECT 1 FROM t JOIN (t", ", t", ") ON 1 = 1"},
		{"update tables in a bracket", "UPDATE (t", ", t", ") SET a = 1"},
		{"from of a subquery", "SELECT (SELECT 1 FROM t", ", t", ")"},
		{"from with joins", "SELECT 1 FROM t", " JOIN t, t", ""},
		{"from behind update", "UPDATE t SET a = 1 FROM t", ", t", ""},
		{"delete using", "DELETE FROM t USING t", ", t", ""},
		{"update tables", "UPDATE t", ", t", " SET a = 1"},
		{"delete tables", "DELETE t", ", t", " FROM t"},
		{"set", "UPDATE t SET a = 1", ", a = 1", ""},
		{"row set", "UPDATE t SET (a", ", a", ") = (SELECT 1)"},
		{"group by", "SELECT 1 FROM t GROUP BY a", ", a", ""},
		{"rollup", "SELECT 1 FROM t GROUP BY ROLLUP (a", ", a", ")"},
		{"grouping sets", "SELECT 1 FROM t GROUP BY GROUPING SETS ((a)", ", (a)", ")"},
		{"order by", "SELECT 1 FROM t ORDER BY a", ", a", ""},
		{"distinct on", "SELECT DISTINCT ON (a", ", a", ") 1 FROM t"},
		{"in", "SELECT 1 FROM t WHERE a IN (1", ", 1", ")"},
		{"row", "SELECT 1 FROM t WHERE (a", ", a", ") = (1, 2)"},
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
		{"duplicate key", "INSERT INTO t (a) VALUES (1) ON DUPLICATE KEY UPDATE a = 1", ", a = 1", ""},
		{"returning", "DELETE FROM t RETURNING a", ", a", ""},
		{"locking", "SELECT 1 FROM t FOR UPDATE OF t", ", t", ""},
		{"using columns", "SELECT 1 FROM t JOIN t USING (a", ", a", ")"},
		{"index hints", "SELECT 1 FROM t USE INDEX (a", ", a", ")"},
		{"table columns", "CREATE TABLE t (a int", ", a int", ")"},
		{"view columns", "CREATE VIEW v (a", ", a", ") AS SELECT 1"},
	} {
		parsed := 0
		for _, d := range depthDialects {
			at := func(n int) (height, estimate int) {
				sql := form.before + strings.Repeat(form.item, n) + form.after
				height, err := heights[d.name](sql)
				if err != nil {
					return -1, 0
				}
				return height, dialect.ParseDepth(d.profile, sql)
			}
			short, estShort := at(3)
			long, estLong := at(103)
			if short < 0 || long < 0 {
				continue
			}
			parsed++
			if long == short {
				continue
			}
			nesting[d.name+" "+form.name] = true
			if estLong-estShort < 100 {
				t.Errorf("%s: %s: 100 more items make the tree %d higher, the estimate says %d", d.name, form.name, long-short, estLong-estShort)
			}
		}
		if parsed == 0 {
			t.Errorf("%s: no dialect parses it", form.name)
		}
	}
	if !nesting["sqlite from"] || !nesting["mysql from"] {
		t.Errorf("comma joins do not nest: the comparison shows nothing (%v)", nesting)
	}
	t.Logf("lists that nest: %v", nesting)
}

// pointerHeight is the longest chain of pointers to syntax nodes in a tree
// of Go structs.
func pointerHeight(v reflect.Value) int {
	high := 0
	switch v.Kind() {
	case reflect.Interface:
		if !v.IsNil() {
			return pointerHeight(v.Elem())
		}
	case reflect.Pointer:
		if pkg := v.Type().Elem().PkgPath(); !v.IsNil() && (strings.HasSuffix(pkg, "parser/ast") || strings.HasSuffix(pkg, "rqlite/sql")) {
			return 1 + pointerHeight(v.Elem())
		}
	case reflect.Struct:
		for i := range v.NumField() {
			high = max(high, pointerHeight(v.Field(i)))
		}
	case reflect.Slice:
		for i := range v.Len() {
			high = max(high, pointerHeight(v.Index(i)))
		}
	}
	return high
}

// deepParses are the calls that a parser would recurse too deeply in,
// each with n levels.
func deepParses(fe dialect.Frontend) map[string]func(n int) error {
	parse := func(sql string) error {
		tree, err := fe.Parse(sql)
		if err != nil {
			return err
		}
		// The walks over the tree recurse as well.
		for v, i := reflect.ValueOf(&tree).Elem(), 0; i < v.NumMethod(); i++ {
			if v.Method(i).Type().NumIn() == 0 {
				v.Method(i).Call(nil)
			}
		}
		return nil
	}
	plus := func(n int) string { return "1" + strings.Repeat("+1", n) }
	return map[string]func(n int) error{
		"operators":    func(n int) error { return parse("SELECT " + plus(n)) },
		"postfix":      func(n int) error { return parse("SELECT a" + strings.Repeat(" ISNULL", n)) },
		"set ops":      func(n int) error { return parse("SELECT 1, 2" + strings.Repeat(" UNION SELECT 1, 2", n)) },
		"joins":        func(n int) error { return parse("SELECT 1 FROM t" + strings.Repeat(" CROSS JOIN t", n)) },
		"comma joins":  func(n int) error { return parse("SELECT 1 FROM t" + strings.Repeat(", t", n)) },
		"join group":   func(n int) error { return parse("SELECT 1 FROM (t" + strings.Repeat(", t", n) + ")") },
		"operator run": func(n int) error { return parse("SELECT " + strings.Repeat("+", n) + "1") },
		"open":         func(n int) error { return parse("SELECT " + strings.Repeat("(", n)) },
		"in brackets":  func(n int) error { return parse("SELECT f(1, " + plus(n) + ")") },
		"bracket runs": func(n int) error {
			return parse("SELECT " + strings.Repeat("(", 20) + "1" + strings.Repeat(strings.Repeat("+1", n/20)+")", 20))
		},
		"ProbeExpr": func(n int) error { return fe.ProbeExpr(plus(n) + " = 1") },
		"ProbeJoinItem": func(n int) error {
			return fe.ProbeJoinItem("JOIN t ON " + plus(n) + " = 1")
		},
		"ProbeOrderBy":     func(n int) error { return fe.ProbeOrderBy("ORDER BY " + plus(n)) },
		"ProbeOrderByKey":  func(n int) error { return fe.ProbeOrderByKey(plus(n)) },
		"ProbeGroupBy":     func(n int) error { return fe.ProbeGroupBy("GROUP BY " + plus(n)) },
		"ProbeSetItem":     func(n int) error { return fe.ProbeSetItem("a = " + plus(n)) },
		"ProbeInsertValue": func(n int) error { return fe.ProbeInsertValue(plus(n)) },
	}
}

// A stack overflow ends the process, so the calls run in a child.
func TestFrontend_DeepSQLIsAParseError(t *testing.T) {
	const env = "SQLETCH_TEST_DEEP_SQL"
	if os.Getenv(env) == "" {
		cmd := exec.Command(os.Args[0], "-test.run=^"+t.Name()+"$", "-test.v")
		cmd.Env = append(os.Environ(), env+"=1")
		if out, err := cmd.CombinedOutput(); err != nil || !strings.Contains(string(out), "--- PASS") {
			t.Fatalf("the child process: %v\n%s", err, out[:min(len(out), 3000)])
		}
		return
	}
	for _, d := range depthDialects {
		for name, call := range deepParses(d.frontend) {
			err := call(1_000_000)
			var pe *dialect.ParseError
			if !errors.As(err, &pe) || !strings.Contains(pe.Msg, "nests too deeply") || pe.Pos == 0 {
				t.Errorf("%s: %s: want the depth reported at the token that is too much, got %.200v", d.name, name, err)
			}
			// What the limit lets through may be refused by the parser,
			// but must come back.
			_ = call(dialect.MaxParseDepth - 20)
			_ = call((dialect.MaxParseDepth - 20) / 2)
			_ = call((dialect.MaxParseDepth - 20) / 3)
		}
	}
}

// Long is not deep: lists, and conditions no author writes by hand.
func TestFrontend_LongSQLParses(t *testing.T) {
	many := func(format string, n int) string {
		var b strings.Builder
		for i := range n {
			b.WriteString(strings.ReplaceAll(format, "#", fmt.Sprint(i)))
		}
		return b.String()
	}
	for _, d := range depthDialects {
		for name, sql := range map[string]string{
			"list":       "SELECT 1 FROM t WHERE a IN (1" + many(", #", 50_000) + ")",
			"rows":       "INSERT INTO t (a, b, c) VALUES (1, 2, 3)" + many(", (#, 'x', 1 + 2)", 20_000),
			"columns":    "SELECT 1" + many(", f(a, #) + b AS c#", 2_000) + " FROM t",
			"conditions": "SELECT 1 FROM t WHERE a = 1" + many(" OR a = #", 900),
			"branches":   "SELECT CASE a" + many(" WHEN # THEN 'x'", 1_500) + " END FROM t",
			"operators":  "SELECT 1" + many(" + #", 900),
			"with":       "WITH c AS (SELECT 1 AS x)" + many(", c# AS (SELECT x FROM c)", 1_000) + " SELECT x FROM c",
		} {
			if _, err := d.frontend.Parse(sql); err != nil {
				t.Errorf("%s: %s: %.200v", d.name, name, err)
			}
		}
	}
}
