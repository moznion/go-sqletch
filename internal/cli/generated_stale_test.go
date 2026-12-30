package cli

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"github.com/moznion/go-sqletch/internal/config"
	"github.com/moznion/go-sqletch/internal/diagnostics"
)

// staleDiags runs check in the given mode and returns the SQLETCH323
// diagnostics' files (sorted, relative to the project) plus the result.
func staleDiags(t *testing.T, cfg config.Config, mode Mode) ([]string, *Result) {
	t.Helper()
	res, err := Run(context.Background(), cfg, mode, RunOptions{})
	if err != nil {
		t.Fatalf("check: %v", err)
	}
	var files []string
	for _, d := range res.Diags {
		if d.Code != diagnostics.CodeGeneratedStale {
			continue
		}
		if d.Severity != diagnostics.Error {
			t.Errorf("SQLETCH323 must be an error: %+v", d)
		}
		if d.Hint != "run `sqletch generate`" {
			t.Errorf("SQLETCH323 hint = %q, want %q", d.Hint, "run `sqletch generate`")
		}
		rel, err := filepath.Rel(cfg.Dir, d.Span.File)
		if err != nil {
			t.Fatal(err)
		}
		files = append(files, filepath.ToSlash(rel))
	}
	sort.Strings(files)
	return files, res
}

func wantStale(t *testing.T, got []string, want ...string) {
	t.Helper()
	sort.Strings(want)
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Fatalf("SQLETCH323 files:\n got %q\nwant %q", got, want)
	}
}

// generateFirst puts a project in the state check expects of one that
// passes: the generated files of its current inputs on disk.
func generateFirst(t *testing.T, cfg config.Config, opts RunOptions) {
	t.Helper()
	res, err := Run(context.Background(), cfg, ModeGenerate, opts)
	if err != nil {
		t.Fatalf("generate: %v", err)
	}
	if diagnostics.HasErrors(res.Diags) {
		t.Fatalf("generate diagnostics: %+v", res.Diags)
	}
}

func reloadConfig(t *testing.T, cfg config.Config, appendYAML string) config.Config {
	t.Helper()
	prev, err := os.ReadFile(cfg.Path)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(cfg.Path, append(prev, appendYAML...), 0o644); err != nil {
		t.Fatal(err)
	}
	next, diags := config.Load(cfg.Path)
	if diagnostics.HasErrors(diags) {
		t.Fatalf("config: %+v", diags)
	}
	return next
}

// What generate wrote is what check accepts, in both check modes, and
// check stays offline while it compares.
func TestCheck_FreshlyGeneratedOutputIsCurrent(t *testing.T) {
	cfg := writeFanOutProject(t, "")
	mustGenerate(t, cfg)
	for _, mode := range []Mode{ModeCheck, ModeCheckExhaustive} {
		got, res := staleDiags(t, cfg, mode)
		wantStale(t, got)
		if diagnostics.HasErrors(res.Diags) {
			t.Fatalf("mode %d: %+v", mode, res.Diags)
		}
		if mode == ModeCheck && !res.Offline {
			t.Errorf("a warm check must stay offline")
		}
	}
}

// A generated file whose bytes differ from what generate writes is
// SQLETCH323 at that file, one diagnostic per file, and check leaves it
// as it found it.
func TestCheck_EditedGeneratedFileIsStale(t *testing.T) {
	cfg := writeFanOutProject(t, "")
	mustGenerate(t, cfg)
	p := filepath.Join(cfg.Dir, "app", "signin", "gen", "search_users.sql.gen.go")
	orig, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	edited := append(append([]byte{}, orig...), "\n// drift\n"...)
	if err := os.WriteFile(p, edited, 0o644); err != nil {
		t.Fatal(err)
	}
	for _, mode := range []Mode{ModeCheck, ModeCheckExhaustive} {
		got, _ := staleDiags(t, cfg, mode)
		wantStale(t, got, "app/signin/gen/search_users.sql.gen.go")
	}
	after, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(after, edited) {
		t.Errorf("check must not rewrite a stale file")
	}
}

// Every file generate writes for a target is compared, not just the
// per-query ones.
func TestCheck_EveryGeneratedFileIsCompared(t *testing.T) {
	cfg := writeFanOutProject(t, "")
	mustGenerate(t, cfg)
	genDir := filepath.Join(cfg.Dir, "app", "signup", "gen")
	entries, err := os.ReadDir(genDir)
	if err != nil {
		t.Fatal(err)
	}
	var want []string
	for _, e := range entries {
		p := filepath.Join(genDir, e.Name())
		f, err := os.OpenFile(p, os.O_APPEND|os.O_WRONLY, 0)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := f.WriteString(" "); err != nil {
			t.Fatal(err)
		}
		if err := f.Close(); err != nil {
			t.Fatal(err)
		}
		want = append(want, "app/signup/gen/"+e.Name())
	}
	if len(want) < 3 {
		t.Fatalf("fixture: expected db, querier and query files, got %q", want)
	}
	got, _ := staleDiags(t, cfg, ModeCheck)
	wantStale(t, got, want...)
}

// A file generate would write that is absent is SQLETCH323 too, and
// check does not create it.
func TestCheck_MissingGeneratedFileIsStale(t *testing.T) {
	cfg := writeFanOutProject(t, "")
	mustGenerate(t, cfg)
	p := filepath.Join(cfg.Dir, "app", "signin", "gen", "db.gen.go")
	if err := os.Remove(p); err != nil {
		t.Fatal(err)
	}
	got, _ := staleDiags(t, cfg, ModeCheck)
	wantStale(t, got, "app/signin/gen/db.gen.go")
	if _, err := os.Stat(p); !os.IsNotExist(err) {
		t.Errorf("check must not write the missing file (err=%v)", err)
	}
}

// A *.gen.go file generate would sweep (a deleted or renamed query's)
// is SQLETCH323; a hand-written neighbour and a subdirectory are not
// sqletch's files and are not reported.
func TestCheck_LeftoverGeneratedFileIsStale(t *testing.T) {
	cfg := writeFanOutProject(t, "")
	mustGenerate(t, cfg)
	genDir := filepath.Join(cfg.Dir, "app", "signin", "gen")
	for _, name := range []string{"old_query.sql.gen.go", "helpers.go"} {
		if err := os.WriteFile(filepath.Join(genDir, name), []byte("package gen\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.MkdirAll(filepath.Join(genDir, "nested.gen.go"), 0o755); err != nil {
		t.Fatal(err)
	}
	got, _ := staleDiags(t, cfg, ModeCheck)
	wantStale(t, got, "app/signin/gen/old_query.sql.gen.go")
}

// A project that never ran generate has none of its generated files:
// each one is reported, in every target.
func TestCheck_NeverGeneratedProjectIsStale(t *testing.T) {
	cfg := writeFanOutProject(t, "")
	got, _ := staleDiags(t, cfg, ModeCheck)
	wantStale(t, got,
		"app/signin/gen/db.gen.go", "app/signin/gen/querier.gen.go", "app/signin/gen/search_users.sql.gen.go",
		"app/signup/gen/db.gen.go", "app/signup/gen/querier.gen.go", "app/signup/gen/search_users.sql.gen.go")
	for _, app := range []string{"signin", "signup"} {
		if _, err := os.Stat(filepath.Join(cfg.Dir, "app", app, "gen")); !os.IsNotExist(err) {
			t.Errorf("check must not create the output directory of %s (err=%v)", app, err)
		}
	}
}

// A config change that alters generated code without touching the
// cache (the default query timeout is a codegen input only) leaves the
// committed files stale while every oracle lookup hits.
func TestCheck_ConfigChangeMakesGeneratedCodeStale(t *testing.T) {
	cfg := writeFanOutProject(t, "")
	mustGenerate(t, cfg)
	cfg = reloadConfig(t, cfg, "query_timeout:\n  default: 5s\n")
	got, res := staleDiags(t, cfg, ModeCheck)
	wantStale(t, got, "app/signin/gen/search_users.sql.gen.go", "app/signup/gen/search_users.sql.gen.go")
	if res.OracleMiss != 0 {
		t.Errorf("the timeout default re-keys nothing, got %d misses", res.OracleMiss)
	}
	mustGenerate(t, cfg)
	got, _ = staleDiags(t, cfg, ModeCheck)
	wantStale(t, got)
}

// The case the check exists for: a policy added to sqletch.yaml after
// the last generate. The files on disk compose unscoped SQL; check
// must not pass until generate has rewritten them.
func TestCheck_PolicyAddedAfterGenerateIsStale(t *testing.T) {
	dir := t.TempDir()
	const schema = `CREATE TABLE users (
    id        BIGINT AUTO_INCREMENT PRIMARY KEY,
    tenant_id BIGINT NOT NULL,
    email     VARCHAR(255) NOT NULL
);
`
	const query = `-- name: ListUsers :many
SELECT u.id, u.email
FROM users AS u
WHERE u.id > 0
ORDER BY u.id
LIMIT 10;
`
	cfg := writeNativeMySQLProject(t, dir, schema, query)
	mustGenerate(t, cfg)
	queryFile := filepath.Join(dir, "gen", "list_users.sql.gen.go")
	before, err := os.ReadFile(queryFile)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(before, []byte("tenant_id")) {
		t.Fatalf("fixture: the unscoped query must not mention tenant_id")
	}

	cfg = reloadConfig(t, cfg, `policies:
  - name: tenant_scope
    tables: [users]
    predicate: "{}.tenant_id = :tenant_id"
    param:
      name: tenant_id
      type: bigint
`)
	for _, mode := range []Mode{ModeCheck, ModeCheckExhaustive} {
		got, res := staleDiags(t, cfg, mode)
		if len(got) == 0 {
			t.Fatalf("mode %d: check passed over unscoped generated code: %+v", mode, res.Diags)
		}
		found := false
		for _, f := range got {
			found = found || f == "gen/list_users.sql.gen.go"
		}
		if !found {
			t.Errorf("mode %d: the query file must be reported, got %q", mode, got)
		}
	}

	mustGenerate(t, cfg)
	after, err := os.ReadFile(queryFile)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(after, []byte("tenant_id")) {
		t.Fatalf("generate must weave the policy")
	}
	got, _ := staleDiags(t, cfg, ModeCheck)
	wantStale(t, got)
}

// When the run cannot produce the generated bytes, it reports why and
// compares nothing: SQLETCH323 would only repeat the same problem once
// per file.
func TestCheck_EarlierErrorsSkipTheComparison(t *testing.T) {
	cfg := writeFanOutProject(t, "")
	p := filepath.Join(cfg.Dir, "app", "signin", "queries", "dup.sql")
	if err := os.WriteFile(p, []byte(nativeCLIQuery), 0o644); err != nil {
		t.Fatal(err)
	}
	got, res := staleDiags(t, cfg, ModeCheck)
	wantStale(t, got)
	if !hasCode(res.Diags, diagnostics.CodeDuplicateQueryName) {
		t.Fatalf("want SQLETCH004, got %+v", res.Diags)
	}
}

// An output directory outside the project is written by generate but
// never swept, so check compares the files generate writes there and
// does not call an unrelated *.gen.go a leftover.
func TestCheck_OutsideProjectOutputIsComparedNotSwept(t *testing.T) {
	outside := filepath.Join(t.TempDir(), "gen")
	cfg := writeFanOutProject(t, `targets:
  - queries: ["app/signin/queries/q.sql"]
    output:
      package: gen
      path: `+filepath.ToSlash(outside)+"\n")
	res, err := Run(context.Background(), cfg, ModeGenerate, RunOptions{})
	if err != nil || diagnostics.HasErrors(res.Diags) {
		t.Fatalf("generate: %v %+v", err, res)
	}
	if err := os.WriteFile(filepath.Join(outside, "other.gen.go"), []byte("package gen\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	got, _ := staleDiags(t, cfg, ModeCheck)
	wantStale(t, got)

	if err := os.Remove(filepath.Join(outside, "db.gen.go")); err != nil {
		t.Fatal(err)
	}
	res, err = Run(context.Background(), cfg, ModeCheck, RunOptions{})
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	for _, d := range res.Diags {
		if d.Code == diagnostics.CodeGeneratedStale {
			n++
			if d.Span.File != filepath.Join(outside, "db.gen.go") {
				t.Errorf("span = %q", d.Span.File)
			}
		}
	}
	if n != 1 {
		t.Fatalf("want one SQLETCH323 for the missing file, got %+v", res.Diags)
	}
}

// The command: exit 1, the code and the hint on stderr, and the same
// through --json.
func TestCheckCommand_StaleGeneratedCodeExitsWithDiagnostics(t *testing.T) {
	cfg := writeFanOutProject(t, "")
	mustGenerate(t, cfg)
	p := filepath.Join(cfg.Dir, "app", "signin", "gen", "querier.gen.go")
	if err := os.WriteFile(p, []byte("package gen\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, jsonFormat := range []bool{false, true} {
		var out, errW bytes.Buffer
		code := Check(context.Background(), cfg.Path, false, jsonFormat, RunOptions{}, &out, &errW)
		if code != ExitDiagnostics {
			t.Fatalf("json=%v: exit %d, want %d\n%s", jsonFormat, code, ExitDiagnostics, errW.String())
		}
		for _, want := range []string{"SQLETCH323", "querier.gen.go", "run `sqletch generate`"} {
			if !strings.Contains(errW.String(), want) {
				t.Errorf("json=%v: stderr lacks %q:\n%s", jsonFormat, want, errW.String())
			}
		}
		if out.Len() != 0 {
			t.Errorf("json=%v: a failed check prints no summary, got %q", jsonFormat, out.String())
		}
	}
	var out, errW bytes.Buffer
	if code := Generate(context.Background(), cfg.Path, false, RunOptions{}, &out, &errW); code != ExitOK {
		t.Fatalf("generate: exit %d\n%s", code, errW.String())
	}
	out.Reset()
	errW.Reset()
	if code := Check(context.Background(), cfg.Path, false, false, RunOptions{}, &out, &errW); code != ExitOK {
		t.Fatalf("check after generate: exit %d\n%s", code, errW.String())
	}
}
