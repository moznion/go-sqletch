package cli

import (
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/moznion/go-sqletch/internal/ast"
	"github.com/moznion/go-sqletch/internal/codegen"
	"github.com/moznion/go-sqletch/internal/config"
	"github.com/moznion/go-sqletch/internal/dialect"
	"github.com/moznion/go-sqletch/internal/shape"
	"github.com/moznion/go-sqletch/internal/template"
	"github.com/moznion/go-sqletch/runtime"
)

// trailingCommentCases are templates whose bodies end in a line comment
// (the %s) and whose terminator line carries on with skeleton text. A
// comment must not change the statement: each is compared, shape by
// shape, with the same template without its comments.
var trailingCommentCases = []struct {
	name, src string
	exec      bool // the statement modifies rows
}{
	{name: "order-by keys", src: `-- name: Q :many
SELECT o.id FROM orders AS o
@order-by(sort)
@key(k) o.k %[1]s
@key(v) o.v %[1]s
@key(id) o.id %[1]s
@default
ORDER BY o.id DESC %[1]s
@end LIMIT 5;
`},
	{name: "set item", exec: true, src: `-- name: U :exec
UPDATE orders SET v = v
@if-present(k)
  , k = :k %[1]s
@endif WHERE id = 1;
`},
	{name: "where conjunct", src: `-- name: Q :many
SELECT o.id FROM orders AS o WHERE o.v = 1
@if-present(k)
  AND o.k = :k %[1]s
@endif ORDER BY o.id LIMIT 3;
`},
	{name: "join item", src: `-- name: Q :many
SELECT o.id FROM orders AS o
@if-present(g)
  JOIN acc AS a ON a.id = o.acc_id AND a.g = :g %[1]s
@endif WHERE o.v = 1 ORDER BY o.id;
`},
	{name: "choose case", src: `-- name: Q :many
SELECT o.id FROM orders AS o WHERE o.v = 1
@choose(sort)
@case(by_k)
ORDER BY o.k, o.id %[1]s
@default
ORDER BY o.id DESC %[1]s
@end LIMIT 4;
`},
}

// codeTokens is sql without whitespace and comments, as the profile
// (the engine's lexer) splits it.
func codeTokens(t *testing.T, profile dialect.LexerProfile, sql string) []string {
	t.Helper()
	src := []byte(sql)
	var out []string
	for pos := 0; pos < len(src); {
		tok, err := profile.NextToken(src, pos)
		if err != nil {
			t.Fatalf("lex %q: %v", sql, err)
		}
		if tok.Kind == dialect.KindEOF {
			break
		}
		switch tok.Kind {
		case dialect.KindWhitespace, dialect.KindLineComment, dialect.KindBlockComment:
		default:
			out = append(out, string(src[tok.Start:tok.End]))
		}
		pos = tok.End
	}
	return out
}

func TestTrailingLineComment_DoesNotChangeTheStatement(t *testing.T) {
	sqliteEng := newSQLiteLeakEngine(t)
	type dia struct {
		name     string
		comments []string
	}
	for _, d := range []dia{
		{"postgres", []string{"-- note"}},
		{"mysql", []string{"-- note", "# note", "--\tnote"}},
		{"sqlite", []string{"-- note"}},
	} {
		drv := driverFor(config.Config{Dialect: d.name})
		scanOne := func(src string) *template.QueryTemplate {
			f, diags := template.NewScanner(drv.profile).ScanFile("q.sql", []byte(src))
			if len(diags) != 0 || len(f.Queries) != 1 {
				t.Fatalf("%s: scan %q: %+v", d.name, src, diags)
			}
			return f.Queries[0]
		}
		for _, c := range trailingCommentCases {
			for _, cm := range d.comments {
				t.Run(d.name+"/"+c.name+"/"+cm, func(t *testing.T) {
					plain := scanOne(fmt.Sprintf(c.src, ""))
					noted := scanOne(fmt.Sprintf(c.src, cm))
					frags := codegen.BuildFrags(drv.profile, noted)
					keys, _ := shape.Enumerate(plain, 0)
					notedKeys, _ := shape.Enumerate(noted, 0)
					if len(keys) == 0 || len(keys) != len(notedKeys) {
						t.Fatalf("shapes: %d without comments, %d with", len(keys), len(notedKeys))
					}
					for _, k := range keys {
						want, err := ast.RenderShape(drv.profile, plain, k.Guards, k.Selection(), k.OrderSelection(), k.InSelection())
						if err != nil {
							t.Fatal(err)
						}
						got, err := ast.RenderShape(drv.profile, noted, k.Guards, k.Selection(), k.OrderSelection(), k.InSelection())
						if err != nil {
							t.Fatal(err)
						}
						if w, g := codeTokens(t, drv.profile, want.SQL), codeTokens(t, drv.profile, got.SQL); !slices.Equal(w, g) {
							t.Errorf("shape %s: the comment changes the statement\nwith:\n%s\ntokens %q\nwithout:\n%s\ntokens %q", k, got.SQL, g, want.SQL, w)
						}
						composed, _ := runtime.ComposeStyle(drv.style, frags, runtime.ShapeKey{Guards: k.Guards, Choices: k.Choices, Orders: k.Orders})
						if composed != got.SQL {
							t.Errorf("shape %s: runtime composes\n%q\nrenderer\n%q", k, composed, got.SQL)
						}
						if d.name != "sqlite" {
							continue
						}
						// The engine's reading: same rows, same data left behind.
						run := func(r ast.Rendering) string {
							var out strings.Builder
							perturbed(t, sqliteEng, "SELECT 1", func() {
								if c.exec {
									if err := sqliteEng.exec(r.SQL, leakArgs(r.ParamsSeq)); err != nil {
										t.Fatalf("shape %s: %v\n%s", k, err, r.SQL)
									}
								} else {
									_, rows, err := sqliteEng.query(r.SQL, leakArgs(r.ParamsSeq))
									if err != nil {
										t.Fatalf("shape %s: %v\n%s", k, err, r.SQL)
									}
									fmt.Fprint(&out, rows)
								}
								_, rows, err := sqliteEng.query("SELECT id, k, v FROM orders ORDER BY id", nil)
								if err != nil {
									t.Fatal(err)
								}
								fmt.Fprint(&out, rows)
							})
							return out.String()
						}
						if w, g := run(want), run(got); w != g {
							t.Errorf("shape %s: SQLite answers differently\nwith the comment:\n%s\n%s\nwithout:\n%s\n%s", k, got.SQL, g, want.SQL, w)
						}
					}
				})
			}
		}
	}
}
