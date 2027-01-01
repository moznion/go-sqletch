package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The path that was checked is the path that is read. `link/..` is the
// project directory to filepath.Clean and the parent of the link's target
// to the system.
func TestExpandGlobs_ReturnsThePathItChecked(t *testing.T) {
	parent := t.TempDir()
	dir := filepath.Join(parent, "proj")
	write(t, parent, "outside/secret.sql", "SECRET")
	write(t, parent, "outside/sub/x", "")
	write(t, dir, "schema.sql", "IN THE PROJECT")
	if err := os.Symlink(filepath.Join(parent, "outside", "sub"), filepath.Join(dir, "link")); err != nil {
		t.Skipf("symlink unsupported: %v", err)
	}
	for _, pat := range []string{
		dir + "/link/../secret.sql",
		dir + "/link/../*.sql",
	} {
		paths, _ := Config{Dir: dir}.ExpandGlobs([]string{pat})
		for _, p := range paths {
			if b, err := os.ReadFile(p); err == nil && string(b) == "SECRET" {
				t.Errorf("pattern %q: %q reads the file outside the project", pat, p)
			}
		}
	}
}

// Spelling an absolute pattern uncleanly changes neither the order the
// schema files are applied in nor how often: both are part of the
// schema fingerprint.
func TestExpandGlobs_UncleanPatternsKeepOrderAndCount(t *testing.T) {
	dir := t.TempDir()
	for _, f := range []string{"a.sql", "b.sql", "sub/c.sql"} {
		write(t, dir, f, "")
	}
	paths, err := Config{Dir: dir}.ExpandGlobs([]string{
		dir + "/b.sql", dir + "//sub/c.sql", dir + "/./a.sql", dir + "/b.sql", dir + "/./b.sql",
	})
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, p := range paths {
		rel, err := filepath.Rel(dir, p)
		if err != nil {
			t.Fatal(err)
		}
		if p != filepath.Clean(p) {
			t.Errorf("%q is not clean", p)
		}
		got = append(got, filepath.ToSlash(rel))
	}
	// As written: "/./a", "/./b", "//sub/c" and "/b" in byte order.
	if want := "a.sql b.sql sub/c.sql b.sql"; strings.Join(got, " ") != want {
		t.Errorf("got %v, want %s", got, want)
	}
}
