package template_test

import (
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/ncruces/go-sqlite3"
	pg_query "github.com/pganalyze/pg_query_go/v6"
	"github.com/pingcap/tidb/pkg/parser"
	"github.com/pingcap/tidb/pkg/parser/format"
	_ "github.com/pingcap/tidb/pkg/parser/test_driver"

	"github.com/moznion/go-sqletch/internal/diagnostics"
	"github.com/moznion/go-sqletch/internal/dialect"
	"github.com/moznion/go-sqletch/internal/dialect/mysql"
	"github.com/moznion/go-sqletch/internal/dialect/postgres"
	"github.com/moznion/go-sqletch/internal/dialect/sqlite"
	"github.com/moznion/go-sqletch/internal/template"
)

// prefixWords are the texts tried in front of a quote: every name of one
// or two letters, and the names and spellings that engines treat apart.
func prefixWords() []string {
	const letters = "abcdefghijklmnopqrstuvwxyz_"
	out := []string{"t.x", "_utf8mb4", "_latin1", "_binary", "_UTF8MB4", "date", "nchar", "u&", "U&", "u &", "x&", "uu&", "xxx", "`x`"}
	for _, a := range letters {
		out = append(out, string(a), strings.ToUpper(string(a)))
		for _, b := range letters {
			out = append(out, string([]rune{a, b}))
		}
	}
	return out
}

// quotedTexts are valid as the body of every prefixed literal, except
// for 41 in a bit string, which 11 covers.
var quotedTexts = []string{"'41'", "'11'", `"41"`, `"11"`, "&'41'", `&"41"`, "& '41'"}

// checkLiteralPrefixes compares, for every word and quoted text, whether
// a template in which only a construct's edge separates the two is
// refused with whether the engine reads the two texts differently
// composed directly and with a blank in between. read returns what the
// engine makes of an expression.
func checkLiteralPrefixes(t *testing.T, p dialect.LexerProfile, read func(expr string) string) {
	t.Helper()
	joined := map[string]bool{}
	for _, w := range prefixWords() {
		for _, quoted := range quotedTexts {
			if strings.HasSuffix(w, "&") && strings.HasPrefix(quoted, "&") {
				continue // two operators, no literal
			}
			src := "-- name: Q :many\nSELECT @choose(m)@case(a)" + w + " @case(b)(1)@end" + quoted + " FROM t\n"
			_, diags := template.NewScanner(p).ScanFile("q.sql", []byte(src))
			refused := slices.ContainsFunc(diags, func(d diagnostics.Diagnostic) bool {
				return d.Code == diagnostics.CodeConstructGrammar && strings.Contains(d.Message, "some shape of this query joins")
			})
			direct, apart := read(w+quoted), read(w+" "+quoted)
			if direct != apart {
				joined[strings.ToLower(w)+quoted[:strings.IndexAny(quoted, `'"`)+1]] = true
			}
			if refused != (direct != apart) {
				t.Errorf("%T: %s%s: refused = %v, but the engine reads\n%s\ndirectly and\n%s\nwith a blank", p, w, quoted, refused, direct, apart)
			}
		}
	}
	if len(joined) == 0 {
		t.Errorf("%T: the engine joins no prefix: the comparison shows nothing", p)
	}
	t.Logf("%T: prefixes of the engine: %v", p, slices.Sorted(func(yield func(string) bool) {
		for k := range joined {
			if !yield(k) {
				return
			}
		}
	}))
}

// touchingLefts are expressions (and names, for what they can become) that
// a @case body can end with; touchingRights are texts behind its @end.
var (
	touchingLefts = []string{"r", "R1", "r$", "_", "é", "d.x", "a.1", "`q`.1", "1", "1.", "1.5", ".5", "1e5", "1e+5", "1.e5", "1.5e5", "1e", "1.5e", "0", "0e",
		"0x", "0x1F", "0b1", "0o7", "1_0", "1$", "(r)", "'s'", `"q"`, "$", "$$s$$", "$t$s$t$", "x'41'", "B'1'", "E's'", "a[1]", "@v", "@@v", "r/**/"}
	touchingRights = []string{"AND", "END", "ELSE", "e5", "E5", "x", "_a", "é", "$b", "$1", "$$x$$", "1", "5x", ".5", ".x", "'t'", `"t"`, "`t`",
		"[1]", "(1)", ",1", ";", "::text", "*1", "/1", "/**/", "--\n", "-1", "+1", "=1", "<1", "|1", "||1", "&1", "!=1", "#x", "@v", "%1", "^1", "0x1F",
		"1e5", "->>'$'", "\ufeffAND", "\u00a0AND", "\fAND"}
)

// checkTouchingTexts compares, for every pair, whether the template is
// refused with whether the engine reads the two texts differently
// composed directly and with a blank in between.
func checkTouchingTexts(t *testing.T, p dialect.LexerProfile, read func(expr string) string, exempt func(left, right string) bool) {
	t.Helper()
	judged, refusals := 0, 0
	for _, l := range touchingLefts {
		for _, r := range touchingRights {
			src := "-- name: Q :many\nSELECT @choose(m)@case(a)" + l + " @case(b)(1)@end" + r + " FROM t\n"
			_, diags := template.NewScanner(p).ScanFile("q.sql", []byte(src))
			refused := slices.ContainsFunc(diags, func(d diagnostics.Diagnostic) bool {
				return d.Code == diagnostics.CodeConstructGrammar && strings.Contains(d.Message, "some shape of this query joins")
			})
			if !refused && diagnostics.HasErrors(diags) || exempt != nil && exempt(l, r) {
				continue
			}
			direct, apart := read(l+r), read(l+" "+r)
			if direct == "refused" && apart == "refused" {
				continue
			}
			judged++
			if refused {
				refusals++
			}
			if refused != (direct != apart) {
				t.Errorf("%T: %q behind %q: refused = %v, but the engine reads\n%s\ndirectly and\n%s\nwith a blank", p, r, l, refused, direct, apart)
			}
		}
	}
	t.Logf("%T: %d pairs judged, %d refused", p, judged, refusals)
	if judged < 200 || refusals < 50 {
		t.Errorf("%T: only %d pairs were judged and %d refused", p, judged, refusals)
	}
}

func TestScan_TouchingTexts_Postgres(t *testing.T) {
	checkTouchingTexts(t, postgres.Profile{}, pgReading, nil)
}

func TestScan_TouchingTexts_MySQLParser(t *testing.T) {
	checkTouchingTexts(t, mysql.Profile{}, tidbReading, nil)
}

func TestScan_TouchingTexts_SQLite(t *testing.T) {
	conn, err := sqlite3.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()
	if err := conn.Exec("CREATE TABLE t (r, R1, r$, _, é, x, q)"); err != nil {
		t.Fatal(err)
	}
	// The byte code tells the two statements apart. `$…` and `@…` are
	// engine variables, which no template may hold.
	checkTouchingTexts(t, sqlite.Profile{}, func(expr string) string {
		stmt, _, err := conn.Prepare("EXPLAIN SELECT " + expr + " FROM t AS d")
		if err != nil {
			return "refused"
		}
		defer func() { _ = stmt.Close() }()
		var b strings.Builder
		for stmt.Step() {
			for i := 1; i < stmt.ColumnCount(); i++ {
				b.WriteString(stmt.ColumnText(i) + " ")
			}
			b.WriteByte('\n')
		}
		if err := stmt.Err(); err != nil {
			t.Fatal(err)
		}
		return b.String()
	}, func(l, _ string) bool { return l[0] == '$' || l[0] == '@' })
}

// pgReading is the token list of PostgreSQL's own scanner.
func pgReading(expr string) string {
	res, err := pg_query.Scan(expr)
	if err != nil {
		return "refused"
	}
	var b strings.Builder
	for _, tok := range res.Tokens {
		fmt.Fprintf(&b, "%s %s|", tok.Token, expr[tok.Start:tok.End])
	}
	return b.String()
}

func TestScan_LiteralPrefixAcrossAConstruct_Postgres(t *testing.T) {
	checkLiteralPrefixes(t, postgres.Profile{}, pgReading)
}

// tidbReading is what the parser that sqletch reads MySQL with makes of
// expr.
func tidbReading(expr string) string {
	stmts, _, err := parser.New().Parse("SELECT "+expr+" FROM t", "", "")
	if err != nil {
		return "refused"
	}
	var b strings.Builder
	if err := stmts[0].Restore(format.NewRestoreCtx(format.DefaultRestoreFlags, &b)); err != nil {
		return err.Error()
	}
	return b.String()
}

// The MySQL server judges the same list in the devdb suite.
func TestScan_LiteralPrefixAcrossAConstruct_MySQLParser(t *testing.T) {
	checkLiteralPrefixes(t, mysql.Profile{}, tidbReading)
}

func TestScan_LiteralPrefixAcrossAConstruct_SQLite(t *testing.T) {
	conn, err := sqlite3.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()
	checkLiteralPrefixes(t, sqlite.Profile{}, func(expr string) string {
		stmt, _, err := conn.Prepare(engineQuery(expr))
		if err != nil {
			return "refused"
		}
		defer func() { _ = stmt.Close() }()
		if !stmt.Step() {
			t.Fatalf("%s: no row: %v", expr, stmt.Err())
		}
		return fmt.Sprintf("%v %q", stmt.ColumnType(0), stmt.ColumnText(0))
	})
}

// engineQuery selects expr from a row whose columns are the names that
// expr can start with, each with the value 7.
func engineQuery(expr string) string {
	end := strings.IndexAny(expr, "& '\"")
	name := strings.Trim(strings.TrimPrefix(expr[:end], "t."), "`")
	return "SELECT " + expr + " FROM (SELECT 7 AS `" + name + "`) AS t"
}
