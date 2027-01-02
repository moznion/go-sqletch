package ast

import (
	"maps"
	"slices"
	"strings"
	"testing"

	"github.com/moznion/go-sqletch/internal/dialect"
	"github.com/moznion/go-sqletch/internal/dialect/mysql"
	"github.com/moznion/go-sqletch/internal/dialect/postgres"
	"github.com/moznion/go-sqletch/internal/dialect/sqlite"
)

// interactionSQL returns the interaction renderings by shape name, with
// newlines folded so that expectations read as one line.
func interactionSQL(t *testing.T, prof dialect.LexerProfile, src string) map[string]string {
	t.Helper()
	q := scanOne(t, src)
	rs := mustRenderings(t, prof, q)
	if n := countOnly(t, prof, q, 0); n != len(rs) {
		t.Errorf("RenderingCount = %d, len(Renderings) = %d", n, len(rs))
	}
	out := map[string]string{}
	for i, r := range rs {
		if r.Kind != RenderInteraction {
			if len(out) != 0 {
				t.Errorf("rendering %d (%s) follows an interaction", i, r.Shape)
			}
			continue
		}
		if r.About == "" {
			t.Errorf("%s has no description", r.Shape)
		}
		if _, dup := out[r.Shape]; dup {
			t.Errorf("shape name %s is not unique", r.Shape)
		}
		out[r.Shape] = strings.Join(strings.Fields(r.SQL), " ")
	}
	return out
}

func wantInteractions(t *testing.T, got, want map[string]string) {
	t.Helper()
	for _, name := range slices.Sorted(maps.Keys(want)) {
		if got[name] != want[name] {
			t.Errorf("%s:\n got %q\nwant %q", name, got[name], want[name])
		}
	}
	for _, name := range slices.Sorted(maps.Keys(got)) {
		if _, ok := want[name]; !ok {
			t.Errorf("unexpected interaction %s: %q", name, got[name])
		}
	}
}

func TestInteractions_SharedParameter(t *testing.T) {
	const src = `-- name: Q :many
SELECT u.id FROM users AS u
@if-present(org)
JOIN members AS m ON m.org = :org AND m.at <= :at
@endif
WHERE u.due < :at
@if-present(status)
  AND u.status = :status
@endif
@when(mode = 'a b')
  AND u.x = :at
@end
;
`
	// The fragment guarded by status does not bind :at, so it is neither
	// tried alone nor present in the others.
	wantInteractions(t, interactionSQL(t, postgres.Profile{}, src), map[string]string{
		"guards-none":        "SELECT u.id FROM users AS u WHERE u.due < $1 ;",
		"guards-org":         "SELECT u.id FROM users AS u JOIN members AS m ON m.org = $1 AND m.at <= $2 WHERE u.due < $2 ;",
		"guards-mode-is-a_b": "SELECT u.id FROM users AS u WHERE u.due < $1 AND (u.x = $1) ;",
	})
	// MySQL and SQLite take parameter types from annotations.
	for _, prof := range []dialect.LexerProfile{mysql.Profile{}, sqlite.Profile{}} {
		wantInteractions(t, interactionSQL(t, prof, src), nil)
	}
}

// A parameter whose occurrences are always present together cannot change
// its type, and neither can one bound once.
func TestInteractions_NoneWithoutSharing(t *testing.T) {
	wantInteractions(t, interactionSQL(t, postgres.Profile{}, `-- name: Q :many
SELECT u.id FROM users AS u
WHERE u.a = :p AND u.b = :p
@if-present(q)
  AND (u.c = :q OR u.d = :q)
@endif
@choose(sort)
@case(a)
ORDER BY u.a
@case(b)
ORDER BY u.b
@end
LIMIT :n;
`), nil)
}

func TestInteractions_SharedParameterInCases(t *testing.T) {
	// Only case x binds :p, so the guarded part is tried with y.
	wantInteractions(t, interactionSQL(t, postgres.Profile{}, `-- name: Q :many
SELECT u.id FROM users AS u
WHERE TRUE
@if-present(h)
  AND u.h = :h
@endif
@if-present(g)
  AND (u.a = :p OR u.g = :g)
@endif
@choose(sort)
@case(x)
ORDER BY :p::text
@case(y)
ORDER BY u.a
@end
;
`), map[string]string{
		"guards-none-case-sort-x": "SELECT u.id FROM users AS u WHERE TRUE ORDER BY $1::text ;",
		"guards-g-case-sort-y":    "SELECT u.id FROM users AS u WHERE TRUE AND ((u.a = $1 OR u.g = $2)) ORDER BY u.a ;",
	})
	// Every case binds :p, so the guarded part is tried with each.
	wantInteractions(t, interactionSQL(t, postgres.Profile{}, `-- name: Q :many
SELECT u.id FROM users AS u
WHERE TRUE
@if-present(h)
  AND u.h = :h
@endif
@if-present(g)
  AND (u.a = :p OR u.g = :g)
@endif
@choose(sort)
@case(x)
ORDER BY u.a = :p
@case(y)
ORDER BY u.b = :p
@end
;
`), map[string]string{
		"guards-g-case-sort-x":    "SELECT u.id FROM users AS u WHERE TRUE AND ((u.a = $1 OR u.g = $2)) ORDER BY u.a = $1 ;",
		"guards-g-case-sort-y":    "SELECT u.id FROM users AS u WHERE TRUE AND ((u.a = $1 OR u.g = $2)) ORDER BY u.b = $1 ;",
		"guards-none-case-sort-x": "SELECT u.id FROM users AS u WHERE TRUE ORDER BY u.a = $1 ;",
		"guards-none-case-sort-y": "SELECT u.id FROM users AS u WHERE TRUE ORDER BY u.b = $1 ;",
	})
}

func TestInteractions_SharedParameterInOrderKeys(t *testing.T) {
	wantInteractions(t, interactionSQL(t, postgres.Profile{}, `-- name: Q :many
SELECT u.id FROM users AS u
WHERE u.a = :p
@order-by(sort)
@key(x)
u.b = :p
@key(y)
u.b
@default
ORDER BY u.c = :p
@end
;
`), map[string]string{
		"guards-none-order-key-sort-y": "SELECT u.id FROM users AS u WHERE u.a = $1 ORDER BY u.b ;",
		"guards-none-order-key-sort-x": "SELECT u.id FROM users AS u WHERE u.a = $1 ORDER BY u.b = $1 ;",
	})
}

const interactingBlocks = `-- name: Q :many
SELECT
@choose(proj)
@case(a)
u.a
@case(b)
u.b
@end
 AS v, count(*) AS n
FROM users AS u
@choose(grp)
@case(ab)
GROUP BY u.a, u.b
@case(a)
GROUP BY u.a
@case(b)
GROUP BY u.b
@end
@order-by(sort)
@key(n)
n
@default
ORDER BY u.a
@end
;
`

func TestInteractions_PairsOfBlocks(t *testing.T) {
	want := map[string]string{
		"case-proj-b-with-case-grp-a":         "SELECT u.b AS v, count(*) AS n FROM users AS u GROUP BY u.a ORDER BY n ;",
		"case-proj-b-with-case-grp-b":         "SELECT u.b AS v, count(*) AS n FROM users AS u GROUP BY u.b ORDER BY n ;",
		"case-proj-b-with-order-default-sort": "SELECT u.b AS v, count(*) AS n FROM users AS u GROUP BY u.a, u.b ORDER BY u.a ;",
		"case-grp-a-with-order-default-sort":  "SELECT u.a AS v, count(*) AS n FROM users AS u GROUP BY u.a ORDER BY u.a ;",
		"case-grp-b-with-order-default-sort":  "SELECT u.a AS v, count(*) AS n FROM users AS u GROUP BY u.b ORDER BY u.a ;",
	}
	for _, prof := range []dialect.LexerProfile{postgres.Profile{}, mysql.Profile{}, sqlite.Profile{}} {
		wantInteractions(t, interactionSQL(t, prof, interactingBlocks), want)
	}
}

// The count stops near the budget instead of multiplying out the blocks.
func TestRenderingCount_StopsAtTheLimit(t *testing.T) {
	q := scanOne(t, interactingBlocks)
	if n := countOnly(t, postgres.Profile{}, q, 0); n != 10 {
		t.Fatalf("RenderingCount = %d, want 10 (5 single, 5 pairs)", n)
	}
	if n := countOnly(t, postgres.Profile{}, q, 6); n <= 6 || n >= 10 {
		t.Errorf("RenderingCount with limit 6 = %d, want over the limit and short of the full 10", n)
	}
}

// A @when parameter always has a value, so a shape in which none of its
// conditions holds may not exist, and check must not judge it.
func TestInteractions_SharedParameterInWhens(t *testing.T) {
	frag := func(cond, col string) string { return "@when(" + cond + ")\n  AND " + col + " = :p\n@end\n" }
	for _, tc := range []struct {
		name, body string
		want       map[string]string
	}{
		{"one of two booleans always holds", frag("f = true", "u.a") + frag("f = false", "u.b"), map[string]string{
			"guards-f-is-true":  "AND (u.a = $1)",
			"guards-f-is-false": "AND (u.b = $1)",
		}},
		{"a third value is possible", frag("m = 'a'", "u.a") + frag("m = 'b'", "u.b"), map[string]string{
			"guards-none":   "",
			"guards-m-is-a": "AND (u.a = $1)",
			"guards-m-is-b": "AND (u.b = $1)",
		}},
		{"one condition implies another", frag("m = 'a'", "u.a") + frag("m != 'b'", "u.b"), map[string]string{
			// m = 'b' is the value that avoids both.
			"guards-none":    "",
			"guards-m-not-b": "AND (u.b = $1)",
		}},
		{"another part is tried with each value", frag("f = true", "u.a") + frag("f = false", "u.b") +
			"@if-present(g)\n  AND (u.g = :g OR u.c = :p)\n@endif\n", map[string]string{
			"guards-f-is-true":    "AND (u.a = $1)",
			"guards-f-is-false":   "AND (u.b = $1)",
			"guards-f-is-true-g":  "AND (u.a = $1) AND ((u.g = $2 OR u.c = $1))",
			"guards-f-is-false-g": "AND (u.b = $1) AND ((u.g = $2 OR u.c = $1))",
		}},
		{"a condition that does not bind the parameter", frag("f = true", "u.a") + "@when(f = false)\n  AND u.c = 1\n@end\n", map[string]string{
			"guards-f-is-false": "AND (u.c = 1)",
			"guards-f-is-true":  "AND (u.a = $1)",
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			want := map[string]string{}
			for name, conjunct := range tc.want {
				want[name] = strings.Join(strings.Fields("SELECT u.id FROM users AS u WHERE u.x = $1 "+conjunct+" ;"), " ")
			}
			wantInteractions(t, interactionSQL(t, postgres.Profile{},
				"-- name: Q :many\nSELECT u.id FROM users AS u\nWHERE u.x = :p\n"+tc.body+";\n"), want)
		})
	}
}

// Shapes that separate two parameters may differ only in the case of a
// block, and the name (which is also the cache file name) must say so.
func TestInteractions_NamesTellShapesApart(t *testing.T) {
	got := interactionSQL(t, postgres.Profile{}, `-- name: Q :many
SELECT u.id FROM users AS u
WHERE u.a = :p AND u.b = :q
@if-present(g)
  AND u.g = :g
@endif
@choose(sort)
@case(x)
ORDER BY u.a = :p
@case(y)
ORDER BY u.b = :q
@end
;
`)
	for _, name := range []string{"guards-none-case-sort-x", "guards-none-case-sort-y"} {
		if got[name] == "" {
			t.Errorf("no shape %s in %v", name, slices.Sorted(maps.Keys(got)))
		}
	}
}

// Blocks of one parameter are chosen together: their cases are rendered
// once, side by side, and no rendering or shape mixes them.
const coupledBlocks = `-- name: Q :many
SELECT
@choose(grp)
@case(a)
u.a
@case(b)
u.b
@end
 AS v, count(*) AS n
FROM users AS u
@choose(grp)
@case(a)
GROUP BY u.a
@case(b)
GROUP BY u.b
@end
@choose(sort)
@case(n)
ORDER BY n
@default
@end
;
`

func TestRenderings_CoupledChooseBlocks(t *testing.T) {
	for _, prof := range []dialect.LexerProfile{postgres.Profile{}, mysql.Profile{}, sqlite.Profile{}} {
		q := scanOne(t, coupledBlocks)
		got := map[string]string{}
		rs := mustRenderings(t, prof, q)
		for _, r := range rs {
			got[r.Shape] = strings.Join(strings.Fields(r.SQL), " ")
		}
		wantInteractions(t, got, map[string]string{
			"maximal":                           "SELECT u.a AS v, count(*) AS n FROM users AS u GROUP BY u.a ORDER BY n ;",
			"case-grp-b":                        "SELECT u.b AS v, count(*) AS n FROM users AS u GROUP BY u.b ORDER BY n ;",
			"case-sort-default":                 "SELECT u.a AS v, count(*) AS n FROM users AS u GROUP BY u.a ;",
			"case-grp-b-with-case-sort-default": "SELECT u.b AS v, count(*) AS n FROM users AS u GROUP BY u.b ;",
		})
		if n := countOnly(t, prof, q, 0); n != len(rs) {
			t.Errorf("RenderingCount = %d, len(Renderings) = %d", n, len(rs))
		}
	}
}

func TestInteractions_SharedParameterInCoupledCases(t *testing.T) {
	src := strings.ReplaceAll(coupledBlocks, "u.b\n", "u.b + :p\n")
	wantInteractions(t, interactionSQL(t, postgres.Profile{}, strings.Replace(src, "FROM users AS u\n", "FROM users AS u WHERE u.c = :p\n", 1)), map[string]string{
		"case-grp-b-with-case-sort-default": "SELECT u.b + $1 AS v, count(*) AS n FROM users AS u WHERE u.c = $1 GROUP BY u.b + $1 ;",
	})
}
