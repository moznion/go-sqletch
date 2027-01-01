package cli

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/moznion/go-sqletch/internal/config"
	"github.com/moznion/go-sqletch/internal/diagnostics"
)

// withCachePath rewrites the project's config with a cache.path and loads
// it again.
func withCachePath(t *testing.T, cfg config.Config, p string) config.Config {
	t.Helper()
	raw, err := os.ReadFile(cfg.Path)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(cfg.Path, append(raw, []byte("cache: {path: \""+p+"\"}\n")...), 0o644); err != nil {
		t.Fatal(err)
	}
	got, diags := config.Load(cfg.Path)
	if diagnostics.HasErrors(diags) {
		t.Fatalf("config: %+v", diags)
	}
	return got
}

// treeOf lists the regular files below dir.
func treeOf(t *testing.T, dir string) []string {
	t.Helper()
	var out []string
	err := filepath.WalkDir(dir, func(p string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		rel, err := filepath.Rel(dir, p)
		out = append(out, filepath.ToSlash(rel))
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// `link/..` is the project directory, and that is where the derived output
// belongs: taking the parent of the text instead gives `link`, the symlink.
func TestDerivedOutput_CachePathClimbingBackThroughALink(t *testing.T) {
	outside := t.TempDir()
	victim := filepath.Join(outside, "expanded", "app", "signin", "gen", "SearchUsers", "precious.txt")
	plantedExplain := filepath.Join(outside, "explain", "app", "signin", "gen", "SearchUsers.json")
	for p, content := range map[string]string{victim: "keep me", plantedExplain: `{"name":"OutsideQuery"}`} {
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	cfg := writeFanOutProject(t, expansionTargets)
	if err := os.Symlink(outside, filepath.Join(cfg.Dir, "link")); err != nil {
		t.Skipf("symlink unsupported: %v", err)
	}
	cfg = withCachePath(t, cfg, "link/..")

	// `explain` before any generate: there is no explain data.
	var out, errW bytes.Buffer
	Explain(context.Background(), cfg.Path, nil, ExplainOptions{}, &out, &errW)
	if strings.Contains(out.String(), "OutsideQuery") {
		t.Errorf("explain printed a file outside the project:\n%s", out.String())
	}

	res, err := Run(context.Background(), cfg, ModeGenerate, RunOptions{})
	if err != nil || diagnostics.HasErrors(res.Diags) {
		t.Errorf("generate: %v %+v", err, res)
	}
	if got := treeOf(t, outside); len(got) != 2 {
		t.Errorf("generate changed the files outside the project: %v", got)
	}
	for _, rel := range []string{"expanded/app/signin/gen/SearchUsers", "explain/app/signin/gen/SearchUsers.json"} {
		if _, err := os.Stat(filepath.Join(cfg.Dir, filepath.FromSlash(rel))); err != nil {
			t.Errorf("derived output is not in the project: %v", err)
		}
	}
}

// Every reader and writer of derived output finds the same directory,
// whatever cache.path looks like.
func TestDerivedOutput_OneRootForEveryCachePath(t *testing.T) {
	for cachePath, root := range map[string]string{
		".sqletch/cache":   ".sqletch",
		".sqletch/cache/":  ".sqletch",
		"./.sqletch//c":    ".sqletch",
		"x/../out/cache":   "out",
		"cache":            ".",
		".":                ".",
		"out/a/b/../cache": "out/a",
		"../PROJECT":       ".",
		"../PROJECT/":      ".",
		"../PROJECT/out/c": "out",
		"ABS":              ".",
		"ABS/":             ".",
	} {
		t.Run(cachePath, func(t *testing.T) {
			cfg := writeFanOutProject(t, expansionTargets)
			cfg = withCachePath(t, cfg, strings.NewReplacer("PROJECT", filepath.Base(cfg.Dir), "ABS", filepath.ToSlash(cfg.Dir)).Replace(cachePath))
			check := func(cfg config.Config) {
				t.Helper()
				mustGenerate(t, cfg)
				for _, rel := range []string{"expanded/app/signin/gen/SearchUsers", "explain/app/signin/gen/SearchUsers.json"} {
					if _, err := os.Stat(filepath.Join(cfg.Dir, filepath.FromSlash(root), filepath.FromSlash(rel))); err != nil {
						t.Error(err)
					}
				}
				if strings.HasPrefix(cachePath, "ABS") {
					return // `explain` stops at the warning about an absolute path
				}
				var out, errW bytes.Buffer
				if code := Explain(context.Background(), cfg.Path, nil, ExplainOptions{}, &out, &errW); code != ExitOK || !strings.Contains(out.String(), "SearchUsers") {
					t.Errorf("explain: exit %d, %s%s", code, out.String(), errW.String())
				}
			}
			check(cfg)

			// The same from inside the project, where its directory is "."
			// and config load refuses every path that climbs out of it.
			if strings.HasPrefix(cachePath, "../") {
				return
			}
			for _, d := range []string{"expanded", "explain"} {
				if err := os.RemoveAll(filepath.Join(cfg.Dir, filepath.FromSlash(root), d)); err != nil {
					t.Fatal(err)
				}
			}
			t.Chdir(cfg.Dir)
			rel, diags := config.Load(filepath.Base(cfg.Path))
			if diagnostics.HasErrors(diags) {
				t.Fatalf("config: %+v", diags)
			}
			check(rel)
		})
	}
}

// The directory above the cache can be a link although the cache itself
// resolves inside the project.
func TestDerivedOutput_LinkedParentOfTheCacheIsRefused(t *testing.T) {
	cfg := writeFanOutProject(t, expansionTargets)
	outside := t.TempDir()
	if err := os.MkdirAll(filepath.Join(cfg.Dir, "store"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(cfg.Dir, "link")); err != nil {
		t.Skipf("symlink unsupported: %v", err)
	}
	if err := os.Symlink(filepath.Join(cfg.Dir, "store"), filepath.Join(outside, "back")); err != nil {
		t.Fatal(err)
	}
	cfg = withCachePath(t, cfg, "link/back")
	res, err := Run(context.Background(), cfg, ModeGenerate, RunOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if !hasCode(res.Diags, diagnostics.CodePathEscape) || !diagnostics.HasErrors(res.Diags) {
		t.Errorf("want a SQLETCH306 error, got %+v", res.Diags)
	}
	if entries, _ := os.ReadDir(outside); len(entries) != 1 {
		t.Errorf("generate wrote outside the project: %v", entries)
	}

	planted := filepath.Join(outside, "explain", "app", "signin", "gen", "SearchUsers.json")
	if err := os.MkdirAll(filepath.Dir(planted), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(planted, []byte(`{"name":"OutsideQuery"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	var out, errW bytes.Buffer
	if code := Explain(context.Background(), cfg.Path, nil, ExplainOptions{}, &out, &errW); code != ExitDiagnostics || strings.Contains(out.String(), "OutsideQuery") || !strings.Contains(errW.String(), string(diagnostics.CodePathEscape)) {
		t.Errorf("explain: exit %d, %s%s", code, out.String(), errW.String())
	}
}

// An absolute cache.path outside the project keeps its derived output
// beside it.
func TestDerivedOutput_AbsoluteCachePath(t *testing.T) {
	outside := filepath.Join(t.TempDir(), "state")
	cfg := withCachePath(t, writeFanOutProject(t, expansionTargets), filepath.ToSlash(outside)+"/cache")
	mustGenerate(t, cfg)
	for _, rel := range []string{"expanded/app/signin/gen/SearchUsers", "explain/app/signin/gen/SearchUsers.json"} {
		if _, err := os.Stat(filepath.Join(outside, filepath.FromSlash(rel))); err != nil {
			t.Error(err)
		}
	}
}
