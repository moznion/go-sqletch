package codegen

import (
	"go/ast"
	"go/parser"
	"go/token"
	"sort"
	"strings"
	"testing"

	"github.com/moznion/go-sqletch/internal/diagnostics"
	"github.com/moznion/go-sqletch/internal/dialect"
	"github.com/moznion/go-sqletch/internal/dialect/mysql"
	"github.com/moznion/go-sqletch/internal/dialect/postgres"
	"github.com/moznion/go-sqletch/internal/dialect/sqlite"
	"github.com/moznion/go-sqletch/internal/template"
	"github.com/moznion/go-sqletch/runtime"
)

// registryCorpus exercises every construct that declares package-level
// names: @choose, @order-by, @filter-tree (required and optional), @in,
// row and params structs, and an unexported query name.
var registryCorpus = []string{
	"-- name: Pick :many\nSELECT t.id FROM t\nWHERE TRUE\n  AND @filter-tree!(scope)\n@predicate(tenant)\nt.tenant_id = :tenant_id\n@predicate(status)\nt.status = :status\n@end\n@choose(sort)\n@case(newest)\nORDER BY t.id DESC\n@default\nORDER BY t.id ASC\n@end;\n",
	"-- name: Loose :many\nSELECT t.id FROM t\nWHERE TRUE\n  AND @filter-tree(criteria)\n@predicate(tenant)\nt.tenant_id = :tenant_id\n@end\n@order-by(sort)\n@key(id)\nt.id\n@default\nORDER BY t.id ASC\n@end;\n",
	"-- name: lower :many\nSELECT t.id FROM t\nWHERE TRUE\n  AND @filter-tree!(scope)\n@predicate(tenant)\nt.tenant_id = :tenant_id\n@end;\n",
	"-- name: Touch :exec\nUPDATE t SET status = :status WHERE t.id = :id;\n",
	"-- name: One :maybe-one\nSELECT t.id FROM t WHERE t.id = :id;\n",
}

func registryInputs(t *testing.T, profile dialect.LexerProfile, expanded bool) []QueryInput {
	t.Helper()
	intType := intTypeOf(t, profile)
	var inputs []QueryInput
	for _, src := range registryCorpus {
		q := scanOne(t, src)
		types := map[string]dialect.TypeRef{}
		for _, name := range q.ParamOrder {
			types[name] = intType
		}
		in := QueryInput{Q: q, Frags: BuildFrags(profile, q), ParamTypes: types}
		if q.Annotation != template.AnnotationExec {
			in.Columns = []dialect.ColumnDesc{{Name: "id", Type: intType}}
			in.Nullable = []bool{false}
		}
		if expanded && !strings.Contains(src, "@filter-tree") && !strings.Contains(src, "@choose") {
			sqlText, idx := runtime.Compose(in.Frags, runtime.ShapeKey{})
			in.ExpandedShapes = map[string]runtime.Expanded{runtime.ShapeKey{}.String(): {SQL: sqlText, ArgIdx: idx}}
		}
		inputs = append(inputs, in)
	}
	return inputs
}

// intTypeOf is a 64-bit integer type of the profile's dialect.
func intTypeOf(t *testing.T, profile dialect.LexerProfile) dialect.TypeRef {
	t.Helper()
	var tr dialect.TypeRef
	ok := true
	switch profile.(type) {
	case mysql.Profile:
		tr, ok = mysql.TypeMap{}.TypeByName("bigint")
	case sqlite.Profile:
		tr, ok = sqlite.TypeMap{}.TypeByName("integer")
	default:
		tr = dialect.TypeRef{OID: 20}
	}
	if !ok {
		t.Fatal("no integer type")
	}
	return tr
}

// topLevelIdents parses a generated package and returns every identifier
// it declares at package level (methods are not package-level names).
func topLevelIdents(t *testing.T, files map[string][]byte) []string {
	t.Helper()
	seen := map[string]bool{}
	fset := token.NewFileSet()
	for name, src := range files {
		f, err := parser.ParseFile(fset, name, src, 0)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		for _, d := range f.Decls {
			switch d := d.(type) {
			case *ast.FuncDecl:
				if d.Recv == nil {
					seen[d.Name.Name] = true
				}
			case *ast.GenDecl:
				for _, s := range d.Specs {
					switch s := s.(type) {
					case *ast.TypeSpec:
						seen[s.Name.Name] = true
					case *ast.ValueSpec:
						for _, n := range s.Names {
							if n.Name != "_" {
								seen[n.Name] = true
							}
						}
					}
				}
			}
		}
	}
	out := make([]string, 0, len(seen))
	for n := range seen {
		out = append(out, n)
	}
	sort.Strings(out)
	return out
}

// Every identifier the emitter declares at package level must have gone
// through the package's name registry: a name written without a claim is
// a name two constructs can both produce, which is a package that does
// not compile instead of SQLETCH310. The test reads the generated Go, so
// a new emitted name fails here until it is claimed.
func TestGenerate_EveryPackageLevelNameIsClaimed(t *testing.T) {
	type variant struct {
		name   string
		opts   Options
		tm     dialect.TypeMap
		inputs []QueryInput
	}
	pgEnums := append(registryInputs(t, postgres.Profile{}, false), enumInputs(t)...)
	for _, v := range []variant{
		{"postgres", Options{Package: "gen"}, postgres.TypeMap{}, pgEnums},
		{"postgres expanded", Options{Package: "gen"}, postgres.TypeMap{}, registryInputs(t, postgres.Profile{}, true)},
		{"mysql", Options{Package: "gen", Style: runtime.StyleQuestion, Explain: runtime.ExplainMySQL}, mysql.TypeMap{}, registryInputs(t, mysql.Profile{}, false)},
		{"sqlite", Options{Package: "gen", Style: runtime.StyleQuestion, Explain: runtime.ExplainSQLite}, sqlite.TypeMap{}, registryInputs(t, sqlite.Profile{}, false)},
	} {
		t.Run(v.name, func(t *testing.T) {
			files, diags, claimed := generatePackage(v.opts, v.tm, v.inputs)
			if diagnostics.HasErrors(diags) {
				t.Fatalf("generate: %+v", diags)
			}
			idents := topLevelIdents(t, files)
			if len(idents) < 20 {
				t.Fatalf("the corpus declares too few names to be a check: %v", idents)
			}
			for _, n := range idents {
				if !claimed[n] {
					t.Errorf("%s is declared at package level but was never claimed", n)
				}
			}
		})
	}
}

// The per-query fragment (or shape) table is a package-level variable
// named after the query. With an unexported query name a construct can
// produce the same name; that is SQLETCH310, never "redeclared".
func TestGenerate_QueryTableNameCollision(t *testing.T) {
	tree := func(mode, param string) string {
		return "-- name: pick :many\nSELECT t.id FROM t\nWHERE TRUE\n  AND @filter-tree" + mode + "(" + param + ")\n@predicate(tenant)\nt.tenant_id = :tenant_id\n@end;\n"
	}
	for name, c := range map[string]struct {
		src      string
		expanded bool
	}{
		"required tree type and the fragment table":    {tree("!", "frags"), false},
		"optional tree type and the fragment table":    {tree("", "frags"), false},
		"predicate constructor and the fragment table": {"-- name: pick :many\nSELECT t.id FROM t\nWHERE TRUE\n  AND @filter-tree!(scope)\n@predicate(frags)\nt.tenant_id = :tenant_id\n@end;\n", false},
		"@choose type and the fragment table":          {"-- name: pick :many\nSELECT t.id FROM t\n@choose(frags)\n@case(a)\nORDER BY t.id ASC\n@default\nORDER BY t.id DESC\n@end;\n", false},
		"@choose type and the shape table":             {"-- name: pick :many\nSELECT t.id FROM t\n@choose(shapes)\n@case(a)\nORDER BY t.id ASC\n@default\nORDER BY t.id DESC\n@end;\n", true},
	} {
		for _, style := range []struct {
			name string
			opts Options
			tm   dialect.TypeMap
			prof dialect.LexerProfile
		}{
			{"postgres", Options{Package: "gen"}, postgres.TypeMap{}, postgres.Profile{}},
			{"sqlite", Options{Package: "gen", Style: runtime.StyleQuestion, Explain: runtime.ExplainSQLite}, sqlite.TypeMap{}, sqlite.Profile{}},
		} {
			t.Run(name+"/"+style.name, func(t *testing.T) {
				q := scanOne(t, c.src)
				intType := intTypeOf(t, style.prof)
				in := QueryInput{
					Q: q, Frags: BuildFrags(style.prof, q),
					Columns:    []dialect.ColumnDesc{{Name: "id", Type: intType}},
					Nullable:   []bool{false},
					ParamTypes: map[string]dialect.TypeRef{"tenant_id": intType},
				}
				if c.expanded {
					in.ExpandedShapes = map[string]runtime.Expanded{}
				}
				files, diags := Generate(style.opts, style.tm, []QueryInput{in})
				if hasCode(diags, diagnostics.CodeNameCollision) {
					return
				}
				if diagnostics.HasErrors(diags) {
					t.Fatalf("want %s, got %+v", diagnostics.CodeNameCollision, diags)
				}
				out, err := buildGeneratedOutput(t, map[string]map[string][]byte{"gen": files})
				t.Fatalf("want %s, got %+v; the generated package builds with: %v\n%s", diagnostics.CodeNameCollision, diags, err, out)
			})
		}
	}
}

// A predicate parameter becomes an argument of the predicate's
// constructor, whose body names the tree type and the runtime package.
// An argument spelled like either would shadow it.
func TestGenerate_PredicateArgDoesNotShadow(t *testing.T) {
	for name, c := range map[string]struct{ query, pred, want string }{
		"the tree type of an unexported query": {"pick", "t.tenant_id = :pick_scope", "func pickTenant(pickScopeArg int64) pickScope {"},
		"the runtime package":                  {"Pick", "t.tenant_id = :runtime", "func PickTenant(runtimeArg int64) PickScope {"},
		"a Go keyword":                         {"Pick", "t.tenant_id = :type", "func PickTenant(typeArg int64) PickScope {"},
		"a Go keyword next to another":         {"Pick", "t.tenant_id = :func AND t.id >= :range", "func PickTenant(funcArg int64, rangeArg int64) PickScope {"},
		"an exported query's prefix is free":   {"Pick", "t.tenant_id = :pick_scope", "func PickTenant(pickScope int64) PickScope {"},
		"an ordinary name is kept":             {"pick", "t.tenant_id = :tenant_id", "func pickTenant(tenantID int64) pickScope {"},
	} {
		t.Run(name, func(t *testing.T) {
			q := scanOne(t, "-- name: "+c.query+" :many\nSELECT t.id FROM t\nWHERE TRUE\n  AND @filter-tree!(scope)\n@predicate(tenant)\n"+c.pred+"\n@end;\n")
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
			src := string(files[pascalToSnake(c.query)+".sql.gen.go"])
			if !strings.Contains(src, c.want) {
				t.Errorf("want %q in:\n%s", c.want, src)
			}
			buildGenerated(t, map[string]map[string][]byte{"gen": files})
		})
	}

	// Two parameters that end on one argument name are refused.
	t.Run("two parameters, one argument name", func(t *testing.T) {
		q := scanOne(t, "-- name: Pick :many\nSELECT t.id FROM t\nWHERE TRUE\n  AND @filter-tree!(scope)\n@predicate(tenant)\nt.tenant_id = :runtime AND t.id >= :runtime_arg\n@end;\n")
		_, diags := Generate(Options{Package: "gen"}, postgres.TypeMap{}, []QueryInput{{
			Q: q, Frags: BuildFrags(postgres.Profile{}, q),
			Columns:    []dialect.ColumnDesc{{Name: "id", Type: dialect.TypeRef{OID: 20}}},
			Nullable:   []bool{false},
			ParamTypes: map[string]dialect.TypeRef{"runtime": {OID: 20}, "runtime_arg": {OID: 20}},
		}})
		if !hasCode(diags, diagnostics.CodeNameCollision) {
			t.Fatalf("want %s, got %+v", diagnostics.CodeNameCollision, diags)
		}
	})
}

// A required argument of an unexported query can be spelled like one of
// the query's own unexported types, which the method body names.
func TestGenerate_RequiredArgDoesNotShadowQueryTypes(t *testing.T) {
	q := scanOne(t, "-- name: pick :many\nSELECT t.id FROM t\nWHERE TRUE\n  AND @filter-tree!(pick_row)\n@predicate(tenant)\nt.tenant_id = :tenant_id\n@end;\n")
	files, diags := Generate(Options{Package: "gen"}, postgres.TypeMap{}, []QueryInput{{
		Q: q, Frags: BuildFrags(postgres.Profile{}, q),
		Columns:    []dialect.ColumnDesc{{Name: "id", Type: dialect.TypeRef{OID: 20}}},
		Nullable:   []bool{false},
		ParamTypes: map[string]dialect.TypeRef{"tenant_id": {OID: 20}},
	}})
	if diagnostics.HasErrors(diags) {
		t.Fatalf("generate: %+v", diags)
	}
	if got := argIdent("pick_row", "pick"); got != "pickRowArg" {
		t.Errorf("argIdent = %q, want pickRowArg", got)
	}
	buildGenerated(t, map[string]map[string][]byte{"gen": files})
}
