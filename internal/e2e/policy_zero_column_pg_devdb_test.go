//go:build devdb

package e2e_test

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/moznion/go-sqletch/internal/cache"
	"github.com/moznion/go-sqletch/internal/cli"
	"github.com/moznion/go-sqletch/internal/devdb"
)

// PostgreSQL allows a relation without columns. A query still counts its
// rows, so a view of that form over a designated table is refused like
// any other (design 14 §16), and the snapshot has to hold it. Dropping
// every column leaves the same kind of relation.
func TestPgPolicyZeroColumnRelations(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	dsn, cleanup, err := devdb.AcquireDSN(ctx, devdb.Config{
		DSN: os.Getenv("SQLETCH_TEST_DSN"), AllowDestructive: true, ServerVersion: "16",
	})
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	dir := t.TempDir()
	writeFile(t, dir, "db/schema.sql", policyViewSchema("BIGINT", "TEXT")+`
CREATE VIEW audit_rows AS SELECT FROM audit_logs;
CREATE VIEW over_rows AS SELECT 1 AS one FROM audit_rows;
CREATE VIEW actor_rows AS SELECT FROM actors;
CREATE TABLE no_cols ();
CREATE TABLE dropped (id BIGINT);
ALTER TABLE dropped DROP COLUMN id;
`)
	writeFile(t, dir, "sqletch.yaml", policyViewConfig("postgres", "16", dsn, "bigint", "audit_logs"))
	generate := func(queries string) (int, string) {
		t.Helper()
		writeFile(t, dir, "queries/q.sql", queries)
		var out, errW bytes.Buffer
		code := cli.Generate(ctx, filepath.Join(dir, "sqletch.yaml"), false, cli.RunOptions{AllowDestructive: true}, &out, &errW)
		return code, out.String() + errW.String()
	}
	count := func(rel string) string {
		return "-- name: Count :one\nSELECT count(*) AS n FROM " + rel + " AS v;\n"
	}
	for _, rel := range []string{"audit_rows", "over_rows"} {
		if code, text := generate(count(rel)); code == cli.ExitOK || !strings.Contains(text, "SQLETCH134") {
			t.Errorf("count over %s: exit %d, want SQLETCH134\n%s", rel, code, text)
		}
	}
	for _, rel := range []string{"actor_rows", "no_cols", "dropped"} {
		if code, text := generate(count(rel)); code != cli.ExitOK {
			t.Errorf("count over %s: exit %d, want it accepted\n%s", rel, code, text)
		}
	}
	b, err := os.ReadFile(filepath.Join(dir, ".sqletch", "cache", cache.CatalogFile))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(b), `"cols": null`) || strings.Count(string(b), `"cols": []`) != 4 {
		t.Errorf("want four relations with an empty column list in the catalog:\n%s", b)
	}
}
