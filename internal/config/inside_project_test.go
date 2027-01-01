package config

import (
	"os"
	"path/filepath"
	"testing"
)

func TestInsideProject(t *testing.T) {
	base := t.TempDir()
	dir, outside := filepath.Join(base, "project"), filepath.Join(base, "outside")
	for _, d := range []string{dir, outside} {
		if err := os.Mkdir(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for link, to := range map[string]string{"away": outside, "dangling": filepath.Join(outside, "missing"), "home": dir} {
		if err := os.Symlink(to, filepath.Join(dir, link)); err != nil {
			t.Skipf("no symlinks: %v", err)
		}
	}
	t.Chdir(dir)
	for _, root := range []string{dir, "."} {
		for path, want := range map[string]bool{
			"gen":                             true,
			"a/b/gen":                         true,
			"home/gen":                        true,
			filepath.Join(dir, "gen"):         true,
			"../outside/gen":                  false,
			"away/gen":                        false,
			"dangling":                        false,
			"dangling/gen":                    false,
			filepath.Join(outside, "gen"):     false,
			filepath.Join(dir, "away", "gen"): false,
			dir + "-other/gen":                false,
		} {
			if got := (Config{Dir: root}).InsideProject(path); got != want {
				t.Errorf("project %q, path %q: %v, want %v", root, path, got, want)
			}
		}
	}
}
