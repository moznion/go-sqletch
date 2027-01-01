package cli

import (
	"bytes"
	"context"
	"maps"
	"os"
	"path/filepath"
	"slices"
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
	cfg = addTarget(t, cfg, "  - queries: [\"app/signin/queries/q.sql\"]\n    output: {package: gen, path: \"Gen\"}\n")
	query := filepath.Join(cfg.Dir, "app", "signin", "queries", "q.sql")
	if err := os.WriteFile(query, []byte(strings.Replace(nativeCLIQuery, "u.nick", "u.nick AS nick", 1)), 0o644); err != nil {
		t.Fatal(err)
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

// Neither directory exists when the run starts, so nothing can be compared
// until they are created. The refused run has written no file: a cold run
// stops before the cache (env.json, catalog.json, entries), a run from a
// warm cache before the expanded SQL.
func TestGenerate_TwoSpellingsOfANewDirectory(t *testing.T) {
	const expansion = "static_expansion:\n  queries: [SearchUsers]\n"
	target := func(dir, path string) string {
		return "  - queries: [\"app/" + dir + "/queries/q.sql\"]\n    output: {package: gen, path: \"" + path + "\"}\n"
	}
	for _, tc := range []struct {
		name string
		warm bool
	}{
		{name: "cold"},
		{name: "warm", warm: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := writeFanOutProject(t, "targets:\n"+target("signup", "out/gen")+expansion)
			if !caseInsensitive(t, cfg.Dir) {
				t.Skip("gen and Gen are two directories here")
			}
			if tc.warm {
				mustGenerate(t, cfg)
				for _, made := range []string{"out", ".sqletch/expanded", ".sqletch/explain"} {
					if err := os.RemoveAll(filepath.Join(cfg.Dir, filepath.FromSlash(made))); err != nil {
						t.Fatal(err)
					}
				}
			}
			cfg = addTarget(t, cfg, target("signin", "out/Gen"))
			before := fileContents(t, cfg.Dir)

			// check creates no directory, so it cannot see the collision.
			if tc.warm {
				res, err := Run(context.Background(), cfg, ModeCheck, RunOptions{})
				if err != nil {
					t.Fatal(err)
				}
				if hasCode(res.Diags, diagnostics.CodeTargetCollision) {
					t.Errorf("check compared directories that do not exist: %+v", res.Diags)
				}
				if _, err := os.Lstat(filepath.Join(cfg.Dir, "out")); !os.IsNotExist(err) {
					t.Errorf("check created the output directory: %v", err)
				}
			}

			res, err := Run(context.Background(), cfg, ModeGenerate, RunOptions{})
			if err != nil {
				t.Fatal(err)
			}
			if tc.warm && !res.Offline {
				t.Error("the run was meant to use the committed cache only")
			}
			if !hasCode(res.Diags, diagnostics.CodeTargetCollision) {
				t.Errorf("want SQLETCH315, got %+v", res.Diags)
			}
			for name, content := range fileContents(t, cfg.Dir) {
				if before[name] != content {
					t.Errorf("the refused run wrote %s", name)
				}
			}
		})
	}
}

// The output directories are created before the first write on every
// filesystem: one that cannot be created ends the run with no file written.
func TestGenerate_OutputDirectoryComesBeforeTheCache(t *testing.T) {
	cfg := writeFanOutProject(t, `targets:
  - queries: ["app/signin/queries/q.sql"]
    output: {package: gen, path: "gen"}
`)
	if err := os.WriteFile(filepath.Join(cfg.Dir, "gen"), []byte("a file\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	before := fileContents(t, cfg.Dir)
	if _, err := Run(context.Background(), cfg, ModeGenerate, RunOptions{}); err == nil {
		t.Error("want an error: gen is a file")
	}
	if after := fileContents(t, cfg.Dir); !maps.Equal(before, after) {
		t.Errorf("the run wrote files before it had its output directory: %v", slices.Sorted(maps.Keys(after)))
	}
}

// An output directory that a capture makes absolute is refused before
// anything is created or written, the valid target's output included. check
// refuses it too.
func TestRun_AbsoluteOutputAfterSubstitution(t *testing.T) {
	cfg := writeFanOutProject(t, `targets:
  - queries: ["app/signin/queries/q.sql"]
    output: {package: gen, path: "gen"}
  - queries: ["(**)/app/signup/queries/q.sql"]
    output: {package: gen, path: "$1/sqletch-test-absolute-output"}
`)
	before := fileContents(t, cfg.Dir)
	for _, mode := range []Mode{ModeGenerate, ModeCheck} {
		res, err := Run(context.Background(), cfg, mode, RunOptions{})
		if err != nil {
			t.Fatal(err)
		}
		if !hasCode(res.Diags, diagnostics.CodePathEscape) || !diagnostics.HasErrors(res.Diags) {
			t.Errorf("mode %v: want the SQLETCH306 error, got %+v", mode, res.Diags)
		}
		if after := fileContents(t, cfg.Dir); !maps.Equal(before, after) {
			t.Errorf("mode %v: the refused run wrote files: %v", mode, slices.Sorted(maps.Keys(after)))
		}
		if _, err := os.Lstat(filepath.Join(cfg.Dir, "gen")); !os.IsNotExist(err) {
			t.Errorf("mode %v: the refused run created gen: %v", mode, err)
		}
	}
}

// `link/..` is the directory that holds the link, not the one above its
// target: the checked directory and the created one are the same. The
// absolute spelling is refused when the config is loaded.
func TestGenerate_OutputBackOutOfALink(t *testing.T) {
	for _, tc := range []struct{ name, pattern, path string }{
		{"relative", "app/signin/queries/q.sql", "link/../gen"},
		{"relative, capture", "(app)/signin/queries/q.sql", "$1/../link/../gen"},
		{"absolute", "app/signin/queries/q.sql", "{dir}/link/../gen"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := writeFanOutProject(t, "")
			outside := t.TempDir()
			if err := os.Mkdir(filepath.Join(outside, "sub"), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(filepath.Join(outside, "sub"), filepath.Join(cfg.Dir, "link")); err != nil {
				t.Skipf("no symlinks: %v", err)
			}
			raw, err := os.ReadFile(cfg.Path)
			if err != nil {
				t.Fatal(err)
			}
			path := strings.ReplaceAll(tc.path, "{dir}", filepath.ToSlash(cfg.Dir))
			yaml := strings.NewReplacer("(app/*)/queries/*.sql", tc.pattern, "path: $1/gen", "path: "+path).Replace(string(raw))
			if err := os.WriteFile(cfg.Path, []byte(yaml), 0o644); err != nil {
				t.Fatal(err)
			}
			want := ExitOK
			if tc.name == "absolute" {
				want = ExitDiagnostics
			}
			var out, errW bytes.Buffer
			if code := Generate(context.Background(), cfg.Path, false, RunOptions{}, &out, &errW); code != want {
				t.Errorf("exit code %d, want %d: %s", code, want, errW.String())
			}
			if _, err := os.Stat(filepath.Join(cfg.Dir, "gen", "db.gen.go")); (err == nil) != (want == ExitOK) {
				t.Errorf("generated into the project's gen: %v", err)
			}
			if got := fileContents(t, outside); len(got) != 0 {
				t.Errorf("files outside the project: %v", slices.Sorted(maps.Keys(got)))
			}
			if _, err := os.Lstat(filepath.Join(outside, "gen")); !os.IsNotExist(err) {
				t.Errorf("a directory was created outside the project: %v", err)
			}
		})
	}
}

// The command refuses a path that is absolute as written although the output
// holds a capture, with exit code 1 and nothing written.
func TestGenerateCommand_AbsoluteOutputPath(t *testing.T) {
	outside := filepath.Join(t.TempDir(), "gen")
	cfg := writeFanOutProject(t, "")
	raw, err := os.ReadFile(cfg.Path)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(cfg.Path, []byte(strings.Replace(string(raw), "path: $1/gen", "path: "+filepath.ToSlash(outside)+"/$1", 1)), 0o644); err != nil {
		t.Fatal(err)
	}
	before := fileContents(t, cfg.Dir)
	var out, errW bytes.Buffer
	if code := Generate(context.Background(), cfg.Path, false, RunOptions{}, &out, &errW); code != ExitDiagnostics {
		t.Errorf("exit code %d, want %d", code, ExitDiagnostics)
	}
	if !strings.Contains(errW.String(), "error[SQLETCH306]") {
		t.Errorf("want the SQLETCH306 error, got %s", errW.String())
	}
	if !maps.Equal(before, fileContents(t, cfg.Dir)) {
		t.Error("the refused run wrote into the project")
	}
	if _, err := os.Lstat(outside); !os.IsNotExist(err) {
		t.Errorf("the refused run created the directory outside the project: %v", err)
	}
}

// A path that leaves the project through a link is refused before any
// output directory is created, the valid target's included.
func TestGenerate_EscapingTargetCreatesNoDirectory(t *testing.T) {
	cfg := writeFanOutProject(t, `targets:
  - queries: ["app/signin/queries/q.sql"]
    output: {package: gen, path: "gen"}
  - queries: ["app/(signup)/queries/q.sql"]
    output: {package: gen, path: "link/$1"}
`)
	outside := t.TempDir()
	if err := os.Symlink(outside, filepath.Join(cfg.Dir, "link")); err != nil {
		t.Skipf("no symlinks: %v", err)
	}
	res, err := Run(context.Background(), cfg, ModeGenerate, RunOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if !hasCode(res.Diags, diagnostics.CodePathEscape) {
		t.Errorf("want SQLETCH306, got %+v", res.Diags)
	}
	for _, p := range []string{filepath.Join(cfg.Dir, "gen"), filepath.Join(outside, "signup")} {
		if _, err := os.Lstat(p); !os.IsNotExist(err) {
			t.Errorf("%s was created: %v", p, err)
		}
	}
}

// check fills an empty cache but creates no output directory.
func TestCheck_ColdRunCreatesNoOutputDirectory(t *testing.T) {
	for _, mode := range []Mode{ModeCheck, ModeCheckExhaustive} {
		cfg := writeFanOutProject(t, "")
		res, err := Run(context.Background(), cfg, mode, RunOptions{})
		if err != nil {
			t.Fatal(err)
		}
		if res.OracleMiss == 0 {
			t.Error("the run was meant to fill the cache")
		}
		for _, app := range []string{"signin", "signup"} {
			if _, err := os.Lstat(filepath.Join(cfg.Dir, "app", app, "gen")); !os.IsNotExist(err) {
				t.Errorf("mode %v created the output directory of %s: %v", mode, app, err)
			}
		}
	}
}

// addTarget puts one more target in front of the config's targets.
func addTarget(t *testing.T, cfg config.Config, target string) config.Config {
	t.Helper()
	raw, err := os.ReadFile(cfg.Path)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(cfg.Path, []byte(strings.Replace(string(raw), "targets:\n", "targets:\n"+target, 1)), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg, diags := config.Load(cfg.Path)
	if diagnostics.HasErrors(diags) {
		t.Fatalf("config: %+v", diags)
	}
	return cfg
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
