package cli

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/moznion/go-sqletch/internal/config"
	"github.com/moznion/go-sqletch/internal/diagnostics"
)

const whenSQLiteSchema = "CREATE TABLE items (id INTEGER PRIMARY KEY, name TEXT NOT NULL, score REAL NOT NULL, " +
	"active BOOLEAN NOT NULL, payload BLOB NOT NULL, seen DATETIME NOT NULL);\n"

const whenMySQLSchema = `CREATE TABLE items (
    id      BIGINT AUTO_INCREMENT PRIMARY KEY,
    name    VARCHAR(64) NOT NULL,
    score   DOUBLE NOT NULL,
    active  BOOLEAN NOT NULL,
    small   TINYINT NOT NULL,
    payload BLOB NOT NULL,
    seen    DATETIME NOT NULL,
    note    TEXT NOT NULL
);
`

// whenQuery is one query whose parameter m binds in SQL (to column col,
// annotated sqlType) and is compared in @when with literal.
func whenQuery(name, col, sqlType, literal string) string {
	return fmt.Sprintf("-- name: %s :many\n-- @param m: %s\nSELECT i.id FROM items AS i\nWHERE i.%s = :m\n"+
		"@when(m = %s)\n  AND i.id > 0\n@end\nORDER BY i.id\nLIMIT 10;\n", name, sqlType, col, literal)
}

type whenCase struct {
	col, sqlType, literal string
	reject                bool
}

func (c whenCase) String() string { return c.sqlType + " vs " + c.literal }

// whenProject lays down a Tier 2 project (SQLite in process, or MySQL
// on the native oracle: neither needs a server) holding queries.
func whenProject(t *testing.T, dialectName string, queries string) config.Config {
	t.Helper()
	if dialectName == "mysql" {
		return writeNativeMySQLProject(t, t.TempDir(), whenMySQLSchema, queries)
	}
	return writeOfflineProject(t, map[string]string{
		"sqletch.yaml":  sqliteDollarYAML,
		"db/schema.sql": whenSQLiteSchema,
		"queries/q.sql": queries,
	})
}

// A @when parameter that also binds in SQL is a field of the SQL type's
// Go type, and the generated guard compares it with the literal. On the
// dialects whose parameter types come from `-- @param` annotations a
// literal of another kind is SQLETCH211 at generate time; the accepted
// pairs are proven by building the generated package.
func TestRun_WhenLiteralAgreesWithAnnotatedType(t *testing.T) {
	for dialectName, cases := range map[string][]whenCase{
		"sqlite": {
			{"id", "integer", "1", false},
			{"id", "integer", "9223372036854775807", false},
			{"name", "text", "'a'", false},
			{"score", "real", "2", false},
			{"active", "boolean", "true", false},
			{"id", "integer", "'a'", true},
			{"id", "integer", "true", true},
			{"name", "text", "1", true},
			{"name", "text", "false", true},
			{"score", "real", "'a'", true},
			{"active", "boolean", "1", true},
			{"active", "boolean", "'t'", true},
			{"payload", "blob", "'a'", true},
			{"seen", "datetime", "'2026-01-01'", true},
			{"seen", "datetime", "1", true},
		},
		"mysql": {
			{"id", "bigint", "1", false},
			{"name", "varchar(64)", "'a'", false},
			{"score", "double", "2", false},
			{"small", "tinyint", "127", false},
			// MySQL BOOLEAN is TINYINT(1): an int8 in Go.
			{"active", "boolean", "1", false},
			{"active", "boolean", "true", true},
			{"small", "tinyint", "128", true},
			{"id", "bigint", "'a'", true},
			{"name", "varchar(64)", "1", true},
			{"name", "varchar(64)", "true", true},
			{"payload", "blob", "'a'", true},
			{"seen", "datetime", "'2026-01-01'", true},
		},
	} {
		t.Run(dialectName, func(t *testing.T) {
			var accepted strings.Builder
			n := 0
			for _, c := range cases {
				if !c.reject {
					accepted.WriteString(whenQuery(fmt.Sprintf("Ok%d", n), c.col, c.sqlType, c.literal))
					accepted.WriteString("\n")
					n++
					continue
				}
				t.Run(c.String(), func(t *testing.T) {
					src := whenQuery("Bad", c.col, c.sqlType, c.literal)
					cfg := whenProject(t, dialectName, src)
					res, err := Run(context.Background(), cfg, ModeGenerate, RunOptions{})
					if err != nil {
						t.Fatal(err)
					}
					var found *diagnostics.Diagnostic
					for i, d := range res.Diags {
						if d.Code == diagnostics.CodeParamAgreement {
							found = &res.Diags[i]
						}
					}
					if found == nil {
						t.Fatalf("want SQLETCH211, got %+v", res.Diags)
					}
					// The span is the parameter's first occurrence.
					if got := src[found.Span.Start:found.Span.End]; !strings.Contains(got, "m") || found.Span.End-found.Span.Start > len(":m") {
						t.Errorf("span covers %q, want the parameter", got)
					}
					if !strings.Contains(found.Message, "@when") || found.Hint == "" {
						t.Errorf("message must state the rule and carry a rewrite: %+v", found)
					}
					if _, err := os.Stat(filepath.Join(cfg.Dir, "gen", "bad.sql.gen.go")); err == nil {
						t.Error("a rejected query must not be generated")
					}
				})
			}
			t.Run("accepted pairs build", func(t *testing.T) {
				cfg := whenProject(t, dialectName, accepted.String())
				res, err := Run(context.Background(), cfg, ModeGenerate, RunOptions{})
				if err != nil {
					t.Fatal(err)
				}
				if diagnostics.HasErrors(res.Diags) {
					t.Fatalf("diagnostics: %+v", res.Diags)
				}
				buildGeneratedDir(t, filepath.Join(cfg.Dir, "gen"))
			})
		})
	}
}

// A pure control parameter (compared in @when, never bound) keeps the
// literal's type on Tier 2 and needs no annotation.
func TestRun_WhenPureControlParamUnaffected(t *testing.T) {
	cfg := whenProject(t, "sqlite", "-- name: List :many\nSELECT i.id FROM items AS i\nWHERE TRUE\n"+
		"@when(mode = 'recent')\n  AND i.id > 100\n@end\n@when(flag = true)\n  AND i.active\n@end\n"+
		"@when(level != 3)\n  AND i.score > 0\n@end\nORDER BY i.id\nLIMIT 10;\n")
	res, err := Run(context.Background(), cfg, ModeGenerate, RunOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if diagnostics.HasErrors(res.Diags) {
		t.Fatalf("diagnostics: %+v", res.Diags)
	}
	buildGeneratedDir(t, filepath.Join(cfg.Dir, "gen"))
}

// A parameter bound only inside @predicate bodies is a constructor
// argument, not a params-struct field: a guard on it is SQLETCH112 on
// every dialect, before any code is generated.
func TestRun_WhenOnPredicateParam(t *testing.T) {
	for dialectName, typ := range map[string]string{"sqlite": "text", "mysql": "varchar(64)"} {
		for guardName, guard := range map[string]string{
			"when":       "@when(s = 'a')\n  AND i.id > 0\n@end\n",
			"if-present": "@if-present(s)\n  AND i.id > 0\n@endif\n",
		} {
			t.Run(dialectName+"/"+guardName, func(t *testing.T) {
				cfg := whenProject(t, dialectName, "-- name: Pick :many\n-- @param s: "+typ+"\nSELECT i.id FROM items AS i\n"+
					"WHERE TRUE\n  AND @filter-tree!(scope)\n@predicate(nm)\ni.name = :s\n@end\n"+guard+"ORDER BY i.id\nLIMIT 10;\n")
				res, err := Run(context.Background(), cfg, ModeGenerate, RunOptions{})
				if err != nil {
					t.Fatal(err)
				}
				if !hasCode(res.Diags, diagnostics.CodeChooseParamBinds) {
					t.Fatalf("want SQLETCH112, got %+v", res.Diags)
				}
			})
		}
	}
}

// A parameter compared in @when that never binds in SQL is typed by its
// `-- @param` annotation when it has one: an agreeing literal generates
// a field of the annotated type, a disagreeing one is SQLETCH211 at the
// annotation. A parameter bound only inside a @choose case is an
// ordinary field and may be compared.
func TestRun_WhenAnnotatedOrCaseBoundParam(t *testing.T) {
	const tail = "@when(mode = 1)\n  AND i.id > 0\n@end\n"
	ok := "-- name: Annotated :many\n-- @param mode: real\nSELECT i.id FROM items AS i\nWHERE TRUE\n" + tail +
		"ORDER BY i.id\nLIMIT 10;\n\n" +
		"-- name: CaseBound :many\n-- @param mode: integer\nSELECT i.id FROM items AS i\nWHERE TRUE\n" + tail +
		"@choose(sort)\n@case(shifted)\nORDER BY i.id + :mode\n@default\nORDER BY i.id\n@end\nLIMIT 10;\n"
	cfg := whenProject(t, "sqlite", ok)
	res, err := Run(context.Background(), cfg, ModeGenerate, RunOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if diagnostics.HasErrors(res.Diags) {
		t.Fatalf("diagnostics: %+v", res.Diags)
	}
	b, err := os.ReadFile(filepath.Join(cfg.Dir, "gen", "annotated.sql.gen.go"))
	if err != nil {
		t.Fatal(err)
	}
	if !regexp.MustCompile(`(?m)^\tMode\s+float64\b`).Match(b) {
		t.Errorf("an annotated control parameter must take the annotated type:\n%s", b)
	}
	buildGeneratedDir(t, filepath.Join(cfg.Dir, "gen"))

	src := "-- name: Bad :many\n-- @param mode: text\nSELECT i.id FROM items AS i\nWHERE TRUE\n" + tail + "ORDER BY i.id\nLIMIT 10;\n"
	cfg = whenProject(t, "sqlite", src)
	res, err = Run(context.Background(), cfg, ModeGenerate, RunOptions{})
	if err != nil {
		t.Fatal(err)
	}
	var found *diagnostics.Diagnostic
	for i, d := range res.Diags {
		if d.Code == diagnostics.CodeParamAgreement {
			found = &res.Diags[i]
		}
	}
	if found == nil {
		t.Fatalf("want SQLETCH211, got %+v", res.Diags)
	}
	if got := src[found.Span.Start:found.Span.End]; !strings.Contains(got, "@param mode: text") {
		t.Errorf("span covers %q, want the annotation", got)
	}
	if strings.Contains(found.Hint, ":mode") || !strings.Contains(found.Hint, "remove") {
		t.Errorf("hint must not name a bind that does not exist: %s", found.Hint)
	}
}

// On the dialects that expand @in lists the annotation names the
// ELEMENT type and the field is a slice of it, which no literal can be
// compared with.
func TestRun_WhenOnInListParam(t *testing.T) {
	for _, dialectName := range []string{"sqlite", "mysql"} {
		t.Run(dialectName, func(t *testing.T) {
			typ := map[string]string{"sqlite": "integer", "mysql": "bigint"}[dialectName]
			cfg := whenProject(t, dialectName, "-- name: Pick :many\n-- @param ids: "+typ+"\nSELECT i.id FROM items AS i\n"+
				"WHERE i.id @in(:ids)\n@when(ids = 1)\n  AND i.id > 0\n@end\nORDER BY i.id\nLIMIT 10;\n")
			res, err := Run(context.Background(), cfg, ModeGenerate, RunOptions{})
			if err != nil {
				t.Fatal(err)
			}
			if !hasCode(res.Diags, diagnostics.CodeParamAgreement) {
				t.Fatalf("want SQLETCH211, got %+v", res.Diags)
			}
		})
	}
}

// The editor reports the disagreement from the committed cache: the
// literal is not part of any rendering, so editing it keeps every
// oracle entry valid and the shared resolved pass runs offline.
func TestOfflineChecker_WhenLiteralDisagreement(t *testing.T) {
	cfg := whenProject(t, "sqlite", whenQuery("List", "id", "integer", "1"))
	res, err := Run(context.Background(), cfg, ModeGenerate, RunOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if diagnostics.HasErrors(res.Diags) {
		t.Fatalf("diagnostics: %+v", res.Diags)
	}
	path := filepath.Join(cfg.Dir, "queries", "q.sql")
	checker := NewOfflineChecker(cfg)
	clean, err := checker.Check(nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(clean.Diags[path]) != 0 {
		t.Fatalf("the committed query must be clean offline: %+v", clean.Diags[path])
	}
	edited, err := checker.Check(map[string][]byte{path: []byte(whenQuery("List", "id", "integer", "'a'"))})
	if err != nil {
		t.Fatal(err)
	}
	if !hasCode(edited.Diags[path], diagnostics.CodeParamAgreement) {
		t.Fatalf("want SQLETCH211 from the offline pass, got %+v", edited.Diags[path])
	}
}

// buildGeneratedDir builds one generated package in a scratch module
// that requires this repository, offline.
func buildGeneratedDir(t *testing.T, genDir string) {
	t.Helper()
	if testing.Short() {
		t.Skip("compile test skipped in -short")
	}
	if _, err := exec.LookPath("go"); err != nil {
		t.Skip("go toolchain not available")
	}
	repoRoot, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	entries, err := os.ReadDir(genDir)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(dir, "gen"), 0o755); err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		b, err := os.ReadFile(filepath.Join(genDir, e.Name()))
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "gen", e.Name()), b, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	// The parent's complete require graph keeps the read-only build
	// from resolving anything (see codegen's buildGenerated).
	parentMod, err := os.ReadFile(filepath.Join(repoRoot, "go.mod"))
	if err != nil {
		t.Fatal(err)
	}
	childMod := regexp.MustCompile(`(?m)^module .*$`).ReplaceAllString(string(parentMod), "module sqletchgen") +
		"\nrequire github.com/moznion/go-sqletch v0.0.0\n" +
		"replace github.com/moznion/go-sqletch => " + repoRoot + "\n"
	if err := os.WriteFile(filepath.Join(dir, "go.mod"), []byte(childMod), 0o644); err != nil {
		t.Fatal(err)
	}
	parentSum, err := os.ReadFile(filepath.Join(repoRoot, "go.sum"))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "go.sum"), parentSum, 0o644); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("go", "build", "./...")
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GOFLAGS=-mod=readonly", "GOPROXY=off")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("generated package failed to build: %v\n%s", err, out)
	}
}
