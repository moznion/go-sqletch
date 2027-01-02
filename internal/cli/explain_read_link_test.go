package cli

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/moznion/go-sqletch/internal/diagnostics"
)

// `sqletch explain` prints what generate wrote, and generate writes no
// links: a committed link in the explain tree, or on the way to it, is
// refused instead of read.
func TestExplain_DoesNotReadThroughALink(t *testing.T) {
	const leaf = ".sqletch/explain/app/signin/gen/SearchUsers.json"
	for _, link := range []string{
		leaf,
		".sqletch/explain/app/signin/gen/Other.json",
		".sqletch/explain",
		".sqletch",
	} {
		t.Run(link, func(t *testing.T) {
			cfg := writeFanOutProject(t, "")
			mustGenerate(t, cfg)
			outside := t.TempDir()
			at := filepath.Join(cfg.Dir, filepath.FromSlash(link))
			target := filepath.Join(outside, "moved")
			if strings.HasSuffix(link, ".json") {
				if err := os.WriteFile(target, []byte(`{"name":"OutsideQuery"}`), 0o644); err != nil {
					t.Fatal(err)
				}
				if err := os.RemoveAll(at); err != nil {
					t.Fatal(err)
				}
			} else if err := os.Rename(at, target); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(target, at); err != nil {
				t.Skipf("symlink unsupported: %v", err)
			}
			var out, errW bytes.Buffer
			code := Explain(context.Background(), cfg.Path, nil, ExplainOptions{}, &out, &errW)
			if code != ExitDiagnostics || !strings.Contains(errW.String(), string(diagnostics.CodePathEscape)) {
				t.Errorf("exit %d, want %d with SQLETCH306; stderr: %s", code, ExitDiagnostics, errW.String())
			}
			if out.Len() != 0 {
				t.Errorf("explain printed through a link:\n%s", out.String())
			}
		})
	}
}

// A link that no requested query would read does not stop the command.
func TestExplain_LinkOfAnotherQueryIsIgnored(t *testing.T) {
	cfg := writeFanOutProject(t, "")
	mustGenerate(t, cfg)
	if err := os.Symlink("nowhere", filepath.Join(cfg.Dir, ".sqletch", "explain", "app", "signin", "gen", "Other.json")); err != nil {
		t.Skipf("symlink unsupported: %v", err)
	}
	var out, errW bytes.Buffer
	if code := Explain(context.Background(), cfg.Path, []string{"SearchUsers"}, ExplainOptions{}, &out, &errW); code != ExitOK {
		t.Fatalf("exit %d: %s", code, errW.String())
	}
	if got := strings.Count(out.String(), "# target "); got != 2 {
		t.Errorf("want both targets, got:\n%s", out.String())
	}
}

// A linked directory inside the tree is not entered: what lies behind it
// is not printed.
func TestExplain_LinkedDirectoryIsNotEntered(t *testing.T) {
	cfg := writeFanOutProject(t, "")
	mustGenerate(t, cfg)
	outside := t.TempDir()
	if err := os.WriteFile(filepath.Join(outside, "Q.json"), []byte(`{"name":"OutsideQuery"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(cfg.Dir, ".sqletch", "explain", "other")); err != nil {
		t.Skipf("symlink unsupported: %v", err)
	}
	var out, errW bytes.Buffer
	if code := Explain(context.Background(), cfg.Path, nil, ExplainOptions{}, &out, &errW); code != ExitOK {
		t.Fatalf("exit %d: %s", code, errW.String())
	}
	if strings.Contains(out.String(), "OutsideQuery") || !strings.Contains(out.String(), "SearchUsers") {
		t.Errorf("got:\n%s", out.String())
	}
}
