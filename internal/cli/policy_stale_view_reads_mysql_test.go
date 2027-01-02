package cli

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/moznion/go-sqletch/internal/cache"
	"github.com/moznion/go-sqletch/internal/config"
	"github.com/moznion/go-sqletch/internal/diagnostics"
	"github.com/moznion/go-sqletch/internal/dialect/mysql"
)

// A MySQL catalog of view-reads version 1 took a view whose usage rows
// were hidden from the account for one that reads nothing. On a warm cache
// check must not trust it, and generate must leave the offline path (design
// 14 §16.2, §17.3). A view that the current rules call unknown does not:
// every generate would need a database.
//
// No server runs here. The committed example cache is edited: `users`
// becomes a view that reads nothing, and the policy designates a table
// that no query names.
func TestPolicy_MySQLOldViewReadsRecord(t *testing.T) {
	dir := copyExample(t, filepath.Join("..", "..", "examples", "mysql"))
	path := filepath.Join(dir, "sqletch.yaml")
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	// Nothing listens on port 1: a run that connects fails.
	y := strings.Replace(string(raw), "  # dsn: user@tcp(h)/db", "  dsn: u:p@tcp(127.0.0.1:1)/db\n  # dsn: user@tcp(h)/db", 1) +
		"policies:\n  - name: tenant_scope\n    tables: [secrets]\n    predicate: \"{}.tenant_id = :tenant_id\"\n    param:\n      name: tenant_id\n      type: bigint\n"
	if err := os.WriteFile(path, []byte(y), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg, diags := config.Load(path)
	if diagnostics.HasErrors(diags) {
		t.Fatalf("config: %+v", diags)
	}
	catPath := filepath.Join(cfg.Abs(cfg.Cache.Path), cache.CatalogFile)
	committed, err := os.ReadFile(catPath)
	if err != nil {
		t.Fatal(err)
	}
	write := func(version int, unknown bool) {
		t.Helper()
		var cat cache.Catalog
		if err := json.Unmarshal(committed, &cat); err != nil {
			t.Fatal(err)
		}
		found := false
		for i := range cat.Tables {
			if cat.Tables[i].Name == "users" {
				cat.Tables[i].IsView, cat.Tables[i].ReadsUnknown, found = true, unknown, true
			}
		}
		if !found {
			t.Fatal("the example has no table users")
		}
		cat.Tables = append(cat.Tables, cache.Table{Schema: cat.Tables[0].Schema, Name: "secrets", OID: 999,
			Cols: []cache.Column{{Name: "tenant_id", Att: 1, TypeOID: 8, TypeName: "bigint", NotNull: true}}})
		cat.ViewReads, cat.ViewReadsVersion = true, version
		cat.Inheritance = mysql.Profile{}.RelationsVersion()
		b, err := cache.EncodeCatalog(&cat)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(catPath, b, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	hints := func(diags []diagnostics.Diagnostic) (out []string) {
		for _, d := range diags {
			if d.Code == diagnostics.CodePolicyViewRead && strings.Contains(d.Message, `"users"`) {
				out = append(out, d.Hint)
			}
		}
		return out
	}
	for _, tc := range []struct {
		name     string
		version  int
		unknown  bool
		refused  bool
		connects bool // generate
		hint     string
	}{
		{"old record", 0, false, true, true, "run `sqletch generate`"},
		{"current record", 2, false, false, false, ""},
		{"current record, unknown", 2, true, true, false, "delete `catalog.json`"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			write(tc.version, tc.unknown)
			check, err := Run(context.Background(), cfg, ModeCheck, RunOptions{})
			if err != nil {
				t.Fatalf("check connected: %v", err)
			}
			hs := hints(check.Diags)
			if (len(hs) > 0) != tc.refused || !check.Offline {
				t.Fatalf("check: offline %v, %d refusals, want refused=%v: %+v", check.Offline, len(hs), tc.refused, check.Diags)
			}
			for _, h := range hs {
				if !strings.HasPrefix(h, tc.hint) {
					t.Errorf("hint %q, want it to start with %q", h, tc.hint)
				}
			}
			gen, err := Run(context.Background(), cfg, ModeGenerate, RunOptions{AllowDestructive: true})
			if connected := err != nil || !gen.Offline; connected != tc.connects {
				t.Errorf("generate connected=%v (err %v), want %v", connected, err, tc.connects)
			}
		})
	}
	// The way out the hint of an unknown view names: without the file,
	// generate connects.
	if err := os.Remove(catPath); err != nil {
		t.Fatal(err)
	}
	if gen, err := Run(context.Background(), cfg, ModeGenerate, RunOptions{AllowDestructive: true}); err == nil && gen.Offline {
		t.Error("generate stayed offline without catalog.json")
	}
}
