package policy

import (
	"strings"
	"testing"

	"github.com/moznion/go-sqletch/internal/ast"
	"github.com/moznion/go-sqletch/internal/cache"
	"github.com/moznion/go-sqletch/internal/diagnostics"
	"github.com/moznion/go-sqletch/internal/dialect/sqlite"
	"github.com/moznion/go-sqletch/internal/template"
)

// A catalog read from a file can name a content table without the columns
// that stand for its rowid. The read is refused all the same, and the hint
// shows no join, since none can be written (design 14 §11.28).
func TestEnforceVirtualRead_ContentWithoutRowidColumns(t *testing.T) {
	main := func(name string) cache.RelName { return cache.RelName{Schema: "main", Name: name} }
	for _, tc := range []struct {
		name, src string
		columns   []string
		join      bool
	}{
		{"with a column", "SELECT d.body FROM docs AS d", []string{"id"}, true},
		{"none", "SELECT d.body FROM docs AS d", nil, false},
		{"none, joined", "SELECT d.body FROM docs AS d JOIN orders AS o ON o.id = d.rowid", nil, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cat := &cache.Catalog{
				Inheritance: sqlite.Profile{}.RelationsVersion(), ViewReads: true, ViewReadsVersion: sqlite.Profile{}.ViewReadsVersion(),
				Tables: []cache.Table{
					{Schema: "main", Name: "docs", OID: 1, Reads: []cache.RelName{main("orders")},
						ContentRowid: &cache.ContentRowid{Table: main("orders"), Columns: tc.columns}},
					{Schema: "main", Name: "orders", OID: 2},
				},
			}
			pol := tenantPolicy()
			f, diags := template.NewScanner(sqlite.Profile{}).ScanFile("q.sql", []byte("-- name: Q :many\n"+tc.src+"\n"))
			if diagnostics.HasErrors(diags) {
				t.Fatalf("scan: %+v", diags)
			}
			res := Weave(sqlite.Profile{}, sqlite.Frontend{}, []Policy{pol}, f.Queries[0])
			noDiags(t, res)
			r, err := ast.Render(sqlite.Profile{}, res.Query, nil)
			if err != nil {
				t.Fatal(err)
			}
			tree, err := sqlite.Frontend{}.Parse(r.SQL)
			if err != nil {
				t.Fatal(err)
			}
			got := EnforceWithCatalog(sqlite.Profile{}, sqlite.Frontend{}, []Policy{pol}, res.Query, tree, r, cat)
			if len(got) != 1 || got[0].Code != diagnostics.CodePolicyViewRead {
				t.Fatalf("%+v, want one SQLETCH134", got)
			}
			if join := strings.Contains(got[0].Hint, "by rowid"); join != tc.join {
				t.Errorf("the hint shows a join: %v, want %v: %s", join, tc.join, got[0].Hint)
			}
		})
	}
}
