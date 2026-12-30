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

	"github.com/moznion/go-sqletch/internal/cli"
	"github.com/moznion/go-sqletch/internal/devdb"
	"github.com/moznion/go-sqletch/internal/diagnostics"
)

// TestCLIDestructiveResetGuard proves the H1 guard end to end against a
// REAL PostgreSQL: a cold run against a user-supplied database.dsn is
// refused with SQLETCH204 (nothing is dropped) unless --allow-destructive
// confirms the database is disposable.
func TestCLIDestructiveResetGuard(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()

	// A disposable container stands in for "a database the developer
	// pointed sqletch at": from the CLI's view its DSN is user-supplied.
	dsn, cleanup, err := devdb.AcquireDSN(ctx, devdb.Config{
		ServerVersion: "16",
	})
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()

	dir := t.TempDir()
	writeFile(t, dir, "db/schema.sql", "CREATE TABLE users (id bigint PRIMARY KEY, email text NOT NULL);\n")
	writeFile(t, dir, "queries/q.sql", "-- name: GetUser :one\nSELECT u.id, u.email FROM users AS u WHERE u.id = :id;\n")
	writeFile(t, dir, "sqletch.yaml", `version: 1
dialect: postgres
server_version: "16"
database:
  dsn: `+dsn+`
schema:
  files: [db/schema.sql]
targets:
  - queries: [queries/*.sql]
    output:
      package: gen
      path: gen
cache:
  path: .sqletch/cache
`)
	configPath := filepath.Join(dir, "sqletch.yaml")

	// Cold check WITHOUT the flag: refused with SQLETCH204, exit 1.
	var out, errW bytes.Buffer
	code := cli.Check(ctx, configPath, false, false, cli.RunOptions{}, &out, &errW)
	if code != cli.ExitDiagnostics {
		t.Fatalf("cold check without --allow-destructive: exit %d, want %d\n%s%s",
			code, cli.ExitDiagnostics, out.String(), errW.String())
	}
	if !strings.Contains(errW.String(), string(diagnostics.CodeDestructiveReset)) {
		t.Errorf("want %s in output:\n%s", diagnostics.CodeDestructiveReset, errW.String())
	}

	// Cold run WITH the flag: the reset proceeds and the query verifies.
	// (generate: a check of a project without generated files is
	// SQLETCH323.)
	out.Reset()
	errW.Reset()
	code = cli.Generate(ctx, configPath, false, cli.RunOptions{AllowDestructive: true}, &out, &errW)
	if code != cli.ExitOK {
		t.Fatalf("cold generate with --allow-destructive: exit %d\n%s%s",
			code, out.String(), errW.String())
	}
	out.Reset()
	errW.Reset()
	code = cli.Check(ctx, configPath, false, false, cli.RunOptions{AllowDestructive: true}, &out, &errW)
	if code != cli.ExitOK {
		t.Fatalf("check with --allow-destructive: exit %d\n%s%s",
			code, out.String(), errW.String())
	}

	// The database now holds `users`. A second project aims at it with a
	// schema file that holds no statement: nothing would be reset, but
	// the run would describe its query against the database's own table
	// and write that table into the committed catalog. Same refusal.
	dir2 := t.TempDir()
	writeFile(t, dir2, "db/schema.sql", "")
	writeFile(t, dir2, "queries/q.sql", "-- name: GetUser :one\nSELECT u.id, u.email FROM users AS u WHERE u.id = :id;\n")
	writeFile(t, dir2, "sqletch.yaml", `version: 1
dialect: postgres
server_version: "16"
database:
  dsn: `+dsn+`
schema:
  files: [db/schema.sql]
targets:
  - queries: [queries/*.sql]
    output:
      package: gen
      path: gen
cache:
  path: .sqletch/cache
`)
	configPath2 := filepath.Join(dir2, "sqletch.yaml")
	out.Reset()
	errW.Reset()
	code = cli.Generate(ctx, configPath2, false, cli.RunOptions{}, &out, &errW)
	if code != cli.ExitDiagnostics || !strings.Contains(errW.String(), string(diagnostics.CodeDestructiveReset)) {
		t.Fatalf("generate with an empty schema and no --allow-destructive: exit %d, want %d with %s\n%s%s",
			code, cli.ExitDiagnostics, diagnostics.CodeDestructiveReset, out.String(), errW.String())
	}
	if _, err := os.Stat(filepath.Join(dir2, ".sqletch", "cache", "catalog.json")); err == nil {
		t.Error("the database's schema was written to the committed catalog despite the refusal")
	}

	// With the flag the database is used as it is.
	out.Reset()
	errW.Reset()
	code = cli.Generate(ctx, configPath2, false, cli.RunOptions{AllowDestructive: true}, &out, &errW)
	if code != cli.ExitOK {
		t.Fatalf("generate with an empty schema and --allow-destructive: exit %d\n%s%s",
			code, out.String(), errW.String())
	}
}
