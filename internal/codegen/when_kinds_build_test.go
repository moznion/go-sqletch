package codegen

import (
	"strings"
	"testing"

	"github.com/moznion/go-sqletch/internal/diagnostics"
	"github.com/moznion/go-sqletch/internal/dialect"
	"github.com/moznion/go-sqletch/internal/dialect/postgres"
)

// Every combination of @when literals the scanner accepts for one
// parameter must generate guards that compile: the field has the type of
// the literal kind, and each comparison is against a literal of that kind.
func TestGenerate_WhenLiteralKindsCompile(t *testing.T) {
	when := func(conds ...string) string {
		var b strings.Builder
		for _, c := range conds {
			b.WriteString("@when(" + c + ")\n  AND t.id > 0\n@end\n")
		}
		return b.String()
	}
	var inputs []QueryInput
	fields := map[string]string{}
	for _, tc := range []struct {
		name, body, field string
	}{
		{"Strings", when("m = 'a'", "m = 'b'", "m != 'it''s'", "m <> ''"), "M string"},
		{"Integers", when("m = 1", "m = 2", "m != 0", "m = 9223372036854775807"), "M int64"},
		{"Booleans", when("m = true", "m = false", "m != TRUE"), "M bool"},
		{"Repeated", when("m = 1", "m = 1"), "M int64"},
		{"KindPerParam", when("a = 'x'", "b = 1", "c = true", "a = 'y'", "b = 2", "c = false"), "A string"},
	} {
		q := scanOne(t, "-- name: "+tc.name+" :many\nSELECT t.id FROM t\nWHERE TRUE\n"+tc.body+";\n")
		inputs = append(inputs, QueryInput{
			Q: q, Frags: BuildFrags(postgres.Profile{}, q),
			Columns:  []dialect.ColumnDesc{{Name: "id", Type: dialect.TypeRef{OID: 20}}},
			Nullable: []bool{false},
		})
		fields[tc.name] = tc.field
	}
	files, diags := Generate(Options{Package: "gen"}, postgres.TypeMap{}, inputs)
	if diagnostics.HasErrors(diags) {
		t.Fatalf("generate: %+v", diags)
	}
	var all strings.Builder
	for _, content := range files {
		all.Write(content)
	}
	for name, field := range fields {
		want := strings.Join(strings.Fields(field), " ")
		found := false
		for line := range strings.SplitSeq(all.String(), "\n") {
			if strings.HasPrefix(strings.Join(strings.Fields(line), " ")+" ", want+" ") {
				found = true
				break
			}
		}
		if !found {
			t.Errorf("%s: no field %q in the generated code", name, field)
		}
	}
	buildGenerated(t, map[string]map[string][]byte{"gen": files})
}
