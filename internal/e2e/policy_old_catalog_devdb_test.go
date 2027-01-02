//go:build devdb

package e2e_test

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/moznion/go-sqletch/internal/cache"
	"github.com/moznion/go-sqletch/internal/cli"
	"github.com/moznion/go-sqletch/internal/devdb"
)

// runPolicyOldCatalog holds a project an earlier release generated, with
// every query in the cache, whose catalog lacks what shows that a query
// returns rows of audit_logs. old turns the current catalog into that one.
// Neither the schema nor a query changes: check refuses offline, and
// generate connects and names the reason (design 14 §17.3).
func runPolicyOldCatalog(t *testing.T, ctx context.Context, dialectName, serverVersion, dsn, tables, schema, query, reason string, old func(*cache.Catalog)) {
	t.Helper()
	dir := t.TempDir()
	configPath := filepath.Join(dir, "sqletch.yaml")
	config := policyViewConfig(dialectName, serverVersion, dsn, "bigint", tables)
	writeFile(t, dir, "db/schema.sql", schema)
	writeFile(t, dir, "queries/q.sql", query)
	opts := cli.RunOptions{AllowDestructive: true}
	run := func(check bool) (int, string) {
		var out, errW bytes.Buffer
		var code int
		if check {
			code = cli.Check(ctx, configPath, false, false, opts, &out, &errW)
		} else {
			code = cli.Generate(ctx, configPath, false, opts, &out, &errW)
		}
		return code, out.String() + errW.String()
	}
	// Without the policy, the query is accepted: that fills the cache, in
	// which an earlier release accepted it with the policy too.
	writeFile(t, dir, "sqletch.yaml", config[:strings.Index(config, "policies:")])
	if code, text := run(false); code != cli.ExitOK {
		t.Fatalf("generate without a policy: exit %d\n%s", code, text)
	}
	catPath := filepath.Join(dir, ".sqletch", "cache", cache.CatalogFile)
	raw, err := os.ReadFile(catPath)
	if err != nil {
		t.Fatal(err)
	}
	var cat cache.Catalog
	if err := json.Unmarshal(raw, &cat); err != nil {
		t.Fatal(err)
	}
	old(&cat)
	b, err := cache.EncodeCatalog(&cat)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(catPath, b, 0o644); err != nil {
		t.Fatal(err)
	}
	writeFile(t, dir, "sqletch.yaml", config)
	if code, text := run(true); code == cli.ExitOK || !strings.Contains(text, "SQLETCH134") || !strings.Contains(text, "older sqletch") {
		t.Errorf("check on the old catalog: exit %d\n%s", code, text)
	}
	if code, text := run(false); code == cli.ExitOK || !strings.Contains(text, "SQLETCH134") || !strings.Contains(text, reason) {
		t.Errorf("generate on the old catalog: exit %d, want SQLETCH134 with %q\n%s", code, reason, text)
	}
}

func TestMySQLPolicyMergeTable_OldCatalog(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Minute)
	defer cancel()
	dsn, cleanup, err := devdb.AcquireMySQLDSN(ctx, devdb.Config{
		DSN: os.Getenv("SQLETCH_TEST_MYSQL_DSN"), AllowDestructive: true, ServerVersion: "8.4",
	})
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	// Both tables are designated here, and the columns mix: the old record
	// does not say that all_audit is a MERGE table.
	// The query states the policy's condition itself, so that its cached text
	// is the one the policy asks for and check needs no database.
	runPolicyOldCatalog(t, ctx, "mysql", "8.4", dsn, "audit_logs, all_audit", `
CREATE TABLE audit_logs (tenant_id BIGINT NOT NULL, account_id BIGINT NOT NULL) ENGINE=MyISAM;
CREATE TABLE all_audit (account_id BIGINT NOT NULL, tenant_id BIGINT NOT NULL) ENGINE=MERGE UNION=(audit_logs);
`, "-- name: All :many\n-- @param tenant_id: bigint\nSELECT a.account_id FROM all_audit AS a WHERE a.tenant_id = :tenant_id LIMIT 10;\n", "by position", func(cat *cache.Catalog) {
		cat.Inheritance, cat.Inherits = 0, nil
	})
	runPolicyOldCatalog(t, ctx, "mysql", "8.4", dsn, "audit_logs", `
CREATE TABLE audit_logs (id BIGINT NOT NULL, tenant_id BIGINT NOT NULL, KEY (id)) ENGINE=MyISAM;
CREATE TABLE all_audit (id BIGINT NOT NULL, tenant_id BIGINT NOT NULL, KEY (id)) ENGINE=MERGE UNION=(audit_logs);
`, "-- name: All :many\nSELECT a.id FROM all_audit AS a LIMIT 10;\n", "MERGE table", func(cat *cache.Catalog) {
		cat.Inheritance, cat.Inherits = 0, nil
	})
}

// A harmless view of the same name in another schema is in the old catalog
// and does not say what the query reads.
func TestPgPolicyZeroColumnRelations_OldCatalog(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	dsn, cleanup, err := devdb.AcquireDSN(ctx, devdb.Config{
		DSN: os.Getenv("SQLETCH_TEST_DSN"), AllowDestructive: true, ServerVersion: "16",
	})
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	const tables = `
DROP SCHEMA IF EXISTS old_catalog CASCADE;
CREATE SCHEMA old_catalog;
CREATE TABLE audit_logs (id BIGINT PRIMARY KEY, tenant_id BIGINT NOT NULL);
CREATE VIEW audit_rows AS SELECT FROM audit_logs;
`
	for name, more := range map[string]string{
		"alone":     "",
		"same name": "CREATE VIEW old_catalog.audit_rows AS SELECT 1 AS one;\n",
	} {
		t.Run(name, func(t *testing.T) {
			runPolicyOldCatalog(t, ctx, "postgres", "16", dsn, "audit_logs", tables+more,
				"-- name: Count :one\nSELECT count(*) AS n FROM public.audit_rows;\n", `"audit_logs"`, func(cat *cache.Catalog) {
					cat.Inheritance = 1
					cat.Tables = slices.DeleteFunc(cat.Tables, func(tbl cache.Table) bool { return len(tbl.Cols) == 0 })
					cat.ViewReads = more != ""
				})
		})
	}
}
