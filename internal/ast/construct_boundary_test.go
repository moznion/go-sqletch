package ast

import (
	"regexp"
	"strings"
	"testing"

	"github.com/moznion/go-sqletch/internal/diagnostics"
	"github.com/moznion/go-sqletch/internal/dialect"
	"github.com/moznion/go-sqletch/internal/dialect/mysql"
	"github.com/moznion/go-sqletch/internal/dialect/postgres"
	"github.com/moznion/go-sqletch/internal/dialect/sqlite"
	"github.com/moznion/go-sqletch/internal/template"
)

// boundaryShapes renders q in every possible combination of guards, cases,
// one-key and default orders, @in arities and tree emptiness.
func boundaryShapes(t *testing.T, p dialect.LexerProfile, q *template.QueryTemplate) []Rendering {
	t.Helper()
	sels := []CaseSelection{{}}
	orders := []OrderSelection{nil}
	ins := []InSelection{nil}
	trees := []TreeSelection{nil}
	chooses := 0
	for _, it := range q.Items {
		switch v := it.(type) {
		case *template.Choose:
			var next []CaseSelection
			for _, s := range sels {
				for o := range maxOrdinal(v) {
					c := CaseSelection{chooses: o}
					for k, x := range s {
						c[k] = x
					}
					next = append(next, c)
				}
			}
			sels = next
			chooses++
		case *template.OrderBy:
			orders = []OrderSelection{{[]uint8{}}}
			for k := range v.Keys {
				orders = append(orders, OrderSelection{{uint8(k) << 1}}, OrderSelection{{uint8(k)<<1 | 1}})
			}
		case *template.InExpr:
			ins = []InSelection{{1}, {0}}
		case *template.FilterTree:
			trees = []TreeSelection{{1}, {0}}
		}
	}
	var out []Rendering
	for mask := range uint64(1) << len(q.GuardAtoms) {
		if !GuardsPossible(q, mask) {
			continue
		}
		active := func(v *template.IfPresent) bool {
			for _, g := range v.Guards {
				for i, a := range q.GuardAtoms {
					if a == g && mask&(1<<i) == 0 {
						return false
					}
				}
			}
			return true
		}
		for _, s := range sels {
			for _, o := range orders {
				for _, n := range ins {
					for _, tr := range trees {
						r, err := renderCore(p, q, active, s, o, n, tr)
						if err != nil {
							t.Fatal(err)
						}
						out = append(out, r)
					}
				}
			}
		}
	}
	return out
}

// seams are texts that an engine reads as other tokens than the profile,
// or refuses, when the edge of a construct lies inside. Each states a rule
// of the engine's lexer: what may follow a number or a placeholder, and
// which letters open a literal with the quote behind them.
var seams = map[string][]*regexp.Regexp{
	"postgres": {
		regexp.MustCompile(`[0-9]\.?[A-Za-z_\x{80}-\x{10FFFF}]`),
		regexp.MustCompile(`[0-9][eE][0-9]+\$`),
		regexp.MustCompile(`\b[bnxBNX]'`),
	},
	"mysql": {
		regexp.MustCompile(`\?[0-9A-Za-z_$\x{80}-\x{10FFFF}]`),
		regexp.MustCompile(`\.[0-9]*[eE][^-+0-9]`),
		regexp.MustCompile("[A-Za-z_$`]\\.[0-9]+[.A-Za-z_$\\x{80}-\\x{10FFFF}]"),
		regexp.MustCompile("[A-Za-z_$`]\\.[0-9]"),
		regexp.MustCompile(`\b[bnxBNX]'`),
	},
	"sqlite": {
		regexp.MustCompile(`[0-9]\.?[A-Za-z_$\x{80}-\x{10FFFF}]`),
	},
}

// joinedTokens says where r holds a token that no piece of the template
// holds: the rendering lexed whole against its segments lexed one by
// one ("" when they agree), and the seams of the engine.
func joinedTokens(engine string, p dialect.LexerProfile, r Rendering) string {
	var pieces []string
	for _, s := range r.Map.segs {
		toks, ok := lexTexts(p, r.SQL[s.ROff:s.ROff+s.RLen])
		if !ok {
			return "a segment does not lex"
		}
		for _, tok := range toks {
			if tok == " " && len(pieces) > 0 && pieces[len(pieces)-1] == " " {
				continue
			}
			pieces = append(pieces, tok)
		}
	}
	whole, ok := lexTexts(p, r.SQL)
	if !ok {
		return "the rendering does not lex"
	}
	if strings.Join(whole, "\x00") != strings.Join(pieces, "\x00") {
		return "tokens " + strings.Join(whole, "|") + ", want " + strings.Join(pieces, "|")
	}
	for _, s := range r.Map.segs {
		if s.ROff == 0 || s.ROff >= len(r.SQL) || strings.ContainsAny(r.SQL[s.ROff-1:s.ROff+1], " \n") {
			continue // no seam holds white space
		}
		for _, re := range seams[engine] {
			for from := max(0, s.ROff-8); from < s.ROff; from++ {
				if m := re.FindStringIndex(r.SQL[from:min(s.ROff+3, len(r.SQL))]); m != nil && from+m[0] < s.ROff && s.ROff < from+m[1] {
					return "the engine joins " + r.SQL[from+m[0]:from+m[1]]
				}
			}
		}
	}
	return ""
}

func boundaryOnly(diags []diagnostics.Diagnostic) bool {
	for _, d := range diags {
		if d.Code != diagnostics.CodeConstructGrammar || !strings.Contains(d.Message, "some shape of this query joins") {
			return false
		}
	}
	return true
}

// In every shape of an accepted template the composed text has the
// tokens of its pieces: no token is made of the text on both sides of a
// construct. Judged over the texts that can touch each construct.
func TestRender_ConstructsMoveNoTokenBoundary(t *testing.T) {
	lefts := []string{"r", "1", "1.", "1.5", "1e5", "d.1", "1e", ":s", "'s'", "E's'", "E's'\n", "x", "$", "-", "/", "<", "(r)", "\"q\"", "r ", "r/**/", "r--\n", "a.", "r AND"}
	rights := []string{"", ";", "AND d.u = 1", " AND d.u = 1", "END", "+1", "$b", "/**/AND d.u = 1", "LEFT JOIN u ON u.id = 1", "ORDER BY d.id",
		"\nORDER BY d.id", "\ufeffAND d.u = 1", "\ufeffORDER BY d.id", "LIMIT 5", " LIMIT 5", ",d.z", "AS n FROM d", " AS n FROM d", "- 1 FROM d", "-1 FROM d", "* 2 FROM d", "1 FROM d",
		"'t' FROM d", "\n'\\' FROM d", ".5 FROM d", "$x$ FROM d", "(1) FROM d", "::text FROM d", ":s FROM d"}
	bodies := []string{"d.x", "1.5", "d.1", "1 -", "(d.x)", "1", ":q", "'b'", "E'b'", "d.x -- c\n"}
	const b, l, r = "<B>", "<L>", "<R>"
	guards := []string{
		"@if-present(q)AND d.t = " + b + "@endif",
		"@when(m = 1) AND " + b + " @end",
		"@if-present(q)AND d.t = " + b + "@endif@if-present(w)AND d.v = :w@endif",
		"@if-present(q)AND d.t = " + b + "@endif@order-by(o)@key(k)d.id@end",
		"@if-present(q)AND d.t = " + b + "@endif \n@if-present(w)AND d.v = :w@endif",
		"@if-present(q)AND d.t = " + b + "@endif@if-present(q)AND d.v = (:q)@endif",
		"@if-present(q)AND d.t = (:q)@endif@if-present(q, w)AND d.v = " + b + "@endif@if-present(w)AND d.v = (:w)@endif",
		"@when(m = 1)AND " + b + " @end@when(m != 2)AND (d.t = 1)@end",
		"@when(m != 1)AND " + b + " @end@when(m = 2)AND (d.t = 1)@end@when(m != 2)AND (d.t = 2)@end",
		"@when(m = true)AND (d.t = 1)@end@when(m = false)AND " + b + " @end@when(m = true)AND (d.t = 2)@end",
		"@in(:ids)",
		"@order-by(o)@key(k)" + b + "@end",
		"@order-by(o)@key(k)" + b + "@default ORDER BY d.y@end",
		"@order-by(o)@key(k)(d.x)@default ORDER BY " + b + "@end",
		"@choose(c)@case(a)ORDER BY " + b + "@default@end",
	}
	var forms []string
	for _, g := range guards {
		forms = append(forms, "SELECT d.id FROM d WHERE d.s = "+l+g+r)
	}
	forms = append(forms,
		"SELECT "+l+"@choose(c)@case(a)"+b+"@case(b)(1)@end"+r,
		"SELECT "+l+"@choose(c)@case(a)(1)@default "+b+"@end"+r,
		"SELECT 1 "+l+"@choose(c)@case(a)"+b+"@end@choose(e)@case(a)"+b+"@end"+r,
		"SELECT d.id FROM "+l+"@if-present(q)JOIN t ON "+b+"@endif"+r,
		"SELECT d.id FROM "+l+"@if-present(q)CROSS JOIN t@endif@order-by(o)@key(k)"+b+"@end"+r,
		"SELECT d.id FROM d WHERE "+l+"@filter-tree(f)@predicate(p)"+b+"@end"+r,
		"UPDATE d SET a = "+l+"@if-present(q), b = "+b+"@endif"+r,
		"INSERT INTO d (a@if-present(q), b@endif) VALUES ("+l+"@if-present(q), "+b+"@endif)"+r,
	)
	for engine, p := range map[string]dialect.LexerProfile{"postgres": postgres.Profile{}, "mysql": mysql.Profile{}, "sqlite": sqlite.Profile{}} {
		t.Run(engine, func(t *testing.T) {
			t.Parallel()
			accepted, refused, failures := 0, 0, 0
			for _, form := range forms {
				for _, left := range lefts {
					for _, right := range rights {
						for _, body := range bodies {
							src := "-- name: Q :many\n" + strings.NewReplacer(l, left, r, right, b, body).Replace(form)
							f, diags := template.NewScanner(p).ScanFile("q.sql", []byte(src))
							if len(f.Queries) != 1 {
								continue
							}
							if diagnostics.HasErrors(diags) {
								// Refused for a boundary alone: some shape
								// must have a joined token.
								if boundaryOnly(diags) {
									refused++
									joined := false
									for _, rend := range boundaryShapes(t, p, f.Queries[0]) {
										joined = joined || joinedTokens(engine, p, rend) != ""
									}
									if !joined {
										if failures++; failures <= 5 {
											t.Errorf("%T: refused although no shape joins a token: %s\n%s", p, diags[0].Message, src)
										}
									}
								}
								continue
							}
							accepted++
							for _, rend := range boundaryShapes(t, p, f.Queries[0]) {
								if why := joinedTokens(engine, p, rend); why != "" {
									if failures++; failures <= 5 {
										t.Errorf("%T: %s\ntemplate:\n%s\nrendered:\n%s", p, why, src, rend.SQL)
									}
									break
								}
							}
						}
					}
				}
			}
			t.Logf("%T: %d accepted, %d refused for a boundary, %d failures", p, accepted, refused, failures)
			if accepted < 5000 || refused < 1000 {
				t.Errorf("%T: only %d templates were accepted and %d refused", p, accepted, refused)
			}
		})
	}
}
