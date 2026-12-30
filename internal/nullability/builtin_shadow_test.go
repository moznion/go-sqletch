package nullability

import (
	"maps"
	"slices"
	"testing"

	"github.com/moznion/go-sqletch/internal/ast"
	"github.com/moznion/go-sqletch/internal/cache"
	"github.com/moznion/go-sqletch/internal/dialect"
	"github.com/moznion/go-sqletch/internal/dialect/postgres"
	"github.com/moznion/go-sqletch/internal/template"
)

// TestNullabilityBuiltinsCoverEveryGrantingName: the snapshot looks for
// user functions named like the entries of dialect.NullabilityBuiltins. A
// name that grants here and is missing there would be trusted although a
// user function can carry it.
func TestNullabilityBuiltinsCoverEveryGrantingName(t *testing.T) {
	want := slices.Sorted(maps.Keys(funcWhitelist))
	want = append(want, slices.Sorted(maps.Keys(strictAggs))...)
	slices.Sort(want)
	if got := dialect.NullabilityBuiltins(); !slices.Equal(got, want) {
		t.Errorf("dialect.NullabilityBuiltins() = %v, want funcWhitelist and strictAggs together, sorted: %v", got, want)
	}
}

// TestAnalyze_ShadowedBuiltinGrantsNothing: a builtin name that the
// catalog records as carried by a user function proves nothing, in every
// rule that keys on the name; the other names keep their verdicts.
func TestAnalyze_ShadowedBuiltinGrantsNothing(t *testing.T) {
	verdicts := func(t *testing.T, body string, shadowed ...string) []Verdict {
		t.Helper()
		src := "-- name: Q :many\n" + body + "\n"
		f, diags := template.NewScanner(postgres.Profile{}).ScanFile("t.sql", []byte(src))
		if len(diags) != 0 {
			t.Fatalf("scan: %+v", diags)
		}
		rs, err := ast.Renderings(postgres.Profile{}, f.Queries[0])
		if err != nil {
			t.Fatal(err)
		}
		tree, err := postgres.Frontend{}.Parse(rs[0].SQL)
		if err != nil {
			t.Fatal(err)
		}
		c := cat()
		c.SetShadowedBuiltins(shadowed)
		return AnalyzeVerdicts(postgres.Profile{}, tree, rs[0], dialect.Desc{Columns: []dialect.ColumnDesc{{Name: "c0"}}}, c, nil)
	}
	cases := []struct {
		name, body string
		shadowed   string
	}{
		{"count", "SELECT count(u.id) AS c0 FROM users AS u;", "count"},
		{"count_star", "SELECT count(*) AS c0 FROM users AS u;", "count"},
		{"count_qualified", "SELECT pg_catalog.count(u.id) AS c0 FROM users AS u;", "count"},
		{"count_under_grouping_sets", "SELECT count(u.id) AS c0 FROM users AS u GROUP BY ROLLUP (u.id);", "count"},
		{"now", "SELECT now() AS c0 FROM users AS u;", "now"},
		{"sum", "SELECT sum(u.id) AS c0 FROM users AS u GROUP BY u.id;", "sum"},
		{"min", "SELECT min(u.id) AS c0 FROM users AS u GROUP BY u.id;", "min"},
		{"max", "SELECT max(u.id) AS c0 FROM users AS u GROUP BY u.id;", "max"},
		{"avg", "SELECT avg(u.id) AS c0 FROM users AS u GROUP BY u.id;", "avg"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if v := verdicts(t, tc.body); v[0].Nullable {
				t.Fatalf("without a user function the call must stay non-null, got %+v", v[0])
			}
			v := verdicts(t, tc.body, tc.shadowed)
			want := "a user-defined function named " + tc.shadowed + " can be the one this call resolves to"
			if !v[0].Nullable || v[0].Reason != want {
				t.Errorf("verdict = %+v, want nullable with reason %q", v[0], want)
			}
			// Another builtin's namesake changes nothing for this call.
			other := "now"
			if tc.shadowed == "now" {
				other = "count"
			}
			if v := verdicts(t, tc.body, other); v[0].Nullable {
				t.Errorf("a user function named %s must not cost %s its verdict, got %+v", other, tc.shadowed, v[0])
			}
		})
	}
}

// TestAnalyze_FieldCallIsNoBuiltin: PostgreSQL reads name(arg) as the
// field arg.name when no function of that name takes arg and arg is a
// row. now takes no argument at all; a strict aggregate is the builtin
// only over a column of a built-in type; count takes anything.
func TestAnalyze_FieldCallIsNoBuiltin(t *testing.T) {
	c := cat()
	c.Tables = append(c.Tables, cache.Table{Schema: "public", Name: "boxes", OID: 400, Cols: []cache.Column{
		{Name: "id", Att: 1, NotNull: true, TypeOID: 20},
		{Name: "p", Att: 2, NotNull: true, TypeOID: 16500}, // a user-defined type: maybe a row
	}})
	for _, tc := range []struct {
		body string
		want bool // nullable
	}{
		{"SELECT now() AS c0 FROM users AS u;", false},
		{"SELECT now(s) AS c0 FROM (SELECT NULL::timestamptz AS now) AS s;", true},
		{"SELECT now(u) AS c0 FROM users AS u;", true},
		{"SELECT max(b.id) AS c0 FROM boxes AS b GROUP BY b.id;", false},
		{"SELECT max(id) AS c0 FROM boxes GROUP BY id;", false},
		{"SELECT max(b.p) AS c0 FROM boxes AS b GROUP BY b.id;", true},
		{"SELECT min(b) AS c0 FROM boxes AS b GROUP BY b.id;", true},
		{"SELECT sum(s) AS c0 FROM (SELECT 1 AS sum) AS s GROUP BY s.sum;", true},
		{"SELECT count(b.p) AS c0 FROM boxes AS b;", false},
		{"SELECT count(b) AS c0 FROM boxes AS b;", false},
		{"SELECT count(s) AS c0 FROM (SELECT NULL::bigint AS count) AS s;", false},
		{"SELECT count(*) AS c0 FROM boxes AS b;", false},
	} {
		src := "-- name: Q :many\n" + tc.body + "\n"
		f, diags := template.NewScanner(postgres.Profile{}).ScanFile("t.sql", []byte(src))
		if len(diags) != 0 {
			t.Fatalf("scan: %+v", diags)
		}
		rs, err := ast.Renderings(postgres.Profile{}, f.Queries[0])
		if err != nil {
			t.Fatal(err)
		}
		tree, err := postgres.Frontend{}.Parse(rs[0].SQL)
		if err != nil {
			t.Fatal(err)
		}
		got := Analyze(postgres.Profile{}, tree, rs[0], dialect.Desc{Columns: []dialect.ColumnDesc{{Name: "c0"}}}, c, nil)
		if len(got) != 1 || got[0] != tc.want {
			t.Errorf("%s: nullable = %v, want %v", tc.body, got, tc.want)
		}
	}
}
