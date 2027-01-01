package cli

import (
	"context"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/moznion/go-sqletch/internal/config"
	"github.com/moznion/go-sqletch/internal/diagnostics"
)

const twoTargets = `targets:
  - queries: ["app/signin/queries/q.sql"]
    output: {package: gen, path: "ONE"}
  - queries: ["app/signup/queries/other.sql"]
    output: {package: gen, path: "TWO"}
`

// generate refuses two targets in one directory before either removes the
// other's files. Whether two names differing in case are one directory is
// known only to the filesystem, so that form is found when the directory
// exists.
func TestGenerate_TwoTargetsInOneDirectory(t *testing.T) {
	for _, tc := range []struct{ one, two string }{
		{"gen", "./gen"},
		{"Gen", "gen"},
	} {
		t.Run(tc.one+" and "+tc.two, func(t *testing.T) {
			cfg := writeFanOutProject(t, strings.NewReplacer("ONE", tc.one, "TWO", tc.two).Replace(twoTargets))
			if err := os.Rename(filepath.Join(cfg.Dir, "app", "signup", "queries", "q.sql"),
				filepath.Join(cfg.Dir, "app", "signup", "queries", "other.sql")); err != nil {
				t.Fatal(err)
			}
			// A file that an earlier run generated for the second target.
			old := filepath.Join(cfg.Dir, tc.two, "other.gen.go")
			if err := os.MkdirAll(filepath.Dir(old), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(old, []byte("package gen\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			oneDirectory := tc.two == "./gen" || caseInsensitive(t, cfg.Dir)
			res, err := Run(context.Background(), cfg, ModeGenerate, RunOptions{})
			if err != nil {
				t.Fatal(err)
			}
			if got := hasCode(res.Diags, diagnostics.CodeTargetCollision); got != oneDirectory {
				t.Errorf("SQLETCH315 = %v, want %v: %+v", got, oneDirectory, res.Diags)
			}
			if oneDirectory {
				entries, err := os.ReadDir(filepath.Dir(old))
				if err != nil || len(entries) != 1 || entries[0].Name() != filepath.Base(old) {
					t.Errorf("a refused run changed the directory: %v, %v", entries, err)
				}
				return
			}
			for _, p := range []string{tc.one, tc.two} {
				if _, err := os.Stat(filepath.Join(cfg.Dir, p, "search_users.sql.gen.go")); err != nil {
					t.Error(err)
				}
			}
		})
	}
}

// A package was generated into gen; then a target for Gen joins, with a
// query of the same name. The refused run leaves every file as it was:
// generated code, cache entries and expanded SQL, which are all kept under
// the output path.
func TestGenerate_RefusedSecondTargetKeepsEveryFile(t *testing.T) {
	const second = `  - queries: ["app/signup/queries/q.sql"]
    output: {package: gen, path: "gen"}
static_expansion:
  queries: [SearchUsers]
`
	cfg := writeFanOutProject(t, "targets:\n"+second)
	if !caseInsensitive(t, cfg.Dir) {
		t.Skip("gen and Gen are two directories here")
	}
	mustGenerate(t, cfg)
	raw, err := os.ReadFile(cfg.Path)
	if err != nil {
		t.Fatal(err)
	}
	joined := strings.Replace(string(raw), "targets:\n", "targets:\n  - queries: [\"app/signin/queries/q.sql\"]\n    output: {package: gen, path: \"Gen\"}\n", 1)
	if err := os.WriteFile(cfg.Path, []byte(joined), 0o644); err != nil {
		t.Fatal(err)
	}
	query := filepath.Join(cfg.Dir, "app", "signin", "queries", "q.sql")
	if err := os.WriteFile(query, []byte(strings.Replace(nativeCLIQuery, "u.nick", "u.nick AS nick", 1)), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg, diags := config.Load(cfg.Path)
	if diagnostics.HasErrors(diags) {
		t.Fatalf("config: %+v", diags)
	}
	before := fileContents(t, cfg.Dir)
	for _, mode := range []Mode{ModeGenerate, ModeCheck} {
		res, err := Run(context.Background(), cfg, mode, RunOptions{})
		if err != nil {
			t.Fatal(err)
		}
		if !hasCode(res.Diags, diagnostics.CodeTargetCollision) {
			t.Errorf("mode %v: want SQLETCH315, got %+v", mode, res.Diags)
		}
		if after := fileContents(t, cfg.Dir); !maps.Equal(before, after) {
			for name := range after {
				if before[name] != after[name] {
					t.Errorf("mode %v: the refused run wrote %s", mode, name)
				}
			}
			for name := range before {
				if _, ok := after[name]; !ok {
					t.Errorf("mode %v: the refused run removed %s", mode, name)
				}
			}
		}
	}
}

// fileContents maps every file below dir to its content.
func fileContents(t *testing.T, dir string) map[string]string {
	t.Helper()
	out := map[string]string{}
	err := filepath.WalkDir(dir, func(p string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		b, err := os.ReadFile(p)
		out[p] = string(b)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func caseInsensitive(t *testing.T, dir string) bool {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, "CaseProbe"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	_, err := os.Stat(filepath.Join(dir, "caseprobe"))
	return err == nil
}
