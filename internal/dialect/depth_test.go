package dialect_test

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"reflect"
	"strings"
	"testing"

	"github.com/moznion/go-sqletch/internal/dialect"
	"github.com/moznion/go-sqletch/internal/dialect/mysql"
	"github.com/moznion/go-sqletch/internal/dialect/postgres"
	"github.com/moznion/go-sqletch/internal/dialect/sqlite"
)

var depthDialects = []struct {
	name     string
	frontend dialect.Frontend
	refusal  string // what a tree that is too deep is refused with
}{
	{"postgres", postgres.Frontend{}, "nests too deeply"},
	{"mysql", mysql.Frontend{}, "nesting depth exceeds maximum"}, // the parser's own limit
	{"sqlite", sqlite.Frontend{}, "longer than 500000 bytes"},
}

// flatIn names the calls of deepParses whose tree does not get deeper in a
// dialect, and those its grammar refuses for another reason.
var flatIn = map[string]bool{
	"postgres comma joins": true, "postgres join group": true,
	"mysql set ops": true, "mysql postfix": true,
}

// slowFrom is the number of levels from which a parser takes quadratic time
// over a chain, which says nothing about its stack.
var slowFrom = map[string]int{"mysql joins": 20_000, "sqlite set ops": 5_000}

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
		"is null":      func(n int) error { return parse("SELECT a" + strings.Repeat(" IS NULL", n)) },
		"set ops":      func(n int) error { return parse("SELECT 1, 2" + strings.Repeat(" UNION SELECT 1, 2", n)) },
		"joins":        func(n int) error { return parse("SELECT 1 FROM t" + strings.Repeat(" CROSS JOIN t", n)) },
		"comma joins":  func(n int) error { return parse("SELECT 1 FROM t" + strings.Repeat(",t", n)) },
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
			t.Fatalf("the child process: %v\n%s", err, out[:min(len(out), 6000)])
		}
		return
	}
	for _, d := range depthDialects {
		for name, call := range deepParses(d.frontend) {
			t.Logf("%s: %s", d.name, name) // names the call that crashed
			most := 1_000_000
			if slow := slowFrom[d.name+" "+name]; slow > 0 && d.name != "sqlite" {
				most = slow // sqlite refuses the million before it parses
			}
			err := call(most)
			var pe *dialect.ParseError
			if !flatIn[d.name+" "+name] && (!errors.As(err, &pe) || !strings.Contains(pe.Msg, d.refusal)) {
				t.Errorf("%s: %s: want %q, got %.200v", d.name, name, d.refusal, err)
			}
			// What the limits let through may be refused by the parser,
			// but must come back. The densest level has one byte.
			for _, n := range []int{499_000, 249_000, 166_000, 33_000, 9_980, 4_990, 3_300} {
				if slow := slowFrom[d.name+" "+name]; slow == 0 || n <= slow {
					_ = call(n)
				}
			}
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
			"set":        "UPDATE t SET a = 1" + many(", c# = c# + 1 + 1", 2_000),
			"group by":   "SELECT 1 FROM t WHERE a = 1 GROUP BY a" + many(", a + b + #", 2_000),
			"order by":   "SELECT 1 FROM t, u ORDER BY a" + many(", a + b + # DESC", 2_000),
			"union":      "SELECT 1 FROM t UNION SELECT 1" + many(", a + b + #", 2_000) + " FROM t",
			"with":       "WITH c AS (SELECT 1 AS x)" + many(", c# AS (SELECT x FROM c)", 1_000) + " SELECT x FROM c",
		} {
			if _, err := d.frontend.Parse(sql); err != nil {
				t.Errorf("%s: %s: %.200v", d.name, name, err)
			}
		}
		// Flat lists behind words that also have another meaning.
		for name, sql := range map[string]string{
			"distinct from": "SELECT 1 IS DISTINCT FROM 2" + strings.Repeat(", 1", 50_000),
			"array":         "SELECT ARRAY[1 IS NOT DISTINCT FROM 2" + strings.Repeat(", true", 50_000) + "]",
			"trim":          "SELECT trim(both 'x' FROM a" + strings.Repeat(", 1", 50_000) + ")",
			"minus":         "SELECT 1" + strings.Repeat(", minus", 50_000) + " FROM t",
			"t.minus":       "SELECT 1" + strings.Repeat(", t.minus", 50_000) + " FROM t",
			"t.union":       "SELECT 1" + strings.Repeat(", t.union", 50_000) + " FROM t",
			"s.union()":     "SELECT 1" + strings.Repeat(", s.union(1)", 50_000) + " FROM t",
			"as union":      "SELECT 1" + strings.Repeat(", 1 AS union", 50_000) + " FROM t",
			"from":          "SELECT 1 FROM t" + strings.Repeat(", t", 50_000),
		} {
			if !longFlat[d.name+" "+name] {
				continue
			}
			if _, err := d.frontend.Parse(sql); err != nil {
				t.Errorf("%s: %s: %.200v", d.name, name, err)
			}
		}
	}
}

// longFlat holds the lists that each dialect has (MySQL has no IS DISTINCT
// FROM, and its parser limits the joins of a FROM list).
var longFlat = map[string]bool{
	"postgres distinct from": true, "postgres array": true, "postgres trim": true, "postgres minus": true,
	"postgres t.minus": true, "postgres t.union": true, "postgres as union": true, "postgres s.union()": true, "postgres from": true,
	"mysql minus": true, "mysql t.minus": true, "mysql t.union": true,
	"sqlite distinct from": true, "sqlite minus": true, "sqlite t.minus": true, "sqlite from": true,
}
