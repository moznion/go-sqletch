package codegen

import (
	"strings"
	"testing"

	"github.com/moznion/go-sqletch/internal/dialect"
	"github.com/moznion/go-sqletch/internal/dialect/postgres"
)

// Two blocks of one @choose parameter share one field and one type, and
// both the query method and its Explain sibling give them one ordinal.
func TestGenerate_CoupledChooseBlocks(t *testing.T) {
	q := scanOne(t, conformanceCorpus[len(conformanceCorpus)-1])
	if q.Name != "Coupled" {
		t.Fatalf("the last template of the corpus is %s", q.Name)
	}
	files, diags := Generate(Options{Package: "gen"}, postgres.TypeMap{}, []QueryInput{{
		Q:     q,
		Frags: BuildFrags(postgres.Profile{}, q),
		ParamTypes: map[string]dialect.TypeRef{
			"suffix": {OID: 25, Name: "text"}, "tenant_id": {OID: 20, Name: "int8"}},
		Columns: []dialect.ColumnDesc{
			{Name: "v", Type: dialect.TypeRef{OID: 25, Name: "text"}},
			{Name: "n", Type: dialect.TypeRef{OID: 20, Name: "int8"}}},
		Nullable: []bool{false, false},
	}})
	if len(diags) != 0 {
		t.Fatalf("generate diagnostics: %+v", diags)
	}
	var src strings.Builder
	for _, body := range files {
		src.Write(body)
	}
	for part, want := range map[string]int{
		"type CoupledGrp int":                     1,
		"Grp      CoupledGrp":                     1,
		"key.Choices = []uint8{ord0, ord0, ord1}": 2,
	} {
		if n := strings.Count(src.String(), part); n != want {
			t.Errorf("%q occurs %d times, want %d", part, n, want)
		}
	}
	buildGenerated(t, map[string]map[string][]byte{"gen": files})
}
