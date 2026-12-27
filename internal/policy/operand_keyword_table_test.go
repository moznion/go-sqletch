package policy

import (
	"sort"
	"strings"
	"testing"

	"github.com/moznion/go-sqletch/internal/diagnostics"
	"github.com/moznion/go-sqletch/internal/dialect"
	"github.com/moznion/go-sqletch/internal/dialect/mysql"
	"github.com/moznion/go-sqletch/internal/dialect/sqlite"
	"github.com/moznion/go-sqletch/internal/template"
)

// operandKeywords is the test's own list of the word operators that take
// an operand to their right. It is written out, not read from
// infixOperandKeywords: a table entry switched off must fail here.
var operandKeywords = []string{
	"IS", "IN", "LIKE", "ILIKE", "GLOB", "MATCH", "REGEXP", "RLIKE", "BETWEEN",
	"SIMILAR", "ESCAPE", "COLLATE", "ANY", "ALL", "SOME", "OVERLAPS", "DIV",
	"MOD", "XOR", "INTERVAL", "BINARY", "FROM", "TO",
}

// The two lists name the same words, so a word added to the table gets a
// case below.
func TestOperandKeywords_ListMatchesTable(t *testing.T) {
	var table []string
	for k, on := range infixOperandKeywords {
		if on {
			table = append(table, k)
		}
	}
	sort.Strings(table)
	list := append([]string(nil), operandKeywords...)
	sort.Strings(list)
	if len(table) != len(list) {
		t.Fatalf("table has %d words, the test lists %d:\n%v\n%v", len(table), len(list), table, list)
	}
	for i := range table {
		if table[i] != list[i] {
			t.Fatalf("table and test list differ at %q / %q", table[i], list[i])
		}
	}
}

// After each word operator the next word is an operand. `offset` is a
// legal bare column on MySQL and SQLite, so `a LIKE offset OR b` holds a
// depth-0 OR after it. Reading `offset` as the end of the clause there
// hides the OR, the conjunct is woven without parentheses, and the OR
// arm returns every tenant's rows. One case per word and scanner: the
// WHERE reader and the join-ON reader.
func TestOperandKeywords_KeywordColumnAfterEachDoesNotEndTheClause(t *testing.T) {
	profiles := []struct {
		name string
		prof dialect.LexerProfile
	}{{"mysql", mysql.Profile{}}, {"sqlite", sqlite.Profile{}}}
	for _, p := range profiles {
		if dialect.ClauseKeywordIsReserved(p.prof, "OFFSET") {
			t.Fatalf("%s: OFFSET is reserved, so it cannot stand for a keyword-named column here", p.name)
		}
		for _, kw := range operandKeywords {
			t.Run(p.name+"/"+kw, func(t *testing.T) {
				scan := func(src string) *template.QueryTemplate {
					f, diags := template.NewScanner(p.prof).ScanFile("t.sql", []byte(src))
					if diagnostics.HasErrors(diags) || len(f.Queries) != 1 {
						t.Fatalf("scan: %+v", diags)
					}
					return f.Queries[0]
				}
				q := scan("-- name: Q :many\nSELECT o.id FROM orders o WHERE o.a " + kw + " offset OR o.b = 1\n")
				if cs := whereClause(p.prof, q); !cs.lexOK || !cs.hasOR {
					t.Errorf("WHERE: the OR after `%s offset` is not seen (lexOK=%v hasOR=%v)", kw, cs.lexOK, cs.hasOR)
				}

				src := "-- name: Q :many\nSELECT o.id FROM acc a LEFT JOIN orders o ON o.a " + kw + " offset OR o.b = 1\n"
				res := joinOn(p.prof, scan(src), strings.Index(src, "orders o ON"), dialect.JoinLeft)
				if !res.found || !res.cs.lexOK || !res.cs.hasOR {
					t.Errorf("ON: the OR after `%s offset` is not seen (found=%v lexOK=%v hasOR=%v)", kw, res.found, res.cs.lexOK, res.cs.hasOR)
				}
			})
		}
	}
}
