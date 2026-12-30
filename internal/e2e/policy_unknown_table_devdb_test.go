//go:build devdb

package e2e_test

import (
	"bytes"
	"context"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/moznion/go-sqletch/internal/cli"
	"github.com/moznion/go-sqletch/internal/config"
	"github.com/moznion/go-sqletch/internal/devdb"
)

// A standalone foreign table is a relation queries read, but the
// PostgreSQL snapshot does not hold it (design 14 §19): a policy that
// designates it is woven, not SQLETCH136, as long as a query of the run
// names it. A name that neither the snapshot nor a query has stays
// refused.
//
// It always runs in its own disposable container, whatever
// SQLETCH_TEST_DSN says: a foreign table needs an extension and a
// server, which only a superuser creates and which are objects of the
// whole database.
func TestPostgresPolicyForeignTableCLI(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	dsn, cleanup, err := devdb.AcquireDSN(ctx, devdb.Config{AllowDestructive: true, ServerVersion: "16"})
	if err != nil {
		t.Fatalf("start a PostgreSQL container: %v", err)
	}
	defer cleanup()

	dir := t.TempDir()
	configPath := filepath.Join(dir, "sqletch.yaml")
	opts := cli.RunOptions{AllowDestructive: true}
	generate := func() (int, string) {
		var out, errW bytes.Buffer
		code := cli.Generate(ctx, configPath, false, opts, &out, &errW)
		return code, out.String() + errW.String()
	}
	designate := func(tables string) {
		writeFile(t, dir, "sqletch.yaml", policyViewConfig("postgres", "16", dsn, "bigint", tables))
	}
	editorFindings := func() string {
		t.Helper()
		cfg, diags := config.Load(configPath)
		if len(diags) > 0 {
			t.Fatalf("config: %+v", diags)
		}
		res, err := cli.NewOfflineChecker(cfg).Check(nil)
		if err != nil {
			t.Fatal(err)
		}
		var codes []string
		for _, ds := range res.Diags {
			for _, d := range ds {
				codes = append(codes, string(d.Code))
			}
		}
		return strings.Join(codes, " ")
	}

	writeFile(t, dir, "db/schema.sql", `CREATE TABLE actors (id BIGINT PRIMARY KEY, name TEXT NOT NULL);
CREATE EXTENSION IF NOT EXISTS postgres_fdw;
CREATE SERVER other FOREIGN DATA WRAPPER postgres_fdw;
CREATE FOREIGN TABLE remote_orders (id BIGINT NOT NULL, tenant_id BIGINT NOT NULL, note TEXT) SERVER other;
`)
	writeFile(t, dir, "queries/actors.sql", "-- name: Actors :many\nSELECT a.id FROM actors AS a ORDER BY a.id LIMIT 10;\n")
	const remote = "-- name: RemoteOrders :many\nSELECT o.id FROM remote_orders AS o WHERE o.note = :note ORDER BY o.id LIMIT 10;\n"

	// 1. A query reads the foreign table: the policy is woven.
	writeFile(t, dir, "queries/remote.sql", remote)
	designate("remote_orders")
	if code, text := generate(); code != cli.ExitOK {
		t.Fatalf("generate with a designated foreign table: exit %d\n%s", code, text)
	}
	if gen := readFile(t, dir, "gen/remote_orders.sql.gen.go"); !strings.Contains(gen, "(o.tenant_id = :tenant_id)") {
		t.Errorf("designated foreign table not woven:\n%s", gen)
	}
	if got := editorFindings(); got != "" {
		t.Errorf("the editor disagrees with generate: %s", got)
	}

	// 2. A misspelled name beside it is still refused, alone.
	designate("remote_orders, remote_order")
	code, text := generate()
	if code == cli.ExitOK || strings.Count(text, "SQLETCH136") != 1 || !strings.Contains(text, `"remote_order"`) {
		t.Errorf("want one SQLETCH136 for the misspelled name: exit %d\n%s", code, text)
	}
	if got := editorFindings(); got != "SQLETCH136" {
		t.Errorf("the editor reports %q, want SQLETCH136", got)
	}

	// 3. With no query naming the foreign table, nothing says the name
	// is a relation.
	designate("remote_orders")
	writeFile(t, dir, "queries/remote.sql", "-- name: MoreActors :many\nSELECT a.name FROM actors AS a ORDER BY a.id LIMIT 10;\n")
	code, text = generate()
	if code == cli.ExitOK || strings.Count(text, "SQLETCH136") != 1 || !strings.Contains(text, `"remote_orders"`) {
		t.Errorf("want SQLETCH136 for a name nothing reads: exit %d\n%s", code, text)
	}
}
