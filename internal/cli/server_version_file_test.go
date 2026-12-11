package cli

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/moznion/go-sqletch/internal/config"
	"github.com/moznion/go-sqletch/internal/diagnostics"
)

// TestServerVersionFile_SameCacheAsLiteral: a version given through
// server_version_file is the same version as the literal — it keys the
// cache identically, so swapping the literal for a file over a committed
// cache stays fully offline (no database, nothing re-described). The
// trailing newline in the file is the realistic case that must not leak
// into the fingerprint.
func TestServerVersionFile_SameCacheAsLiteral(t *testing.T) {
	dir := copyExample(t, filepath.Join("..", "..", "examples", "postgres"))
	path := filepath.Join(dir, "sqletch.yaml")
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	const literal = `server_version: "16.15"`
	if !strings.Contains(string(raw), literal) {
		t.Fatalf("examples/postgres no longer pins %s; update this test", literal)
	}
	y := strings.Replace(string(raw), literal, "server_version_file: .postgres-version", 1)
	if err := os.WriteFile(path, []byte(y), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, ".postgres-version"), []byte("16.15\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	cfg, diags := config.Load(path)
	if diagnostics.HasErrors(diags) {
		t.Fatalf("config: %v", diags)
	}
	res, err := Run(context.Background(), cfg, ModeCheck, RunOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if !res.Offline {
		t.Fatal("a server_version_file holding the literal's version must hit the committed cache")
	}
	if diagnostics.HasErrors(res.Diags) {
		t.Fatalf("diags: %v", res.Diags)
	}
}
