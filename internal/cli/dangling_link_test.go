package cli

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"testing"
)

// A committed link that dangles in a fresh clone and leads outside once
// the run has created a directory it passes through must not carry the
// write, or the removal of stale *.gen.go files, out of the project.
func TestGenerate_LinkThatStartsToResolveDuringTheRun(t *testing.T) {
	for _, tc := range []struct{ name, link, targets string }{
		{"through an earlier target", "app/out/../../../victim", `targets:
  - queries: ["app/signin/queries/q.sql"]
    output: {package: a, path: app/out}
  - queries: ["app/signup/queries/q.sql"]
    output: {package: gen, path: b}
`},
		{"through the cache", ".sqletch/cache/../../../victim", `targets:
  - queries: ["app/signin/queries/q.sql"]
    output: {package: gen, path: b}
`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := writeFanOutProject(t, tc.targets)
			victim := filepath.Join(filepath.Dir(cfg.Dir), "victim")
			if err := os.MkdirAll(victim, 0o755); err != nil {
				t.Fatal(err)
			}
			sentinel := filepath.Join(victim, "other.gen.go")
			if err := os.WriteFile(sentinel, []byte("package gen\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(tc.link, filepath.Join(cfg.Dir, "b")); err != nil {
				t.Skipf("symlink unsupported: %v", err)
			}
			var out, errW bytes.Buffer
			if code := Generate(context.Background(), cfg.Path, false, RunOptions{}, &out, &errW); code != ExitDiagnostics {
				t.Errorf("exit %d, want %d; stderr:\n%s", code, ExitDiagnostics, errW.String())
			}
			if _, err := os.Stat(sentinel); err != nil {
				t.Errorf("a *.gen.go outside the project was removed: %v", err)
			}
			entries, err := os.ReadDir(victim)
			if err != nil {
				t.Fatal(err)
			}
			for _, e := range entries {
				if e.Name() != filepath.Base(sentinel) {
					t.Errorf("generate wrote %s outside the project", e.Name())
				}
			}
		})
	}
}
