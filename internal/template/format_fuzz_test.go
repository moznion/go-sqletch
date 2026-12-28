package template

import (
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/moznion/go-sqletch/internal/diagnostics"
	"github.com/moznion/go-sqletch/internal/dialect"
)

// FuzzFormat checks what `sqletch fmt` promises for every file it is
// willing to rewrite: the result still scans, formatting it again changes
// nothing, and the template means the same — every construct and every SQL
// token is still there, in order. The one permitted addition is the TRUE
// anchor after a WHERE or HAVING that only optional conjuncts follow.
func FuzzFormat(f *testing.F) {
	for _, src := range []string{
		"-- name: G :many\nSELECT 1 FROM t WHERE true -- why\n@if-present(x)\nAND t.x = :x\n@endif\nGROUP BY t.id HAVING TRUE\n@if-present(n)\nAND count(*) > :n\n@endif;",
		useCase1, useCase2, whenTemplate, havingTemplate, inTemplate,
		"-- name: A :many\nSELECT 1 FROM t\nWHERE\n@if-present( x ,y )\n  AND t.x = :x AND t.y = :y @endif\n;\n",
		"-- name: B :many\nSELECT 1 FROM t WHERE -- why\n@when( f   =false )AND t.v@end;",
		"-- name: C :many\nSELECT 1 FROM t WHERE TRUE AND @filter-tree!(s)\n@predicate(a)\nt.x = :s_x -- c\n@end;",
		"-- name: D :many\nSELECT 1 FROM t\n@order-by(s) @key(a) t.a @default ORDER BY t.id @end;\n-- name: E :one\nSELECT 2;",
		"-- name: F :exec\nUPDATE t SET a = 1\n@if-present(b)\n, b = :b /* c */\n@endif\nWHERE id = :id;",
	} {
		f.Add(src)
	}
	f.Fuzz(func(t *testing.T, src string) {
		for _, p := range fuzzProfiles {
			before, diags := NewScanner(p.profile).ScanFile("fuzz.sql", []byte(src))
			if diagnostics.HasErrors(diags) {
				if out, _ := Format(p.profile, "fuzz.sql", []byte(src)); string(out) != src {
					t.Fatalf("%s: a file with errors was rewritten:\n%q\n%q", p.name, src, out)
				}
				continue
			}
			once, _ := Format(p.profile, "fuzz.sql", []byte(src))
			after, diags := NewScanner(p.profile).ScanFile("fuzz.sql", once)
			if diagnostics.HasErrors(diags) {
				t.Fatalf("%s: the formatted file no longer scans: %+v\nbefore %q\nafter  %q", p.name, diags, src, once)
			}
			if twice, _ := Format(p.profile, "fuzz.sql", once); string(twice) != string(once) {
				t.Fatalf("%s: not a fixpoint:\nonce  %q\ntwice %q", p.name, once, twice)
			}
			want, hadAnchor := meaning(p.profile, before)
			got, hasAnchor := meaning(p.profile, after)
			if !slices.Equal(got, want) {
				t.Fatalf("%s: formatting changed the template:\nbefore %q\nafter  %q\nwant %q\ngot  %q", p.name, src, once, want, got)
			}
			for i, had := range hadAnchor {
				if had && !hasAnchor[i] {
					t.Fatalf("%s: formatting removed a TRUE anchor:\nbefore %q\nafter  %q", p.name, src, once)
				}
			}
		}
	})
}

// meaning lists a file's queries, constructs and SQL tokens without the
// layout. The TRUE anchors directly after WHERE or HAVING are left out;
// anchored says for each optional conjunct whether it had one. An anchor
// is a TRUE directly between the keyword and the conjunct.
func meaning(profile dialect.LexerProfile, file *QueryFile) (out []string, anchored []bool) {
	last, prev := -1, -1 // the last two tokens that are not comments
	tokens := func(sql string) {
		src := []byte(sql)
		for pos := 0; ; {
			tok, err := profile.NextToken(src, pos)
			if err != nil || tok.Kind == dialect.KindEOF {
				return
			}
			pos = tok.End
			if tok.Kind != dialect.KindWhitespace {
				if tok.Kind != dialect.KindLineComment && tok.Kind != dialect.KindBlockComment {
					prev, last = last, len(out)
				}
				out = append(out, tok.Text)
			}
		}
	}
	for _, q := range file.Queries {
		out = append(out, fmt.Sprintf("query %s %v", q.Name, q.Annotation))
		for _, it := range q.Items {
			switch v := it.(type) {
			case *Skeleton:
				tokens(v.Text)
			case *IfPresent:
				if v.Slot == SlotWhereConjunct || v.Slot == SlotHavingConjunct {
					anchor := prev >= 0 && strings.EqualFold(out[last], "TRUE") &&
						(strings.EqualFold(out[prev], "WHERE") || strings.EqualFold(out[prev], "HAVING"))
					if anchor {
						out = slices.Delete(out, last, last+1)
						last, prev = -1, -1
					}
					anchored = append(anchored, anchor)
				}
				out = append(out, fmt.Sprintf("guard %v %v %v", v.Guards, v.Sep, v.Slot))
				tokens(v.Body)
			case *Choose:
				out = append(out, "choose "+v.Param)
				for _, c := range v.Cases {
					out = append(out, "case "+c.Name)
					tokens(c.Body)
				}
				if v.Default != nil {
					out = append(out, "default")
					tokens(v.Default.Body)
				}
			case *OrderBy:
				out = append(out, "order-by "+v.Param)
				for _, k := range v.Keys {
					out = append(out, "key "+k.Name)
					tokens(k.Body)
				}
				if v.Default != nil {
					out = append(out, "default")
					tokens(v.Default.Body)
				}
			case *FilterTree:
				out = append(out, fmt.Sprintf("filter-tree %s %t", v.Param, v.Required))
				for _, pr := range v.Predicates {
					out = append(out, "predicate "+pr.Name)
					tokens(pr.Body)
				}
			case *InExpr:
				out = append(out, "in "+v.Param)
			}
			out = append(out, "end")
			if _, ok := it.(*Skeleton); !ok {
				// An anchor stands between its WHERE or HAVING and the
				// conjunct, with no construct in between: in
				// `WHERE @if-present(a) … @endif TRUE @if-present(b) …`
				// the TRUE is not the second conjunct's anchor, and the
				// formatter rightly adds one for the first.
				last, prev = -1, -1
			}
		}
	}
	return out, anchored
}
