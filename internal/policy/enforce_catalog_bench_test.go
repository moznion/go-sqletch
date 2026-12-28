package policy

import (
	"fmt"
	"testing"

	"github.com/moznion/go-sqletch/internal/ast"
	"github.com/moznion/go-sqletch/internal/cache"
	"github.com/moznion/go-sqletch/internal/diagnostics"
	"github.com/moznion/go-sqletch/internal/dialect"
	"github.com/moznion/go-sqletch/internal/dialect/postgres"
	"github.com/moznion/go-sqletch/internal/template"
)

// benchCatalogs are the catalog shapes the catalog-aware enforcement is
// measured on: 200 tables each, with the inheritance record. They differ
// in the edges only.
func benchCatalogs() map[string]*cache.Catalog {
	const n = 200
	pub := func(i int) cache.RelName { return cache.RelName{Schema: "public", Name: fmt.Sprintf("t%03d", i)} }
	build := func(parents func(i int) []int) *cache.Catalog {
		cat := &cache.Catalog{}
		direct := map[cache.RelName][]cache.RelName{}
		for i := range n {
			cat.Tables = append(cat.Tables, cache.Table{Schema: "public", Name: pub(i).Name, OID: uint32(100 + i)})
			for _, p := range parents(i) {
				direct[pub(i)] = append(direct[pub(i)], pub(p))
			}
		}
		cat.SetInherits(direct)
		return cat
	}
	return map[string]*cache.Catalog{
		// No table inherits.
		"none": build(func(int) []int { return nil }),
		// One partitioned table with 199 partitions.
		"flat": build(func(i int) []int {
			if i == 0 {
				return nil
			}
			return []int{0}
		}),
		// Each table inherits from the one before it.
		"chain": build(func(i int) []int {
			if i == 0 {
				return nil
			}
			return []int{i - 1}
		}),
		// Every table past the first ten inherits from two of them.
		"multiple": build(func(i int) []int {
			if i < 10 {
				return nil
			}
			return []int{i % 10, (i + 3) % 10}
		}),
	}
}

type benchQuery struct {
	q    *template.QueryTemplate
	tree dialect.Tree
	r    ast.Rendering
}

// BenchmarkEnforceWithCatalog measures one pass of the catalog-aware
// enforcement over a project, the way a run makes it: the snapshot's
// relations are read once, then every query is judged against every
// policy. One iteration is 20 queries × 3 policies.
func BenchmarkEnforceWithCatalog(b *testing.B) {
	pols := []Policy{
		{Name: "tenant", Tables: []string{"t000", "t150"}, Predicate: "{}.tenant_id = :tenant_id", ParamName: "tenant_id", ParamType: "bigint"},
		{Name: "live", Tables: []string{"t005"}, Predicate: "{}.id > 0"},
		{Name: "region", Tables: []string{"t199"}, Predicate: "{}.id <> :region", ParamName: "region", ParamType: "bigint"},
	}
	var queries []benchQuery
	for i := range 20 {
		// Tables no policy designates: the queries weave cleanly, and
		// each one is judged against the whole catalog.
		a, c := 20+i*7, 21+i*7
		src := fmt.Sprintf("-- name: Q :many\nSELECT a.id FROM t%03d AS a JOIN t%03d AS c ON c.id = a.id\n", a, c)
		f, diags := template.NewScanner(postgres.Profile{}).ScanFile("q.sql", []byte(src))
		if diagnostics.HasErrors(diags) || len(f.Queries) != 1 {
			b.Fatalf("scan: %+v", diags)
		}
		res := Weave(postgres.Profile{}, postgres.Frontend{}, pols, f.Queries[0])
		if diagnostics.HasErrors(res.Diags) {
			b.Fatalf("weave: %+v", res.Diags)
		}
		r, err := ast.Render(postgres.Profile{}, res.Query, nil)
		if err != nil {
			b.Fatal(err)
		}
		tree, err := postgres.Frontend{}.Parse(r.SQL)
		if err != nil {
			b.Fatal(err)
		}
		queries = append(queries, benchQuery{res.Query, tree, r})
	}
	cats := benchCatalogs()
	for _, name := range []string{"none", "flat", "chain", "multiple"} {
		cat := cats[name]
		b.Run(name, func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				rel := NewCatalogRelations(postgres.Profile{}, cat)
				for _, q := range queries {
					EnforceWithRelations(postgres.Profile{}, postgres.Frontend{}, pols, q.q, q.tree, q.r, rel)
				}
			}
		})
	}
	// The same pass without a catalog: what the rest of the enforcement
	// costs.
	b.Run("no-catalog", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			for _, q := range queries {
				EnforceWithCatalog(postgres.Profile{}, postgres.Frontend{}, pols, q.q, q.tree, q.r, nil)
			}
		}
	})
}
