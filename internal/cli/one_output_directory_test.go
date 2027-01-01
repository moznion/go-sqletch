package cli

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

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

func caseInsensitive(t *testing.T, dir string) bool {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, "CaseProbe"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	_, err := os.Stat(filepath.Join(dir, "caseprobe"))
	return err == nil
}
