package codegen

import (
	"strings"
	"testing"

	"github.com/moznion/go-sqletch/internal/diagnostics"
	"github.com/moznion/go-sqletch/internal/dialect"
	"github.com/moznion/go-sqletch/internal/dialect/postgres"
)

// A predicate constructor declares its arguments as "name type" and
// passes them on by bare name; both must be the same identifier. A
// parameter whose Go name is one initialism (ID, URL) used to be
// declared as "iD" and used as "id", so the constructor did not compile.
func TestGenerate_PredicateArgNamedByInitialism(t *testing.T) {
	for pred, want := range map[string]string{
		"t.tenant_id = :id":                       "func PickTenant(id int64) PickScope {",
		"t.tenant_id = :url":                      "func PickTenant(url int64) PickScope {",
		"t.tenant_id = :id AND t.id >= :owner_id": "func PickTenant(id int64, ownerID int64) PickScope {",
		"t.tenant_id = :http_server_id":           "func PickTenant(httpServerID int64) PickScope {",
		"t.tenant_id = :x":                        "func PickTenant(x int64) PickScope {",
	} {
		t.Run(pred, func(t *testing.T) {
			q := scanOne(t, "-- name: Pick :many\nSELECT t.id FROM t\nWHERE TRUE\n  AND @filter-tree!(scope)\n@predicate(tenant)\n"+pred+"\n@end;\n")
			types := map[string]dialect.TypeRef{}
			for _, n := range q.ParamOrder {
				types[n] = dialect.TypeRef{OID: 20}
			}
			files, diags := Generate(Options{Package: "gen"}, postgres.TypeMap{}, []QueryInput{{
				Q: q, Frags: BuildFrags(postgres.Profile{}, q),
				Columns:    []dialect.ColumnDesc{{Name: "id", Type: dialect.TypeRef{OID: 20}}},
				Nullable:   []bool{false},
				ParamTypes: types,
			}})
			if diagnostics.HasErrors(diags) {
				t.Fatalf("generate: %+v", diags)
			}
			src := string(files["pick.sql.gen.go"])
			if !strings.Contains(src, want) {
				t.Errorf("want %q in:\n%s", want, src)
			}
			buildGenerated(t, map[string]map[string][]byte{"gen": files})
		})
	}
}
