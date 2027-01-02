package cli

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/moznion/go-sqletch/internal/cache"
	"github.com/moznion/go-sqletch/internal/config"
	"github.com/moznion/go-sqletch/internal/diagnostics"
)

// `check --exhaustive` is the command that re-verifies the committed
// cache against the database (design 04 §4.1): every committed entry
// the run uses is described again and compared, and so is the catalog.
// SQLite is in-process, so these run in plain `go test`; the reset-DSN
// PostgreSQL case is the devdb TestCacheVerify_* suite.

const cacheVerifyEntry = "oracle/gen/GetNick/maximal.json"

func writeCacheVerifyProject(t *testing.T) config.Config {
	t.Helper()
	dir := t.TempDir()
	for rel, content := range map[string]string{
		"db/schema.sql": "CREATE TABLE users (id INTEGER PRIMARY KEY, status TEXT NOT NULL, nickname TEXT);\n",
		"queries/q.sql": "-- name: GetNick :many\nSELECT u.id, u.status, u.nickname FROM users AS u;\n",
		"sqletch.yaml": `version: 1
dialect: sqlite
server_version: "3"
schema:
  files: [db/schema.sql]
targets:
  - queries: [queries/*.sql]
    output:
      package: gen
      path: gen
cache:
  path: .sqletch/cache
`,
	} {
		p := filepath.Join(dir, rel)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	cfg, diags := config.Load(filepath.Join(dir, "sqletch.yaml"))
	if diagnostics.HasErrors(diags) {
		t.Fatalf("config: %+v", diags)
	}
	return cfg
}

func runMode(t *testing.T, cfg config.Config, mode Mode) *Result {
	t.Helper()
	res, err := Run(context.Background(), cfg, mode, RunOptions{})
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	return res
}

// regenerateFromTampered brings the generated code in line with the
// tampered cache, as a forged commit would: plain check compares the
// files on disk with what generate writes (SQLETCH323), so a cache edit
// alone is already reported there. The warm run must be offline and
// must leave the forged files as they are.
func regenerateFromTampered(t *testing.T, cfg config.Config) map[string]string {
	t.Helper()
	tampered := readCacheFiles(t, cfg)
	if res := runMode(t, cfg, ModeGenerate); len(res.Diags) != 0 || !res.Offline {
		t.Fatalf("warm generate over the tampered cache: offline=%v %+v", res.Offline, res.Diags)
	}
	for rel, b := range readCacheFiles(t, cfg) {
		if tampered[rel] != b {
			t.Fatalf("%s was rewritten by the warm generate", rel)
		}
	}
	return tampered
}

// tamperCacheFile replaces old with new in one committed cache file and
// fails when the file does not hold old exactly once.
func tamperCacheFile(t *testing.T, cfg config.Config, rel, old, repl string) {
	t.Helper()
	s := readCacheFiles(t, cfg)[rel]
	if strings.Count(s, old) != 1 {
		t.Fatalf("%s: want exactly one %q:\n%s", rel, old, s)
	}
	writeCacheFile(t, cfg, rel, strings.Replace(s, old, repl, 1))
}

func cacheMismatches(res *Result) []diagnostics.Diagnostic {
	var out []diagnostics.Diagnostic
	for _, d := range res.Diags {
		if d.Code == diagnostics.CodeCacheMismatch {
			out = append(out, d)
		}
	}
	return out
}

func TestCacheVerify_UntamperedTreePasses(t *testing.T) {
	cfg := writeCacheVerifyProject(t)
	mustGenerate(t, cfg)
	before := readCacheFiles(t, cfg)

	res := runMode(t, cfg, ModeCheckExhaustive)
	if len(res.Diags) != 0 {
		t.Fatalf("an untampered cache must verify: %+v", res.Diags)
	}
	if res.OracleHits != 1 || res.OracleMiss != 0 {
		t.Errorf("hits/misses = %d/%d, want 1/0", res.OracleHits, res.OracleMiss)
	}
	after := readCacheFiles(t, cfg)
	if len(after) != len(before) {
		t.Errorf("cache tree changed: %v -> %v", before, after)
	}
	for rel, b := range before {
		if after[rel] != b {
			t.Errorf("%s changed under check --exhaustive", rel)
		}
	}
}

// A hand-edited provenance (nickname's attribute number -> status's)
// would turn Option[string] into string in the generated code.
func TestCacheVerify_TamperedEntryIsSQLETCH205(t *testing.T) {
	cfg := writeCacheVerifyProject(t)
	mustGenerate(t, cfg)
	tamperCacheFile(t, cfg, cacheVerifyEntry, `"src_att": 3`, `"src_att": 2`)
	tampered := regenerateFromTampered(t, cfg)

	// Plain check stays offline and does not look.
	if res := runMode(t, cfg, ModeCheck); len(res.Diags) != 0 || !res.Offline {
		t.Fatalf("plain check must stay offline and silent: offline=%v %+v", res.Offline, res.Diags)
	}

	res := runMode(t, cfg, ModeCheckExhaustive)
	got := cacheMismatches(res)
	if len(got) != 1 || len(res.Diags) != 1 {
		t.Fatalf("want exactly one SQLETCH205, got %+v", res.Diags)
	}
	d := got[0]
	if d.Severity != diagnostics.Error {
		t.Errorf("severity = %v, want error", d.Severity)
	}
	if filepath.Base(d.Span.File) != "q.sql" {
		t.Errorf("an entry mismatch is reported at the query, got span %+v", d.Span)
	}
	for _, want := range []string{cacheVerifyEntry, "nickname"} {
		if !strings.Contains(d.Message, want) {
			t.Errorf("message %q does not name %q", d.Message, want)
		}
	}
	if !strings.Contains(d.Hint, "sqletch generate") {
		t.Errorf("hint %q does not name sqletch generate", d.Hint)
	}
	// Read-only: the forged file is reported, never repaired.
	after := readCacheFiles(t, cfg)
	for rel, b := range tampered {
		if after[rel] != b {
			t.Errorf("%s was rewritten by check --exhaustive", rel)
		}
	}
}

func TestCacheVerify_TamperedCatalogIsSQLETCH205(t *testing.T) {
	cfg := writeCacheVerifyProject(t)
	mustGenerate(t, cfg)
	fresh := readCacheFiles(t, cfg)
	// nickname is the only nullable column of the schema.
	tamperCacheFile(t, cfg, "catalog.json", `"not_null": false`, `"not_null": true`)
	tampered := regenerateFromTampered(t, cfg)

	if res := runMode(t, cfg, ModeCheck); len(res.Diags) != 0 || !res.Offline {
		t.Fatalf("plain check must stay offline and silent: offline=%v %+v", res.Offline, res.Diags)
	}

	res := runMode(t, cfg, ModeCheckExhaustive)
	got := cacheMismatches(res)
	if len(got) != 1 || len(res.Diags) != 1 {
		t.Fatalf("want exactly one SQLETCH205, got %+v", res.Diags)
	}
	d := got[0]
	if d.Span.File != cfg.Path {
		t.Errorf("a catalog mismatch is reported at the config, got span %+v", d.Span)
	}
	if !strings.Contains(d.Message, "catalog.json") {
		t.Errorf("message %q does not name catalog.json", d.Message)
	}
	after := readCacheFiles(t, cfg)
	for rel, b := range tampered {
		if after[rel] != b {
			t.Errorf("%s was rewritten by check --exhaustive", rel)
		}
	}

	// The hint's fix works: without the named file, generate rewrites
	// it from the database.
	if !strings.Contains(d.Hint, "sqletch generate") {
		t.Errorf("hint %q does not name sqletch generate", d.Hint)
	}
	if err := os.Remove(filepath.Join(cfg.Abs(cfg.Cache.Path), "catalog.json")); err != nil {
		t.Fatal(err)
	}
	mustGenerate(t, cfg)
	for rel, b := range fresh {
		if got := readCacheFiles(t, cfg)[rel]; got != b {
			t.Errorf("%s after the fix:\n%s\nwant:\n%s", rel, got, b)
		}
	}
	if res := runMode(t, cfg, ModeCheckExhaustive); len(res.Diags) != 0 {
		t.Errorf("the repaired cache must verify: %+v", res.Diags)
	}
}

// A connected run adopts the server's record (env.json) when the tree has
// none. check --exhaustive does so only after the verification passed: a
// mismatch leaves the committed tree as it was, the missing sidecar
// included.
func TestCacheVerify_MismatchWritesNoEnvRecord(t *testing.T) {
	for _, tc := range []struct{ name, rel, old, repl string }{
		{"catalog", "catalog.json", `"not_null": false`, `"not_null": true`},
		{"entry", cacheVerifyEntry, `"src_att": 3`, `"src_att": 2`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := writeCacheVerifyProject(t)
			mustGenerate(t, cfg)
			fresh := readCacheFiles(t, cfg)
			env := filepath.Join(cfg.Abs(cfg.Cache.Path), "env.json")
			if fresh["env.json"] == "" {
				t.Fatalf("generate wrote no env.json: %v", fresh)
			}
			if err := os.Remove(env); err != nil {
				t.Fatal(err)
			}
			tamperCacheFile(t, cfg, tc.rel, tc.old, tc.repl)
			tampered := readCacheFiles(t, cfg)

			if got := cacheMismatches(runMode(t, cfg, ModeCheckExhaustive)); len(got) != 1 {
				t.Fatalf("want one SQLETCH205, got %+v", got)
			}
			after := readCacheFiles(t, cfg)
			if _, ok := after["env.json"]; ok {
				t.Error("check --exhaustive wrote env.json although the verification reported a difference")
			}
			for rel, b := range tampered {
				if after[rel] != b {
					t.Errorf("%s was rewritten by check --exhaustive", rel)
				}
			}

			// Once the tree verifies, the record is adopted as before.
			writeCacheFile(t, cfg, tc.rel, fresh[tc.rel])
			if res := runMode(t, cfg, ModeCheckExhaustive); len(res.Diags) != 0 {
				t.Fatalf("the restored cache must verify: %+v", res.Diags)
			}
			if got := readCacheFiles(t, cfg)["env.json"]; got != fresh["env.json"] {
				t.Errorf("env.json after a passing check --exhaustive:\n%s\nwant:\n%s", got, fresh["env.json"])
			}
		})
	}
}

// A source relation and a source attribute are two differences: a
// message that prints equal attribute numbers explains nothing.
func TestEntryDifference_SourceRelation(t *testing.T) {
	entry := func(rel uint32, att int16) *cache.OracleEntry {
		return &cache.OracleEntry{Columns: []cache.EntryColumn{{Name: "id", SrcRel: rel, SrcAtt: att}}}
	}
	got, relation := entryDifference(entry(16384, 1), entry(16385, 1))
	if !relation || !strings.Contains(got, "source relation of result column 1 (id)") || strings.Contains(got, "attribute") {
		t.Errorf("relation = %v, difference = %q", relation, got)
	}
	got, relation = entryDifference(entry(16384, 2), entry(16384, 3))
	if relation || !strings.Contains(got, "cache: attribute 2; database: attribute 3") {
		t.Errorf("relation = %v, difference = %q", relation, got)
	}

	cfg := config.Config{}
	cfg.Cache.Path = ".sqletch/cache"
	d := cacheMismatchDiag(cfg, diagnostics.Span{}, "oracle/gen/A/maximal.json", "x")
	if want := "delete .sqletch/cache/oracle/gen/A/maximal.json and run `sqletch generate`: it rewrites the file from the database; review the diff before committing it"; d.Hint != want {
		t.Errorf("hint = %q, want %q", d.Hint, want)
	}
	d = cacheMismatchDiag(cfg, diagnostics.Span{}, "oracle/gen/A/maximal.json", "x", cacheFilePath(cfg, "catalog.json"))
	if want := "delete .sqletch/cache/oracle/gen/A/maximal.json and .sqletch/cache/catalog.json and run `sqletch generate`: it rewrites the files from the database; review the diff before committing it"; d.Hint != want {
		t.Errorf("hint = %q, want %q", d.Hint, want)
	}
}

// The entry hint's fix: delete the named entry, run generate.
func TestCacheVerify_EntryHintRepairs(t *testing.T) {
	cfg := writeCacheVerifyProject(t)
	mustGenerate(t, cfg)
	fresh := readCacheFiles(t, cfg)
	tamperCacheFile(t, cfg, cacheVerifyEntry, `"src_att": 3`, `"src_att": 2`)
	if got := cacheMismatches(runMode(t, cfg, ModeCheckExhaustive)); len(got) != 1 {
		t.Fatalf("want one SQLETCH205, got %+v", got)
	}
	if err := os.Remove(filepath.Join(cfg.Abs(cfg.Cache.Path), filepath.FromSlash(cacheVerifyEntry))); err != nil {
		t.Fatal(err)
	}
	mustGenerate(t, cfg)
	for rel, b := range fresh {
		if got := readCacheFiles(t, cfg)[rel]; got != b {
			t.Errorf("%s after the fix:\n%s\nwant:\n%s", rel, got, b)
		}
	}
}

// The versions are compared as the catalog is read: a record of what the
// views read that states no version has version 1, and no record has none.
func TestRecordDifference_ViewReads(t *testing.T) {
	cat := func(reads bool, version int) *cache.Catalog {
		return &cache.Catalog{ViewReads: reads, ViewReadsVersion: version, Tables: []cache.Table{{Name: "v", IsView: true}}}
	}
	for _, tc := range []struct {
		name            string
		committed, live *cache.Catalog
		want            string // "" = no difference
	}{
		{"version 1 and 2", cat(true, 0), cat(true, 2), "version 1, this sqletch reads the schema under version 2"},
		{"no record and version 1", cat(false, 0), cat(true, 0), "version 0, this sqletch reads the schema under version 1"},
		{"no record and version 2", cat(false, 0), cat(true, 2), "version 0, this sqletch reads the schema under version 2"},
		{"version 1, stated and not", cat(true, 1), cat(true, 0), ""},
		{"a version without a record", cat(false, 2), cat(true, 2), "version 0, this sqletch reads the schema under version 2"},
		{"no views in the cache", &cache.Catalog{}, cat(true, 2), ""},
	} {
		got, differs := recordDifference(tc.committed, tc.live)
		if differs != (tc.want != "") || !strings.Contains(got, tc.want) {
			t.Errorf("%s: %q, want %q", tc.name, got, tc.want)
		}
	}
}
