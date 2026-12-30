package cli

import (
	"context"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/moznion/go-sqletch/internal/cache"
	"github.com/moznion/go-sqletch/internal/config"
	"github.com/moznion/go-sqletch/internal/diagnostics"
	"github.com/moznion/go-sqletch/internal/dialect"
	"github.com/moznion/go-sqletch/internal/dialect/mysql"
	"github.com/moznion/go-sqletch/internal/dialect/postgres"
	"github.com/moznion/go-sqletch/internal/dialect/sqlite"
	"github.com/moznion/go-sqletch/internal/policy"
)

// A committed catalog that lacks a record the policy checks read is
// treated as missing, so that a run on a warm cache connects and takes
// the snapshot again. Without policies, and on a dialect that has no
// such record, the catalog is used as it is.
func TestCatalogPredatesPolicyRecords(t *testing.T) {
	pols := []policy.Policy{{Name: "tenant", Tables: []string{"orders"}, Predicate: "{}.tenant_id = 1"}}
	plain := []cache.Table{{Schema: "public", Name: "orders", OID: 1}}
	withView := append([]cache.Table{{Schema: "public", Name: "v", OID: 2, IsView: true}}, plain...)
	for _, tc := range []struct {
		name string
		prof dialect.LexerProfile
		pols []policy.Policy
		cat  cache.Catalog
		want bool
	}{
		{"postgres without the inheritance record", postgres.Profile{}, pols, cache.Catalog{Tables: plain}, true},
		{"postgres with it", postgres.Profile{}, pols, cache.Catalog{Inheritance: cache.InheritanceVersion, Tables: plain}, false},
		{"postgres without policies", postgres.Profile{}, nil, cache.Catalog{Tables: plain}, false},
		{"postgres, views without their reads", postgres.Profile{}, pols, cache.Catalog{Inheritance: cache.InheritanceVersion, Tables: withView}, true},
		{"postgres, views with their reads", postgres.Profile{}, pols, cache.Catalog{Inheritance: cache.InheritanceVersion, ViewReads: true, Tables: withView}, false},
		{"mysql has no inheritance record", mysql.Profile{}, pols, cache.Catalog{Tables: plain}, false},
		{"sqlite has no inheritance record", sqlite.Profile{}, pols, cache.Catalog{Tables: plain}, false},
		{"mysql, views without their reads", mysql.Profile{}, pols, cache.Catalog{Tables: withView}, true},
		{"sqlite, views without their reads, no policies", sqlite.Profile{}, nil, cache.Catalog{Tables: withView}, false},
	} {
		if got := catalogPredatesPolicyRecords(tc.prof, tc.pols, &tc.cat); got != tc.want {
			t.Errorf("%s: got %v, want %v", tc.name, got, tc.want)
		}
	}
}

// A committed PostgreSQL catalog taken under an older nullability record
// (design 04 §3) is treated as missing by generate, with or without
// policies. MySQL and SQLite catalogs carry no such record.
func TestCatalogPredatesNullabilityRecord(t *testing.T) {
	plain := []cache.Table{{Schema: "public", Name: "orders", OID: 1}}
	for _, tc := range []struct {
		name string
		prof dialect.LexerProfile
		cat  cache.Catalog
		want bool
	}{
		{"postgres without the record", postgres.Profile{}, cache.Catalog{Inheritance: cache.InheritanceVersion, Tables: plain}, true},
		{"postgres from before the inheritance record", postgres.Profile{}, cache.Catalog{Tables: plain}, true},
		{"postgres with an older record", postgres.Profile{}, cache.Catalog{Nullability: cache.NullabilityVersion - 1, Tables: plain}, true},
		{"postgres with the record from before shadowed builtins", postgres.Profile{}, cache.Catalog{Nullability: 1, Tables: plain}, true},
		{"postgres with the current record", postgres.Profile{}, cache.Catalog{Nullability: cache.NullabilityVersion, Tables: plain}, false},
		{"mysql has no record", mysql.Profile{}, cache.Catalog{Tables: plain}, false},
		{"sqlite has no record", sqlite.Profile{}, cache.Catalog{Tables: plain}, false},
	} {
		if got := catalogPredatesNullabilityRecord(tc.prof, &tc.cat); got != tc.want {
			t.Errorf("%s: got %v, want %v", tc.name, got, tc.want)
		}
	}
}

// The committed PostgreSQL example cache carries the current record, so
// generate stays offline on it. Without the record, check still runs
// offline on the committed entries (it writes no code and must not start
// to need a database), and generate leaves the offline path to take the
// snapshot again: here it fails to reach the unreachable database.
func TestRun_CatalogWithoutNullabilityRecord(t *testing.T) {
	dir := copyExample(t, filepath.Join("..", "..", "examples", "postgres"))
	path := filepath.Join(dir, "sqletch.yaml")
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	const dsnLine = "  # dsn: postgres://"
	if !strings.Contains(string(raw), dsnLine) {
		t.Fatalf("examples/postgres/sqletch.yaml has no %q line; update this test", dsnLine)
	}
	// Nothing listens on port 1: a run that connects fails.
	y := strings.Replace(string(raw), dsnLine, "  dsn: postgres://u:p@127.0.0.1:1/db?connect_timeout=2\n"+dsnLine, 1)
	if err := os.WriteFile(path, []byte(y), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg, diags := config.Load(path)
	if diagnostics.HasErrors(diags) {
		t.Fatalf("config: %v", diags)
	}
	run := func(mode Mode) (*Result, error) {
		return Run(context.Background(), cfg, mode, RunOptions{AllowDestructive: true})
	}
	offline := func(what string, mode Mode) {
		t.Helper()
		res, err := run(mode)
		if err != nil {
			t.Fatalf("%s: %v", what, err)
		}
		if !res.Offline || res.OracleMiss != 0 || diagnostics.HasErrors(res.Diags) {
			t.Fatalf("%s: offline=%v misses=%d diags=%v", what, res.Offline, res.OracleMiss, res.Diags)
		}
	}
	offline("generate on the committed cache", ModeGenerate)

	catPath := filepath.Join(cfg.Abs(cfg.Cache.Path), cache.CatalogFile)
	cat, err := os.ReadFile(catPath)
	if err != nil {
		t.Fatal(err)
	}
	stripped := regexp.MustCompile(`\s*"nullability": ?\d+,`).ReplaceAll(cat, nil)
	if string(stripped) == string(cat) {
		t.Fatalf("the committed catalog has no nullability record:\n%.300s", cat)
	}
	if err := os.WriteFile(catPath, stripped, 0o644); err != nil {
		t.Fatal(err)
	}
	offline("check on a catalog without the record", ModeCheck)

	res, err := run(ModeGenerate)
	if err == nil && res.Offline {
		t.Fatal("generate stayed offline on a catalog without the nullability record")
	}
	if err == nil && !diagnostics.HasErrors(res.Diags) {
		t.Fatalf("generate reached a database that does not exist: %+v", res)
	}
}
