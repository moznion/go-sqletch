package dialecttest

import (
	"fmt"
	"strings"
	"testing"

	"github.com/moznion/go-sqletch/internal/dialect"
)

// ColumnFlowCase is one statement and what ColumnFlow reports of it, as
// ColumnFlowString writes it.
type ColumnFlowCase struct{ SQL, Want string }

// ColumnFlowCases are the cases every facade shares. p1 to p3 are the
// dialect's spellings of the first three placeholders; `@N` in Want is the
// offset of the N-th `«`-marked place, which is removed from the SQL.
func ColumnFlowCases(p1, p2, p3 string) []ColumnFlowCase {
	r := strings.NewReplacer("$1", p1, "$2", p2, "$3", p3)
	marked := []ColumnFlowCase{
		{"INSERT INTO t (id, a, b) VALUES («$1, «$2, NULL), («$3, 1, 'x')",
			"id=param@1 a=param@2 b=null 1:id=param@3 1:a=other 1:b=other"},
		{"INSERT INTO t (id, a) VALUES ((«$1), «$2 || $3)", "id=param@1 a=other"},
		{"INSERT INTO t VALUES ($1, $2)", "unlisted"},
		{"INSERT INTO t (id, a) SELECT id, a FROM u", "id=other a=other"},
		{"INSERT INTO t SELECT * FROM u", "unlisted nestedstar"},
		{"UPDATE t SET a = «$1, b = NULL WHERE t.id = «$2 AND («$3 = tenant)",
			"a=param@1 b=null eq[t id]@2 eq[tenant]@3"},
		{"UPDATE t SET a = «$1 WHERE id = $2 OR b = $3", "a=param@1"},
		{"DELETE FROM t WHERE id = «$1 AND «a IS NULL", "eq[id]@1 null@2"},
		{"SELECT «id, («t.a) AS x, a || 'y', «* FROM t WHERE «t.a IS NOT NULL ORDER BY 2, a",
			"item{id @1} item{t.a x @2} item{-} item{star @3} null@4 ord[2]"},
		{"SELECT DISTINCT «a FROM t GROUP BY 1", "distinct item{a @1} ord[1]"},
		{"SELECT 1 FROM t WHERE EXISTS (SELECT * FROM u WHERE «u.a IS NULL)", "item{-} null@1 nestedstar"},
		{"SELECT count(*) FROM t WHERE id IN (SELECT count(*) FROM u)", "item{-}"},
		{"WITH w AS (SELECT * FROM t) SELECT «id FROM w", "item{id @1} nestedstar"},
		{"SELECT «d.a FROM (SELECT t.* FROM t) AS d", "item{d.a @1} nestedstar"},
		{"SELECT 1 FROM t WHERE (a, b) IS NULL OR (a = $1) IS NULL", "item{-}"},
	}
	out := make([]ColumnFlowCase, len(marked))
	for i, c := range marked {
		parts := strings.Split(r.Replace(c.SQL), "«")
		sql, want := parts[0], c.Want
		offs := make([]int, 0, len(parts))
		for _, p := range parts[1:] {
			offs = append(offs, len(sql))
			sql += p
		}
		for k := len(offs); k > 0; k-- {
			want = strings.ReplaceAll(want, fmt.Sprintf("@%d", k), fmt.Sprintf("@#%d", offs[k-1]))
		}
		out[i] = ColumnFlowCase{SQL: sql, Want: strings.ReplaceAll(want, "#", "")}
	}
	return out
}

// RunColumnFlow checks the cases against a facade.
func RunColumnFlow(t *testing.T, fe dialect.Frontend, cases []ColumnFlowCase) {
	t.Helper()
	for _, c := range cases {
		t.Run(c.SQL, func(t *testing.T) {
			tree, err := fe.Parse(c.SQL)
			if err != nil {
				t.Fatal(err)
			}
			if got := ColumnFlowString(tree.(dialect.ColumnFlows).ColumnFlow()); got != c.Want {
				t.Errorf("got  %s\nwant %s", got, c.Want)
			}
		})
	}
}

// ColumnFlowString writes f in one line.
func ColumnFlowString(f dialect.ColumnFlow) string {
	var out []string
	add := func(format string, args ...any) { out = append(out, fmt.Sprintf(format, args...)) }
	if f.Distinct {
		add("distinct")
	}
	if f.Unlisted {
		add("unlisted")
	}
	for _, w := range f.Writes {
		name := w.Column
		if w.Qualifier != "" {
			name = w.Qualifier + "." + name
		}
		if w.Row > 0 {
			name = fmt.Sprintf("%d:%s", w.Row, name)
		}
		if w.Arm {
			name = "arm:" + name
		}
		switch w.Kind {
		case dialect.WriteParam:
			add("%s=param@%d", name, w.Loc)
		case dialect.WriteNull:
			add("%s=null", name)
		default:
			add("%s=other", name)
		}
	}
	for _, it := range f.Items {
		switch {
		case it.Loc < 0 && it.Star:
			add("item{star}")
		case it.Loc < 0:
			add("item{-}")
		default:
			words := []string{strings.Join(it.Column, ".")}
			if it.Star {
				words = append([]string{"star"}, strings.Join(it.Qualifier, "."))
			}
			words = append(words, it.Name, fmt.Sprintf("@%d", it.Loc))
			add("item{%s}", strings.Join(dialect.ASCIIFields(strings.Join(words, " ")), " "))
		}
	}
	for _, e := range f.Equalities {
		add("eq[%s]@%d", strings.Join(e.Fields, " "), e.Loc)
	}
	for _, l := range f.NullTests {
		add("null@%d", l)
	}
	if len(f.Ordinals) > 0 {
		add("ord%v", f.Ordinals)
	}
	if f.NestedStar {
		add("nestedstar")
	}
	return strings.Join(out, " ")
}
