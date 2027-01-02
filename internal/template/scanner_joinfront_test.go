package template

import (
	"strings"
	"testing"

	"github.com/moznion/go-sqletch/internal/diagnostics"
	"github.com/moznion/go-sqletch/internal/dialect"
	"github.com/moznion/go-sqletch/internal/dialect/mysql"
	"github.com/moznion/go-sqletch/internal/dialect/postgres"
)

// The front half of a guarded join's anchoring: the text before the
// marker must not wait for a join, and the body must start one. What the
// engines do with the refused layouts is cli.TestReachableShapes_*.
func TestScan_JoinFront(t *testing.T) {
	const on = " v ON v.id = t.id AND v.x = :x\n@endif\n"
	block := func(front, body string) string {
		return "-- name: Q :many\nSELECT t.id FROM " + front + "\n@if-present(x)\n" + body + on + "WHERE t.id = 1;"
	}
	for _, tt := range []struct {
		name     string
		profiles []dialect.LexerProfile
		src      string
		refused  bool
	}{
		{"LEFT", tailAll, block("t LEFT", "JOIN"), true},
		{"lower-case left outer", tailAll, block("t left outer", "JOIN"), true},
		{"INNER", tailAll, block("t INNER", "JOIN"), true},
		{"RIGHT", tailAll, block("t RIGHT", "JOIN"), true},
		{"CROSS", tailAll, block("t CROSS", "JOIN"), true},
		{"NATURAL", tailAll, block("t NATURAL", "LEFT JOIN"), true},
		{"AS", tailAll, block("t AS", "LEFT JOIN"), true},
		{"a comment behind the word", tailAll, block("t LEFT -- note\n/* note */", "JOIN"), true},
		{"behind another block", tailAll, "-- name: Q :many\nSELECT t.id FROM t LEFT\n@if-present(y)\nJOIN u ON u.id = :y\n@endif\n@if-present(x)\nJOIN" + on, true},
		{"@when block", tailAll, "-- name: Q :many\nSELECT t.id FROM t LEFT @when(m = 'a') JOIN v ON v.id = t.id @end WHERE t.id = 1;", true},
		{"a table named as in front", tailAll, block("public.as LEFT", "JOIN"), true},
		{"a column named as in front", tailAll, block("t JOIN u ON t.id = u.as LEFT", "JOIN"), true},
		{"an operator", tailAll, block("t JOIN u ON t.id =", "LEFT JOIN"), true},
		{"a product", tailAll, block("t JOIN u ON t.id = u.id *", "LEFT JOIN"), true},
		{"a product behind IS DISTINCT FROM", tailSQLite, block("t JOIN u ON t.id IS DISTINCT FROM u.id *", "LEFT JOIN"), true},
		{"AND", tailAll, block("t JOIN u ON t.id = u.id AND", "LEFT JOIN"), true},
		{"COLLATE", tailAll, block("t JOIN u ON t.id = u.id COLLATE", "LEFT JOIN"), true},
		{"INDEXED BY", tailSQLite, block("t INDEXED BY", "LEFT JOIN"), true},
		{"LIKE", tailAll, block("t JOIN u ON t.id LIKE", "LEFT JOIN"), true},
		{"NOT LIKE", tailSQLite, block("t JOIN u ON t.id NOT LIKE", "LEFT JOIN"), true},
		{"LIKE behind a column named not", tailSQLite, block("t JOIN u ON u.not LIKE", "LEFT JOIN"), true},
		{"GLOB", tailSQLite, block("t JOIN u ON t.id glob", "LEFT JOIN"), true},
		{"REGEXP", tailSQLite, block("t JOIN u ON t.id REGEXP", "LEFT JOIN"), true},
		{"MATCH", tailSQLite, block("t JOIN u ON t.id MATCH", "LEFT JOIN"), true},
		{"ESCAPE", tailSQLite, block("t JOIN u ON t.id LIKE 'a' ESCAPE", "LEFT JOIN"), true},
		{"LIKE behind a relation in parentheses", tailSQLite, block("t JOIN (SELECT 1 FROM u) AS u ON t.id LIKE", "LEFT JOIN"), true},
		{"a column named like in front", tailSQLite, block("t JOIN u ON t.id = like LEFT", "JOIN"), true},
		{"a negated column named match in front", tailSQLite, block("t JOIN u ON NOT match LEFT", "JOIN"), true},
		{"LIKE a column named like in front", tailSQLite, block("t JOIN u ON t.id LIKE like LEFT", "JOIN"), true},
		{"an alias named match in front", tailPG, block("t match LEFT", "JOIN"), true},
		{"an alias named match behind a comma", tailPG, block("t JOIN u ON t.id = u.id, w match LEFT", "JOIN"), true},
		{"an alias named glob behind a derived table", tailPG, block("(SELECT 1 FROM t JOIN u ON true) glob LEFT", "JOIN"), true},
		{"a comma", tailAll, block("t,", "LEFT JOIN"), true},
		{"a relation named indexed", tailPG, block("indexed by LEFT", "JOIN"), true},
		{"a relation named indexed behind ONLY", tailPG, block("ONLY indexed by LEFT", "JOIN"), true},
		{"INDEXED BY behind an alias named only", tailSQLite, block("t AS only INDEXED BY", "LEFT JOIN"), true},
		{"INDEXED BY behind a bare alias named only", tailSQLite, block("t only INDEXED BY", "LEFT JOIN"), true},
		{"an alias named by behind ONLY indexed", tailPG, block("ONLY indexed by", "JOIN"), true}, // as on SQLite
		{"a relation named indexed behind JOIN ONLY", tailPG, block("t JOIN ONLY indexed by LEFT", "JOIN"), true},
		{"a relation named indexed behind a comma and ONLY", tailPG, block("t, ONLY indexed by LEFT", "JOIN"), true},
		{"a relation named indexed behind a schema", tailPG, block("t JOIN public.indexed by LEFT", "JOIN"), true},
		{"body: AS alias", tailAll, block("t", "AS a JOIN"), true},
		{"body: alias", tailAll, block("t", "a JOIN"), true},
		{"body: quoted alias spelled JOIN", tailPG, block("t", `"JOIN" JOIN`), true},
		{"body: call arguments", tailAll, block("t", "(1) JOIN"), true},
		{"body: schema", tailAll, block("t", ".s JOIN"), true},
		{"body: TABLESAMPLE", tailPG, block("t", "TABLESAMPLE SYSTEM (1) JOIN"), true},
		{"body: PARTITION", tailMySQL, block("t", "PARTITION (p0) JOIN"), true},

		{"plain", tailAll, block("t", "JOIN"), false},
		{"an alias AS by behind ONLY indexed", tailPG, block("ONLY indexed AS by", "JOIN"), false},
		{"alias in front", tailAll, block("t AS a", "LEFT OUTER JOIN"), false},
		{"table spelled LEFT behind a schema", tailSQLite, block("main.left", "JOIN"), false},
		{"alias spelled LEFT behind AS", tailSQLite, block("t AS left", "JOIN"), false},
		{"index spelled LEFT behind AS only", tailSQLite, block("t AS only INDEXED BY left", "JOIN"), false},
		{"index spelled LEFT behind an alias only", tailSQLite, block("t only INDEXED BY left", "JOIN"), false},
		{"index spelled LEFT behind a quoted name and only", tailSQLite, block(`"t" only INDEXED BY left`, "JOIN"), false},
		{"index spelled LEFT of a table named only behind a schema", tailSQLite, block("main.only INDEXED BY left", "JOIN"), false},
		{"index spelled LEFT", tailSQLite, block("t INDEXED BY left", "JOIN"), false},
		{"index spelled LEFT behind an alias", tailSQLite, block("t AS a indexed /* i */ by left", "LEFT JOIN"), false},
		{"bare column spelled LEFT", tailSQLite, block("t JOIN u ON t.id = left", "JOIN"), false},
		{"negated column spelled LEFT", tailSQLite, block("t JOIN u ON t.id = NOT left", "JOIN"), false},
		{"bare column spelled LEFT behind AND", tailSQLite, block("t JOIN u ON t.id = u.id AND left", "JOIN"), false},
		{"collation spelled LEFT", tailSQLite, block("t JOIN u ON t.id = u.id COLLATE left", "JOIN"), false},
		{"type spelled LEFT", tailPG, block("t JOIN u ON t.id = u.id::left", "JOIN"), false},
		{"user variable spelled LEFT", tailMySQL, block("t JOIN u ON t.id = @left", "JOIN"), false},
		{"column named and", tailAll, block("t JOIN u ON t.id = u.and", "LEFT JOIN"), false},
		{"product with a column spelled LEFT", tailSQLite, block("t JOIN u ON t.id = u.id * left", "JOIN"), false},
		{"LIKE a column spelled LEFT", tailSQLite, block("t JOIN u ON t.id LIKE left", "JOIN"), false},
		{"NOT LIKE a column spelled LEFT", tailSQLite, block("t JOIN u ON t.id NOT LIKE left", "JOIN"), false},
		{"GLOB a column spelled LEFT", tailSQLite, block("t JOIN u ON t.id GLOB left", "JOIN"), false},
		{"REGEXP a column spelled LEFT", tailSQLite, block("t JOIN u ON t.id REGEXP left", "JOIN"), false},
		{"MATCH a column spelled LEFT", tailSQLite, block("t JOIN u ON t.id MATCH left", "JOIN"), false},
		{"ESCAPE a column spelled LEFT", tailSQLite, block("t JOIN u ON t.id LIKE 'a' ESCAPE left", "JOIN"), false},
		{"a column named like", tailSQLite, block("t JOIN u ON t.id = like", "LEFT JOIN"), false},
		{"LIKE a column named like", tailSQLite, block("t JOIN u ON t.id LIKE like", "LEFT JOIN"), false},
		{"a negated column named glob", tailSQLite, block("t JOIN u ON NOT glob", "LEFT JOIN"), false},
		{"an alias named match", tailPG, block("t match", "LEFT JOIN"), false},
		{"a column named match", tailPG, block("t JOIN u ON t.id = match", "LEFT JOIN"), false},
		{"an alias named glob", []dialect.LexerProfile{postgres.Profile{}, mysql.Profile{}}, block("t JOIN u ON t.id = u.id JOIN w glob", "LEFT JOIN"), false},
		{"descendants marker behind a comma", tailPG, block("t JOIN u ON t.id = u.id, w *", "LEFT JOIN"), false},
		{"descendants marker", tailPG, block("t *", "LEFT JOIN"), false},
		{"descendants marker behind a join", tailPG, block("t JOIN u ON t.id = u.id CROSS JOIN public.w *", "LEFT JOIN"), false},
		{"quoted alias spelled LEFT", tailPG, block(`t "LEFT"`, "JOIN"), false},
		{"column spelled LEFT", tailAll, block("t JOIN u ON t.id = u.left", "JOIN"), false},
		{"alias FULL", tailMySQL, block("t full", "JOIN"), false},
		{"INNER JOIN", tailAll, block("t", "INNER JOIN"), false},
		{"comments first", tailAll, block("t -- left", "/* left */ -- note\njoin"), false},
		{"index hint first", tailMySQL, block("t", "FORCE INDEX (i) JOIN"), false},
		{"INDEXED BY first", tailSQLite, block("t", "INDEXED BY i JOIN"), false},
		{"STRAIGHT_JOIN", tailMySQL, block("t", "STRAIGHT_JOIN"), false},
		{"a parenthesized join in front", tailAll, block("(t JOIN u ON u.id = t.id)", "JOIN"), false},
	} {
		for _, p := range tt.profiles {
			t.Run(tt.name+"/"+profileName(p), func(t *testing.T) {
				_, diags := NewScanner(p).ScanFile("test.sql", []byte(tt.src))
				if tt.refused && (len(diags) != 1 || diags[0].Code != diagnostics.CodeConjunctNeedsAnd) {
					t.Errorf("want one %s, got %+v\n%s", diagnostics.CodeConjunctNeedsAnd, diags, tt.src)
				}
				if !tt.refused && len(diags) != 0 {
					t.Errorf("unexpected diagnostics:\n%s", renderAll(diags, tt.src))
				}
			})
		}
	}
}

// oneTextProfile fails when the lexer is given another copy of the text.
type oneTextProfile struct {
	dialect.LexerProfile
	t     *testing.T
	first *byte
}

func (p *oneTextProfile) NextToken(src []byte, pos int) (dialect.Token, error) {
	if p.first == nil {
		p.first = &src[0]
	} else if p.first != &src[0] {
		p.t.Fatalf("the token at %d is read from a new copy of the text", pos)
	}
	return p.LexerProfile.NextToken(src, pos)
}

// Copying the text for every token makes the scan quadratic.
func TestSignificantTokens_ReadOneCopy(t *testing.T) {
	fs := &fileScan{profile: &oneTextProfile{LexerProfile: postgres.Profile{}, t: t}}
	if got := len(fs.significantTokens("SELECT " + strings.Repeat("c, ", 100) + "1 FROM t")); got != 204 {
		t.Errorf("%d tokens, want 204", got)
	}
}
