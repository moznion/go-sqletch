package config

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/moznion/go-sqletch/internal/diagnostics"
)

func symlink(t *testing.T, target, link string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(link), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, link); err != nil {
		t.Skipf("symlink unsupported: %v", err)
	}
}

// A link that leads nowhere yet is not a missing path component: the run
// itself can create what the link passes through, and then it leads
// outside the project.
func TestLoad_DanglingLinkIsRefused(t *testing.T) {
	yaml := func(cachePath, output, dsn string) string {
		return `version: 1
dialect: sqlite
server_version: "3.50"
database: {dsn: "` + dsn + `"}
schema: {files: [db/schema.sql]}
cache: {path: "` + cachePath + `"}
targets:
  - queries: [queries/*.sql]
    output: {package: gen, path: "` + output + `"}
`
	}
	for _, tc := range []struct {
		name                   string
		cachePath, output, dsn string
		field                  string // "" = the config must load clean
	}{
		{"output is the link", ".sqletch/cache", "link", "", "output.path"},
		{"output below the link", ".sqletch/cache", "link/gen", "", "output.path"},
		{"cache below the link", "link/cache", "gen", "", "cache.path"},
		{"dsn is the link", ".sqletch/cache", "gen", "link", "database.dsn"},
		{"dsn URI is the link", ".sqletch/cache", "gen", "file:link", "database.dsn"},
		{"a loop", ".sqletch/cache", "loop", "", "output.path"},
		{"missing directories only", "a/b/cache", "c/d/gen", "e/dev.db", ""},
		{"through a link that resolves inside", "inside/cache", "inside/new/gen", "inside/dev.db", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			parent := t.TempDir()
			dir := filepath.Join(parent, "proj")
			if err := os.MkdirAll(filepath.Join(parent, "victim"), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.MkdirAll(filepath.Join(dir, "real"), 0o755); err != nil {
				t.Fatal(err)
			}
			symlink(t, "absent/../../victim", filepath.Join(dir, "link"))
			symlink(t, "loop", filepath.Join(dir, "loop"))
			symlink(t, "real", filepath.Join(dir, "inside"))
			_, diags := Load(write(t, dir, "sqletch.yaml", yaml(tc.cachePath, tc.output, tc.dsn)))
			if tc.field == "" {
				if len(diags) != 0 {
					t.Fatalf("want a clean load, got %+v", diags)
				}
				return
			}
			if !diagWith(diags, diagnostics.CodePathEscape, tc.field) {
				t.Fatalf("want a SQLETCH306 error for %s, got %+v", tc.field, diags)
			}
		})
	}
}

// An output path built from a capture is held to the same rule.
func TestResolveTargets_DanglingLinkIsRefused(t *testing.T) {
	cfg := project(t, `targets:
  - queries: ["(app)/*.sql"]
    output: {package: gen, path: $1/link}
`, "app/a.sql")
	symlink(t, "absent/../../../victim", filepath.Join(cfg.Dir, "app", "link"))
	if _, diags := cfg.ResolveTargets(); !diagWith(diags, diagnostics.CodePathEscape, "output.path") {
		t.Fatalf("want SQLETCH306, got %+v", diags)
	}
}

// The system opens a link whose resolved path is longer than the longest
// path it accepts, because each step is short; resolving it as one path
// fails. Such a link leads to a file nobody has checked.
func TestExpandGlobs_LinkTooLongToResolveIsRefused(t *testing.T) {
	parent, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	write(t, parent, "secret", "SECRET")
	dir := filepath.Join(parent, "proj")
	// Two directory chains, one below the other, each entered through a
	// short link: no step is too long for the system, the whole path is.
	segments := 4 // PATH_MAX is 1024 on macOS and the BSDs
	if runtime.GOOS == "linux" {
		segments = 12 // 4096
	}
	chain := strings.TrimSuffix(strings.Repeat(strings.Repeat("d", 200)+"/", segments), "/")
	at, err := os.OpenRoot(mkdir(t, dir))
	if err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := at.MkdirAll(chain, 0o755); err != nil {
			t.Skipf("cannot build a deep directory: %v", err)
		}
		if err := at.Symlink(chain, "down"); err != nil {
			t.Skipf("symlink unsupported: %v", err)
		}
		next, err := at.OpenRoot(chain)
		_ = at.Close()
		if err != nil {
			t.Skipf("cannot open a deep directory: %v", err)
		}
		at = next
	}
	err = at.Symlink(filepath.Join(parent, "secret"), "up")
	_ = at.Close()
	if err != nil {
		t.Skipf("symlink unsupported: %v", err)
	}
	symlink(t, "../down/down/up", filepath.Join(dir, "queries", "x.sql"))
	got, err := os.ReadFile(filepath.Join(dir, "queries", "x.sql"))
	if err != nil || string(got) != "SECRET" {
		t.Skipf("the system does not open the link: %v", err)
	}
	if _, err := filepath.EvalSymlinks(filepath.Join(dir, "queries", "x.sql")); err == nil {
		t.Skip("the link resolves here")
	}
	paths, err := Config{Dir: dir}.ExpandGlobs([]string{"queries/*.sql"})
	if err == nil || !strings.Contains(err.Error(), string(diagnostics.CodePathEscape)) {
		t.Fatalf("want SQLETCH306, got %v, %v", paths, err)
	}
}

func mkdir(t *testing.T, dir string) string {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	return dir
}

// SQLite ends a file name at a NUL byte, so a link named `dev.db` would
// be opened for `dev.db\0`, while no file of the checked name exists.
func TestLoad_NULInPathIsRefused(t *testing.T) {
	dir := t.TempDir()
	symlink(t, filepath.Join(t.TempDir(), "app.db"), filepath.Join(dir, "dev.db"))
	_, diags := Load(write(t, dir, "sqletch.yaml", `version: 1
dialect: sqlite
server_version: "3.50"
database: {dsn: "dev.db\0"}
schema: {files: [db/schema.sql]}
targets:
  - queries: [queries/*.sql]
    output: {package: gen, path: gen}
`))
	if !diagWith(diags, diagnostics.CodePathEscape, "database.dsn") {
		t.Fatalf("want SQLETCH306, got %+v", diags)
	}
}

// A dangling link among the files to read discloses nothing: it stays in
// the list, and the reader reports that it cannot be read.
func TestResolveTargets_DanglingTemplateLinkIsLeftToTheReader(t *testing.T) {
	cfg := project(t, `targets:
  - queries: [app/*.sql]
    output: {package: gen, path: gen}
`, "app/a.sql")
	symlink(t, "no-such-file", filepath.Join(cfg.Dir, "app", "broken.sql"))
	res, diags := cfg.ResolveTargets()
	if len(diags) != 0 || len(res.Files) != 2 {
		t.Fatalf("want both files and no diagnostic, got %v, %+v", res.Files, diags)
	}
}
