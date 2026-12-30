//go:build devdb

package e2e_test

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/moznion/go-sqletch/internal/cli"
	"github.com/moznion/go-sqletch/internal/devdb"
)

// TestCacheVerify_PostgresAcrossEpochs pins `check --exhaustive`'s
// re-verification of the committed cache (design 04 §4.1) on the
// dialect where it cannot be a plain byte comparison: against a
// configured DSN every connected run resets the schema, so relation
// and user-defined type OIDs differ from the committed ones. A cache
// nobody edited must still verify, and an edited nullability flag or
// provenance must be SQLETCH205 with the tree left as it was.
func TestCacheVerify_PostgresAcrossEpochs(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	dsn, cleanup, err := devdb.AcquireDSN(ctx, devdb.Config{
		DSN:           os.Getenv("SQLETCH_TEST_DSN"),
		ServerVersion: "16",
	})
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()

	dir := t.TempDir()
	writeFile(t, dir, "db/schema.sql", `CREATE TYPE mood AS ENUM ('sad', 'ok');
CREATE TABLE t (id bigint PRIMARY KEY, name text NOT NULL, note text, mood mood NOT NULL);
CREATE TABLE u (id bigint PRIMARY KEY, t_id bigint NOT NULL);
`)
	writeFile(t, dir, "queries/a.sql", `-- name: A :many
SELECT t.id, t.name, t.note, t.mood, u.id AS u_id FROM t JOIN u ON u.t_id = t.id WHERE t.mood = :mood;
`)
	writeFile(t, dir, "sqletch.yaml", `version: 1
dialect: postgres
server_version: "16"
database:
  dsn: `+dsn+`
schema:
  files: [db/schema.sql]
targets:
  - queries: [queries/*.sql]
    output: {package: gen, path: gen}
cache:
  path: .sqletch/cache
`)
	configPath := filepath.Join(dir, "sqletch.yaml")
	opts := cli.RunOptions{AllowDestructive: true}
	const catalog, entry = ".sqletch/cache/catalog.json", ".sqletch/cache/oracle/gen/A/maximal.json"

	var out, errW bytes.Buffer
	if code := cli.Generate(ctx, configPath, false, opts, &out, &errW); code != cli.ExitOK {
		t.Fatalf("generate: exit %d\n%s%s", code, out.String(), errW.String())
	}
	committed := map[string]string{catalog: readFile(t, dir, catalog), entry: readFile(t, dir, entry)}
	check := func() (int, string) {
		t.Helper()
		var out, errW bytes.Buffer
		code := cli.Check(ctx, configPath, true, false, opts, &out, &errW)
		return code, out.String() + errW.String()
	}
	untouched := func(want map[string]string) {
		t.Helper()
		for rel, b := range want {
			if got := readFile(t, dir, rel); got != b {
				t.Errorf("%s was rewritten by check --exhaustive:\n%s\nwant:\n%s", rel, got, b)
			}
		}
	}

	// The check resets the database: a new epoch. Nothing was edited.
	code, output := check()
	if code != cli.ExitOK || !strings.Contains(output, "1 hits, 0 misses") {
		t.Fatalf("an untampered cache must verify after a reset: exit %d\n%s", code, output)
	}
	untouched(committed)

	// The premise: the reset database does not reproduce the committed
	// bytes, so a byte comparison would have failed above.
	scratch := t.TempDir()
	for _, rel := range []string{"db/schema.sql", "queries/a.sql", "sqletch.yaml"} {
		writeFile(t, scratch, rel, readFile(t, dir, rel))
	}
	out.Reset()
	errW.Reset()
	if code := cli.Generate(ctx, filepath.Join(scratch, "sqletch.yaml"), false, opts, &out, &errW); code != cli.ExitOK {
		t.Fatalf("generate (second epoch): exit %d\n%s%s", code, out.String(), errW.String())
	}
	if readFile(t, scratch, catalog) == committed[catalog] {
		t.Fatal("the reset database reproduced the committed catalog bytes: this test no longer exercises two epochs")
	}

	tamper := func(rel, old, repl string) map[string]string {
		t.Helper()
		if strings.Count(committed[rel], old) != 1 {
			t.Fatalf("%s: want exactly one %q:\n%s", rel, old, committed[rel])
		}
		forged := map[string]string{catalog: committed[catalog], entry: committed[entry]}
		forged[rel] = strings.Replace(committed[rel], old, repl, 1)
		for r, b := range forged {
			writeFile(t, dir, r, b)
		}
		return forged
	}

	// t.note is the schema's only nullable column: NOT NULL in the
	// catalog would turn Option[string] into string.
	forged := tamper(catalog, `"not_null": false`, `"not_null": true`)
	code, output = check()
	if code != cli.ExitDiagnostics || !strings.Contains(output, "SQLETCH205") || !strings.Contains(output, "catalog.json") {
		t.Errorf("a forged nullability flag must be SQLETCH205: exit %d\n%s", code, output)
	}
	untouched(forged)

	// note (attribute 3) passed off as name (attribute 2, NOT NULL).
	forged = tamper(entry, `"src_att": 3`, `"src_att": 2`)
	code, output = check()
	if code != cli.ExitDiagnostics || !strings.Contains(output, "SQLETCH205") || !strings.Contains(output, "oracle/gen/A/maximal.json") {
		t.Errorf("a forged provenance must be SQLETCH205: exit %d\n%s", code, output)
	}
	untouched(forged)

	// An enum label only the cache knows.
	forged = tamper(catalog, `"not_null": false`, `"not_null": false`)
	if strings.Count(committed[entry], `"sad"`) == 0 {
		t.Fatalf("the entry records no enum labels:\n%s", committed[entry])
	}
	forged[entry] = strings.ReplaceAll(committed[entry], `"sad"`, `"glad"`)
	writeFile(t, dir, entry, forged[entry])
	code, output = check()
	if code != cli.ExitDiagnostics || !strings.Contains(output, "SQLETCH205") {
		t.Errorf("a forged enum label must be SQLETCH205: exit %d\n%s", code, output)
	}
	untouched(forged)

	// A relation id edited in the catalog alone. The epoch-neutral form
	// hides the id itself, so the catalog compares equal and the entry,
	// which names its source relations by those ids, is where the edit
	// shows: the diagnostic must say that the relation differs and name
	// both files, and the fix its hint gives must work.
	m := regexp.MustCompile(`"oid": (\d+)`).FindStringSubmatch(committed[catalog])
	if m == nil {
		t.Fatalf("the catalog records no relation id:\n%s", committed[catalog])
	}
	forged = tamper(catalog, m[0], `"oid": 4`+m[1])
	code, output = check()
	if code != cli.ExitDiagnostics || !strings.Contains(output, "SQLETCH205") {
		t.Fatalf("a forged relation id must be SQLETCH205: exit %d\n%s", code, output)
	}
	if !strings.Contains(output, "source relation") || strings.Contains(output, "attribute") {
		t.Errorf("the difference is the source relation, not an attribute:\n%s", output)
	}
	if hint := output[strings.Index(output, "delete "):]; !strings.Contains(hint, catalog) || !strings.Contains(hint, entry) {
		t.Errorf("the hint must name the entry and the catalog:\n%s", output)
	}
	untouched(forged)
	for _, rel := range []string{catalog, entry} {
		if err := os.Remove(filepath.Join(dir, filepath.FromSlash(rel))); err != nil {
			t.Fatal(err)
		}
	}
	out.Reset()
	errW.Reset()
	if code := cli.Generate(ctx, configPath, false, opts, &out, &errW); code != cli.ExitOK {
		t.Fatalf("generate after the hint's fix: exit %d\n%s%s", code, out.String(), errW.String())
	}
	if code, output = check(); code != cli.ExitOK {
		t.Errorf("the cache must verify after the hint's fix: exit %d\n%s", code, output)
	}

	// Restored, it verifies again.
	tamper(catalog, `"not_null": false`, `"not_null": false`)
	if code, output = check(); code != cli.ExitOK {
		t.Errorf("the restored cache must verify: exit %d\n%s", code, output)
	}
}
