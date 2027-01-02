package cli

import (
	"testing"

	"github.com/moznion/go-sqletch/internal/ast"
	"github.com/moznion/go-sqletch/internal/cache"
	"github.com/moznion/go-sqletch/internal/config"
	"github.com/moznion/go-sqletch/internal/diagnostics"
	"github.com/moznion/go-sqletch/internal/dialect"
	"github.com/moznion/go-sqletch/internal/policy"
	"github.com/moznion/go-sqletch/internal/template"
)

// A parameter whose type differs is one finding, however many renderings
// show it and however many checks read the types.
func TestResolvedChecks_ParameterDisagreementIsReportedOnce(t *testing.T) {
	int4, int8 := dialect.TypeRef{OID: 23, Name: "int4"}, dialect.TypeRef{OID: 20, Name: "int8"}
	cat := &cache.Catalog{Inheritance: cache.InheritanceVersion, Tables: []cache.Table{
		{Schema: "public", Name: "docs", OID: 1, Cols: []cache.Column{{Name: "id", Att: 1}, {Name: "org_id", Att: 2}}},
	}}
	const head = "-- name: Q :many\nSELECT d.id FROM docs AS d WHERE d.id > 0"
	for name, tt := range map[string]struct {
		src string
		// types returns the parameter types of the rendering at i.
		types func(i int) []dialect.TypeRef
	}{
		"two predicates, in every rendering": {
			src: head + " AND @filter-tree(f)\n@predicate(a)\nd.id = :v\n@predicate(b)\nd.id::bigint = :v\n@end\n" +
				"@choose(s)\n@case(x)\nORDER BY d.id\n@case(y)\nORDER BY d.org_id\n@end;\n",
			types: func(int) []dialect.TypeRef { return []dialect.TypeRef{int4, int8} },
		},
		"two cases against the first": {
			src: head + "\n@choose(s)\n@case(x)\nORDER BY d.id + :v\n@case(y)\nORDER BY :v + d.id\n@case(z)\nORDER BY d.org_id + :v\n@end;\n",
			types: func(i int) []dialect.TypeRef {
				return []dialect.TypeRef{[]dialect.TypeRef{int4, int8, int8}[i]}
			},
		},
	} {
		t.Run(name, func(t *testing.T) {
			drv := driverFor(config.Config{Dialect: "postgres"})
			f, diags := template.NewScanner(drv.profile).ScanFile("q.sql", []byte(tt.src))
			if len(diags) != 0 {
				t.Fatalf("scan: %+v", diags)
			}
			q := f.Queries[0]
			rs, err := ast.Renderings(drv.profile, q)
			if err != nil {
				t.Fatal(err)
			}
			descs := make([]dialect.Desc, len(rs))
			for i, r := range rs {
				descs[i] = dialect.Desc{
					Params:  tt.types(i)[:len(r.ParamsSeq)],
					Columns: []dialect.ColumnDesc{{Name: "id", Type: int4}},
				}
			}
			_, diags, err = resolvedChecks(drv, "postgres", nil, q, rs, descs, policy.NewCatalogRelations(drv.profile, cat), nil, false)
			if err != nil {
				t.Fatal(err)
			}
			if len(diags) != 1 || diags[0].Code != diagnostics.CodeParamAgreement {
				t.Fatalf("want SQLETCH211 once, got %+v", diags)
			}
			// The two uses can be in one rendering (two predicates).
			const want = `parameter ":v" is typed int4 in one place and int8 in another; all its uses must agree, in every rendering (premise P1)`
			if diags[0].Message != want {
				t.Errorf("message %q, want %q", diags[0].Message, want)
			}
		})
	}
}
