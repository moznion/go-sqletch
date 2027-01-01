package dialect_test

import (
	"errors"
	"fmt"
	"math/rand/v2"
	"os"
	"os/exec"
	"strings"
	"testing"

	pg_query "github.com/pganalyze/pg_query_go/v6"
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
		switch rng.IntN(9) {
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

// deepParses are the calls that a parser would recurse too deeply in,
// each with n levels.
func deepParses(fe dialect.Frontend) map[string]func(n int) error {
	parse := func(sql string) error { _, err := fe.Parse(sql); return err }
	plus := func(n int) string { return "1" + strings.Repeat("+1", n) }
	return map[string]func(n int) error{
		"operators":   func(n int) error { return parse("SELECT " + plus(n)) },
		"postfix":     func(n int) error { return parse("SELECT a" + strings.Repeat(" ISNULL", n)) },
		"set ops":     func(n int) error { return parse("SELECT 1, 2" + strings.Repeat(" UNION SELECT 1, 2", n)) },
		"joins":       func(n int) error { return parse("SELECT 1 FROM t" + strings.Repeat(" CROSS JOIN t", n)) },
		"in brackets": func(n int) error { return parse("SELECT f(1, " + plus(n) + ")") },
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
			err := call(60_000)
			var pe *dialect.ParseError
			if !errors.As(err, &pe) || !strings.Contains(pe.Msg, "nests too deeply") || pe.Pos == 0 {
				t.Errorf("%s: %s: want the depth reported at the token that is too much, got %.200v", d.name, name, err)
			}
			// What the limit lets through may be refused by the parser,
			// but must come back.
			_ = call(dialect.MaxParseDepth - 20)
			_ = call((dialect.MaxParseDepth - 20) / 2)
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
