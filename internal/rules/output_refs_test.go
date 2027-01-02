package rules

import (
	"strings"
	"testing"

	"github.com/moznion/go-sqletch/internal/ast"
	"github.com/moznion/go-sqletch/internal/diagnostics"
	"github.com/moznion/go-sqletch/internal/dialect"
	"github.com/moznion/go-sqletch/internal/dialect/mysql"
	"github.com/moznion/go-sqletch/internal/dialect/sqlite"
	"github.com/moznion/go-sqletch/internal/template"
)

// The nightly FuzzShapesSound_Postgres finding (2026-12-27): check
// accepted this template, and PostgreSQL rejects every shape without the
// key `b` (42P08). With `ORDER BY v` the parameter :q is text and
// `:q::bigint` casts it; without, LIMIT makes it bigint and the select
// list disagrees. The key binds no parameter, so no rendering tells the
// shapes apart.
const untypedOutputRefTemplate = `-- name: Q :many
SELECT :q AS v
FROM users AS u
WHERE TRUE
  AND :p > 5
@order-by(sort)
@key(a)
u.name
@key(b)
v
@end
LIMIT :q::bigint;
`

// untypedRefs returns the text that every SQLETCH135 span covers.
func untypedRefs(t *testing.T, src string, diags []diagnostics.Diagnostic) []string {
	t.Helper()
	var out []string
	for _, d := range diags {
		if d.Code != diagnostics.CodeUntypedOutputRef {
			continue
		}
		if d.Severity != diagnostics.Error || d.Hint == "" {
			t.Errorf("want an error with a hint: %+v", d)
		}
		out = append(out, src[d.Span.Start:d.Span.End])
	}
	return out
}

func TestUntypedOutputRef(t *testing.T) {
	const head = "-- name: Q :many\n"
	orderBy := func(sel, keys string) string {
		return head + "SELECT " + sel + " FROM users AS u\n@order-by(sort)\n" + keys + "\n@end\nLIMIT :q::bigint;\n"
	}
	tests := []struct {
		name string
		src  string
		want []string // the text of each reported span, in order
	}{
		{name: "the fuzz finding", src: untypedOutputRefTemplate, want: []string{"v"}},
		{name: "every key reads it", src: orderBy(":q AS v", "@key(a)\nv\n@key(b)\n(v)"), want: []string{"v", "v"}},
		{name: "position", src: orderBy("u.id, :q AS v", "@key(a)\nu.id\n@key(b)\n2"), want: []string{"2"}},
		{name: "position behind a star", src: orderBy("u.*, :q AS v", "@key(a)\n9"), want: []string{"9"}},
		{name: "default body", src: orderBy(":q AS v", "@key(a)\nu.id\n@default\nORDER BY u.name, v DESC"), want: []string{"v"}},
		{name: "another parameter is named", src: orderBy(":p::int AS n, :q AS v", "@key(a)\nv"), want: []string{"v"}},
		{
			name: "choose of ORDER BY clauses",
			src:  head + "SELECT :q AS v FROM users AS u\n@choose(sort)\n@case(a)\nORDER BY u.id\n@case(b)\nORDER BY v\n@end\nLIMIT :q::bigint;\n",
			want: []string{"v"},
		},
		{
			name: "choose of GROUP BY clauses",
			src:  head + "SELECT :q AS v, count(*) AS n FROM users AS u\n@choose(grp)\n@case(a)\nGROUP BY v\n@case(b)\nGROUP BY ROLLUP (1)\n@end\n;\n",
			want: []string{"v", "1"},
		},
		// Review of the first version: two readings it missed.
		{
			name: "implicit name of an unaliased parameter",
			src:  head + "SELECT :q FROM users AS u\n@order-by(sort)\n@key(a)\nu.name\n@key(b)\n\"?column?\"\n@end\nLIMIT :q::bigint;\n",
			want: []string{`"?column?"`},
		},
		{
			name: "rows without ROW in GROUP BY cases",
			src:  head + "SELECT :q AS v FROM users AS u\n@choose(grp)\n@case(a)\nGROUP BY (v, u.id)\n@case(b)\nGROUP BY (1, u.id)\n@end\nLIMIT :q::bigint;\n",
			want: []string{"v", "1"},
		},
		{
			name: "rows inside grouping sets",
			src:  head + "SELECT :q AS v FROM users AS u\n@choose(grp)\n@case(a)\nGROUP BY ROLLUP ((v, u.id))\n@case(b)\nGROUP BY GROUPING SETS ((v, u.id))\n@case(c)\nGROUP BY CUBE ((1, u.id))\n@end\nLIMIT :q::bigint;\n",
			want: []string{"v", "v", "1"},
		},
		{
			name: "insert from a query",
			src:  "-- name: Q :exec\nINSERT INTO users (name) SELECT :q AS v FROM users AS u\n@order-by(sort)\n@key(a)\nu.id\n@key(b)\nv\n@end\nLIMIT :q::bigint;\n",
			want: []string{"v"},
		},

		{name: "cast in the select list", src: orderBy(":q::text AS v", "@key(a)\nu.name\n@key(b)\nv")},
		{name: "parameter in an expression", src: orderBy("coalesce(:q, u.name) AS v", "@key(a)\nv")},
		{name: "key reads another column", src: orderBy(":q AS v, u.name AS w", "@key(a)\nw\n@key(b)\n2")},
		{name: "key is an expression over the name", src: orderBy(":q AS v", "@key(a)\nu.v\n@key(b)\nlower(v)")},
		{
			name: "explicit ROW in GROUP BY cases reads the FROM clause",
			src:  head + "SELECT :q AS v FROM users AS u\n@choose(grp)\n@case(a)\nGROUP BY ROW(v, u.id)\n@case(b)\nGROUP BY u.id\n@end\nLIMIT :q::bigint;\n",
		},
		{
			name: "row in an ORDER BY case reads the FROM clause",
			src:  head + "SELECT :q AS v FROM users AS u\n@choose(sort)\n@case(a)\nORDER BY (v, u.id)\n@case(b)\nORDER BY (1, u.id)\n@end\nLIMIT :q::bigint;\n",
		},
		{
			name: "implicit name when the parameter has an alias",
			src:  head + "SELECT :q AS v FROM users AS u\n@order-by(sort)\n@key(a)\n\"?column?\"\n@end\nLIMIT :q::bigint;\n",
		},
		{
			name: "sort item in the skeleton is in every shape",
			src:  head + "SELECT :q AS v FROM users AS u\nWHERE TRUE\n@if-present(x)\n  AND u.id = :x\n@endif\nORDER BY v\nLIMIT :q::bigint;\n",
		},
		{
			name: "choose of projections with a skeleton sort item",
			src:  head + "SELECT\n@choose(proj)\n@case(a)\nu.name\n@case(b)\nu.email\n@end\n AS v, :q AS w FROM users AS u\nORDER BY w;\n",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := untypedRefs(t, tc.src, checkR1(t, tc.src))
			if strings.Join(got, "|") != strings.Join(tc.want, "|") {
				t.Errorf("SQLETCH135 at %q, want %q", got, tc.want)
			}
		})
	}
}

func TestUntypedOutputRef_SpanIsTheItemInTheTemplate(t *testing.T) {
	diags := checkR1(t, untypedOutputRefTemplate)
	if len(diags) != 1 {
		t.Fatalf("diagnostics = %+v, want one", diags)
	}
	want := strings.Index(untypedOutputRefTemplate, "@key(b)\nv") + len("@key(b)\n")
	if d := diags[0]; d.Code != diagnostics.CodeUntypedOutputRef || d.Span.Start != want || d.Span.End != want+1 {
		t.Errorf("got %s at %d..%d, want SQLETCH135 at %d..%d", d.Code, d.Span.Start, d.Span.End, want, want+1)
	}
	if !strings.Contains(diags[0].Hint, ":q::text") {
		t.Errorf("the hint must show the cast of :q: %q", diags[0].Hint)
	}
	// The cast makes :q text everywhere, which a bare `LIMIT :q` does
	// not accept: the hint must not read as the whole fix.
	if !strings.Contains(diags[0].Hint, "LIMIT :q::bigint") {
		t.Errorf("the hint must say that other occurrences may need their own cast: %q", diags[0].Hint)
	}

	// The span is the whole item as the template spells it, in an
	// @order-by key and in a @choose case. A Unicode-escaped identifier
	// is one item; the escaped spelling is longer than the name it
	// stands for, so its width can only come from the template.
	// So is an escape character of the item's own (UESCAPE) and a
	// position the parser folds out of negations: the item ends where
	// its last token ends, before a direction or a comma.
	for _, item := range []string{`"?column?"`, `U&"?column?"`, `U&"\003Fcolumn\003F"`, `u&"?column\003F"`, "1",
		`U&"!003Fcolumn!003F" UESCAPE '!'`, "-(-1)", "- ( - ( 1 ) )", "- -1"} {
		for _, src := range []string{
			"-- name: Q :many\nSELECT :q FROM users AS u\n@order-by(sort)\n@key(a)\nu.name\n@key(b)\n" + item + "\n@end\nLIMIT :q::bigint;\n",
			"-- name: Q :many\nSELECT :q FROM users AS u\n@choose(sort)\n@case(a)\nORDER BY u.name\n@case(b)\nORDER BY u.id, " + item + " DESC\n@end\nLIMIT :q::bigint;\n",
		} {
			diags := checkR1(t, src)
			if len(diags) != 1 || diags[0].Code != diagnostics.CodeUntypedOutputRef {
				t.Errorf("item %s: diagnostics = %+v, want one SQLETCH135\n%s", item, diags, src)
				continue
			}
			d := diags[0]
			if got := src[d.Span.Start:d.Span.End]; got != item || d.Span.Start != strings.Index(src, item) {
				t.Errorf("span %d..%d covers %q, want the item %q at %d\n%s", d.Span.Start, d.Span.End, got, item, strings.Index(src, item), src)
			}
		}
	}
}

// A cast renames a column without an alias, so for an item that uses the
// implicit name the hint must give the column a name as well. It keeps
// the name the item already reads: a name made from the parameter can be
// a reserved word (`limit`), which the item could not use unquoted. The
// name is the engine's, however the item spells it: a Unicode-escaped
// identifier is several tokens, and its first is not a name.
func TestUntypedOutputRef_HintNamesAnUnaliasedColumn(t *testing.T) {
	for _, tc := range [][2]string{
		{"q", `"?column?"`}, {"limit", `"?column?"`}, {"order", `"?column?"`},
		{"limit", `U&"?column?"`}, {"limit", `U&"\003Fcolumn\003F"`}, {"q", `u&"?column\003F"`},
	} {
		param, item := tc[0], tc[1]
		src := "-- name: Q :many\nSELECT :" + param + " FROM users AS u\n@order-by(sort)\n@key(a)\n" + item + "\n@key(b)\n1\n@end\nLIMIT :" + param + "::bigint;\n"
		diags := checkR1(t, src)
		if len(diags) != 2 {
			t.Fatalf(":%s, item %s: diagnostics = %+v, want two", param, item, diags)
		}
		byName, byPosition := diags[0].Hint, diags[1].Hint
		if want := "`:" + param + "::text AS \"?column?\"`"; !strings.Contains(byName, want) {
			t.Errorf(":%s: hint by name %q, want the rewrite %s", param, byName, want)
		}
		if !strings.Contains(byName, "SQLETCH307") {
			t.Errorf(":%s: hint by name %q does not say that a returned column needs another alias", param, byName)
		}
		if strings.Contains(byName, " AS "+param) {
			t.Errorf(":%s: hint by name %q uses the parameter's name as an unquoted alias", param, byName)
		}
		if want := "`:" + param + "::text`"; !strings.Contains(byPosition, want) || strings.Contains(byPosition, " AS ") {
			t.Errorf(":%s: hint by position %q, want the cast alone (%s)", param, byPosition, want)
		}
	}
}

// MySQL and SQLite take parameter types from annotations, so an item
// that reads the column cannot change one: the rule must not fire.
func TestUntypedOutputRef_OnlyWhereTheEngineInfersTypes(t *testing.T) {
	src := strings.Replace(untypedOutputRefTemplate, "::bigint", "", 1)
	for _, d := range []struct {
		name    string
		profile dialect.LexerProfile
		fe      dialect.Frontend
	}{
		{"mysql", mysql.Profile{}, mysql.Frontend{}},
		{"sqlite", sqlite.Profile{}, sqlite.Frontend{}},
	} {
		t.Run(d.name, func(t *testing.T) {
			f, diags := template.NewScanner(d.profile).ScanFile("t.sql", []byte(src))
			if len(diags) != 0 {
				t.Fatalf("scan: %+v", diags)
			}
			rs, err := ast.Renderings(d.profile, f.Queries[0])
			if err != nil {
				t.Fatal(err)
			}
			if diags := CheckR1(d.profile, d.fe, f.Queries[0], rs); len(diags) != 0 {
				t.Errorf("diagnostics = %+v, want none", diags)
			}
		})
	}
}
