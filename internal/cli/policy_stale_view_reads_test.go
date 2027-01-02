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
)

// A SQLite catalog of view-reads version 1 leaves out a virtual table
// that a view reads in function form. A project with such a warm cache
// declares a policy: check and the language server stay offline and must
// not trust the record, and generate takes the snapshot again (design 14
// §16.2, §17.3).
func TestPolicy_SQLiteOldViewReadsRecord(t *testing.T) {
	const policyYAML = "policies:\n  - name: tenant_scope\n    tables: [docs]\n" +
		"    predicate: \"{}.tenant_id = :tenant_id\"\n    param:\n      name: tenant_id\n      type: text\n"
	cfg := writeOfflineProject(t, map[string]string{
		"sqletch.yaml":  sqliteDollarYAML,
		"db/schema.sql": fts5Schema + "CREATE VIEW v_docs AS SELECT d.body FROM docs('common') AS d;\nCREATE VIEW v_drafts AS SELECT r.body FROM drafts AS r;\n",
		"queries/q.sql": "-- name: Docs :many\n-- @column body: text\nSELECT v.body FROM v_docs AS v LIMIT 5;\n",
		"queries/r.sql": "-- name: Drafts :many\nSELECT v.body FROM v_drafts AS v LIMIT 5;\n",
	})
	run := func(mode Mode) *Result {
		t.Helper()
		res, err := Run(context.Background(), cfg, mode, RunOptions{})
		if err != nil {
			t.Fatal(err)
		}
		return res
	}
	if res := run(ModeGenerate); diagnostics.HasErrors(res.Diags) {
		t.Fatalf("generate without a policy: %+v", res.Diags)
	}
	// The catalog a release before the record of function forms wrote.
	catPath := filepath.Join(cfg.Abs(cfg.Cache.Path), cache.CatalogFile)
	raw, err := os.ReadFile(catPath)
	if err != nil {
		t.Fatal(err)
	}
	var cat map[string]any
	if err := json.Unmarshal(raw, &cat); err != nil {
		t.Fatal(err)
	}
	delete(cat, "view_reads_version")
	for _, tbl := range cat["tables"].([]any) {
		if m := tbl.(map[string]any); m["name"] == "v_docs" {
			delete(m, "reads")
		}
	}
	old, err := json.MarshalIndent(cat, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(catPath, old, 0o644); err != nil {
		t.Fatal(err)
	}
	// Without a policy nothing reads the record: the cache stays warm.
	if res := run(ModeGenerate); !res.Offline || diagnostics.HasErrors(res.Diags) {
		t.Fatalf("generate without a policy on the old catalog: offline %v, %+v", res.Offline, res.Diags)
	}

	yaml := filepath.Join(cfg.Dir, "sqletch.yaml")
	if err := os.WriteFile(yaml, []byte(sqliteDollarYAML+policyYAML), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg, diags := config.Load(yaml)
	if diagnostics.HasErrors(diags) {
		t.Fatalf("config: %+v", diags)
	}
	refused := func(diags []diagnostics.Diagnostic) (docs, drafts bool) {
		for _, d := range diags {
			if d.Code == diagnostics.CodePolicyViewRead {
				docs = docs || strings.Contains(d.Message, `"v_docs"`)
				drafts = drafts || strings.Contains(d.Message, `"v_drafts"`)
			}
		}
		return docs, drafts
	}
	check := run(ModeCheck)
	if docs, drafts := refused(check.Diags); !docs || !drafts || !check.Offline {
		t.Errorf("check on the old catalog: offline %v, want both views refused: %+v", check.Offline, check.Diags)
	}
	ws, err := NewOfflineChecker(cfg).Check(nil)
	if err != nil {
		t.Fatal(err)
	}
	var all []diagnostics.Diagnostic
	for _, ds := range ws.Diags {
		all = append(all, ds...)
	}
	if docs, drafts := refused(all); !docs || !drafts {
		t.Errorf("language server on the old catalog: want both views refused: %+v", all)
	}
	// generate reads the schema again: only the view over docs is left.
	gen := run(ModeGenerate)
	if docs, drafts := refused(gen.Diags); !docs || drafts || gen.Offline {
		t.Errorf("generate on the old catalog: offline %v, want only v_docs refused: %+v", gen.Offline, gen.Diags)
	}
	// That run stored the new snapshot: the next one is offline again.
	if err := os.Remove(filepath.Join(cfg.Dir, "queries", "q.sql")); err != nil {
		t.Fatal(err)
	}
	if res := run(ModeGenerate); !res.Offline || diagnostics.HasErrors(res.Diags) {
		t.Errorf("the next generate: offline %v, %+v", res.Offline, res.Diags)
	}
}
