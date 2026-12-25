//go:build smtspike

// Package smt checks that the rules restated in the Python models are the
// rules the analyzer and the weaver implement. See README.md.
package smt

import (
	"encoding/json"
	"os"
	"strings"
	"testing"

	"github.com/moznion/go-sqletch/internal/ast"
	"github.com/moznion/go-sqletch/internal/cache"
	"github.com/moznion/go-sqletch/internal/diagnostics"
	"github.com/moznion/go-sqletch/internal/dialect"
	"github.com/moznion/go-sqletch/internal/dialect/mysql"
	"github.com/moznion/go-sqletch/internal/dialect/postgres"
	"github.com/moznion/go-sqletch/internal/dialect/sqlite"
	"github.com/moznion/go-sqletch/internal/nullability"
	"github.com/moznion/go-sqletch/internal/policy"
	"github.com/moznion/go-sqletch/internal/template"
)

func load(t *testing.T, env string, out any) {
	t.Helper()
	path := os.Getenv(env)
	if path == "" {
		t.Skipf("%s is not set", env)
	}
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(b, out); err != nil {
		t.Fatal(err)
	}
}

func scan(t *testing.T, p dialect.LexerProfile, sql string) *template.QueryTemplate {
	t.Helper()
	f, diags := template.NewScanner(p).ScanFile("t.sql", []byte("-- name: Q :many\n"+sql+"\n"))
	if diagnostics.HasErrors(diags) {
		t.Fatalf("scan %s: %+v", sql, diags)
	}
	return f.Queries[0]
}

func TestPlacementConformance(t *testing.T) {
	var cases []struct {
		From     string
		Want     string
		Explicit bool
	}
	load(t, "SMT_PLACEMENT_CASES", &cases)
	pol := []policy.Policy{{
		Name: "tenant", Tables: []string{"O"},
		Predicate: "{}.tid = :tid", ParamName: "tid", ParamType: "bigint",
	}}
	if _, isPG := any(postgres.Profile{}).(dialect.CaseInsensitiveIdents); !isPG {
		// PostgreSQL folds the unquoted name before the policy sees it.
		pol[0].Tables = append(pol[0].Tables, "o")
	}
	for _, d := range []struct {
		name string
		p    dialect.LexerProfile
		fe   dialect.Frontend
	}{
		{"postgres", postgres.Profile{}, postgres.Frontend{}},
		{"mysql", mysql.Profile{}, mysql.Frontend{}},
		{"sqlite", sqlite.Profile{}, sqlite.Frontend{}},
	} {
		n, woven, skipped, bad := 0, 0, 0, 0
		for _, c := range cases {
			if d.name == "sqlite" && !c.Explicit {
				skipped++ // parses, but as a left-deep tree
				continue
			}
			sql := "SELECT 1 AS one FROM " + c.From + " WHERE TRUE"
			if _, err := d.fe.Parse(sql); err != nil {
				if d.name == "postgres" {
					t.Fatalf("parse %s: %v", sql, err)
				}
				skipped++ // no FULL (MySQL), no RIGHT/FULL (rqlite)
				continue
			}
			n++
			res := policy.Weave(d.p, d.fe, pol, scan(t, d.p, sql))
			got := ""
			if len(res.Diags) == 0 {
				r, err := ast.Render(d.p, res.Query, nil)
				if err != nil {
					t.Fatal(err)
				}
				got = strings.ReplaceAll(strings.TrimSpace(r.SQL), "$1", "?")
				woven++
			}
			if got != c.Want {
				if bad++; bad <= 5 {
					t.Errorf("%s: %s\n got %q %+v\nwant %q", d.name, sql, got, res.Diags, c.Want)
				}
			}
		}
		t.Logf("%s: %d compared (%d woven), %d skipped, %d mismatches", d.name, n, woven, skipped, bad)
	}
}

func TestNullabilityConformance(t *testing.T) {
	var cases []struct {
		Mode    string
		SQL     string
		NotNull map[string]map[string]bool
		Cols    []struct {
			Table, Col string
			NonNull    bool
		}
	}
	load(t, "SMT_NULLABILITY_CASES", &cases)
	n, nonNull, bad := map[string]int{}, 0, 0
	for _, c := range cases {
		cat := &cache.Catalog{}
		for i, name := range []string{"A", "B", "C"} {
			nn := c.NotNull[name]
			cat.Tables = append(cat.Tables, cache.Table{
				Schema: "public", Name: strings.ToLower(name), OID: uint32(100 + i),
				Cols: []cache.Column{
					{Name: "id", Att: 1},
					{Name: "k", Att: 2, NotNull: nn["k"]},
					{Name: strings.ToLower(name) + "v", Att: 3, NotNull: nn["v"]},
				},
			})
		}
		var desc dialect.Desc
		for _, col := range c.Cols {
			cd := dialect.ColumnDesc{Name: "c"}
			if c.Mode != "agg" {
				cd.SrcRel = uint32(100 + strings.Index("ABC", col.Table))
				cd.SrcAtt = 2
				if col.Col == "v" {
					cd.SrcAtt = 3
				}
			}
			desc.Columns = append(desc.Columns, cd)
		}
		r, err := ast.Render(postgres.Profile{}, scan(t, postgres.Profile{}, c.SQL), nil)
		if err != nil {
			t.Fatalf("render %s: %v", c.SQL, err)
		}
		tree, err := postgres.Frontend{}.Parse(r.SQL)
		if err != nil {
			t.Fatalf("parse %s: %v", r.SQL, err)
		}
		got := nullability.AnalyzeVerdicts(tree, r, desc, cat, nil)
		for i, v := range got {
			n[c.Mode]++
			if !v.Nullable {
				nonNull++
			}
			if v.Nullable == c.Cols[i].NonNull {
				if bad++; bad <= 5 {
					t.Errorf("%s\ncolumn %d (%+v): analyzer nullable=%v (%s)", c.SQL, i, c.Cols[i], v.Nullable, v.Reason)
				}
			}
		}
	}
	t.Logf("columns compared %v, judged non-null %d, mismatches %d", n, nonNull, bad)
}
