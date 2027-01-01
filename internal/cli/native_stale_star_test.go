package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/moznion/go-sqletch/internal/cache"
	"github.com/moznion/go-sqletch/internal/diagnostics"
)

// A committed entry can list the columns of SELECT * in the order of a parse
// tree that turned a right join around. A warm run must not keep it, nor the
// code that scans by it.
func TestRun_NativeTurnedStarEntryIsDescribedAgain(t *testing.T) {
	ctx, dir := context.Background(), t.TempDir()
	cfg := writeNativeMySQLProject(t, dir, `
CREATE TABLE a (a1 INT NOT NULL); CREATE TABLE b (b1 INT NOT NULL); CREATE TABLE c (c1 INT NOT NULL); CREATE TABLE d (d1 INT NOT NULL);
`, `-- name: Star :many
-- @nullable ghost: true
SELECT * FROM a CROSS JOIN (b RIGHT JOIN c ON 1 = 1) LEFT JOIN d ON 1 = 1 LIMIT 5;
`)
	run := func(mode Mode) *Result {
		t.Helper()
		res, err := Run(ctx, cfg, mode, RunOptions{})
		if err != nil {
			t.Fatal(err)
		}
		return res
	}
	if res := run(ModeGenerate); diagnostics.HasErrors(res.Diags) {
		t.Fatalf("cold generate: %+v", res.Diags)
	}
	generated, err := filepath.Glob(filepath.Join(dir, "gen", "q*.go"))
	if err != nil || len(generated) != 1 {
		t.Fatalf("generated files: %v, %v", generated, err)
	}
	want, err := os.ReadFile(generated[0])
	if err != nil {
		t.Fatal(err)
	}
	if res := run(ModeCheck); diagnostics.HasErrors(res.Diags) || !res.Offline {
		t.Fatalf("the written order must stay a hit: offline=%v %+v", res.Offline, res.Diags)
	}

	store := cache.NewStore(filepath.Join(dir, ".sqletch", "cache"))
	turn := func() {
		t.Helper()
		var path string
		if err := store.Walk(func(_ cache.OracleRef, p string) error { path = p; return nil }); err != nil {
			t.Fatal(err)
		}
		b, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		var entry cache.OracleEntry
		if err := json.Unmarshal(b, &entry); err != nil {
			t.Fatal(err)
		}
		entry.Columns[1], entry.Columns[2] = entry.Columns[2], entry.Columns[1]
		if b, err = cache.EncodeOracle(&entry); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, b, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	// The editor judges the query (the column ghost does not exist) only with
	// an entry it can use.
	editor := func() int {
		t.Helper()
		res, err := NewOfflineChecker(cfg).Check(nil)
		if err != nil {
			t.Fatal(err)
		}
		n := 0
		for _, diags := range res.Diags {
			n += len(diags)
		}
		return n
	}
	if n := editor(); n != 1 {
		t.Fatalf("the editor shows %d diagnostics, want the one about ghost", n)
	}
	turn()
	if n := editor(); n != 0 {
		t.Errorf("the editor took the turned entry: %d diagnostics", n)
	}
	if err := os.WriteFile(generated[0], []byte("package gen\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if res := run(ModeGenerate); diagnostics.HasErrors(res.Diags) || res.OracleMiss != 1 {
		t.Fatalf("warm generate: %d misses, %+v", res.OracleMiss, res.Diags)
	}
	if got, err := os.ReadFile(generated[0]); err != nil || !bytes.Equal(got, want) {
		t.Errorf("the code is not that of a cold generate (error: %v):\n%s", err, got)
	}
	turn()
	if res := run(ModeCheck); res.OracleMiss != 1 {
		t.Errorf("check took the turned entry: %d misses", res.OracleMiss)
	}
}
