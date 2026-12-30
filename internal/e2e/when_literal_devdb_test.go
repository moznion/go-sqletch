//go:build devdb

package e2e_test

// @when literal agreement against the server oracles: a parameter that
// is compared in @when and also binds in SQL takes the SQL type's Go
// type, so a literal of another kind (or an integer the Go type cannot
// hold) is SQLETCH211. PostgreSQL infers the parameter type, MySQL
// reads it from the `-- @param` annotation; the rule is the same. The
// accepted pairs are proven by building the generated package.

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/moznion/go-sqletch/internal/cli"
	"github.com/moznion/go-sqletch/internal/devdb"
)

type whenLiteralCase struct {
	col, literal string
	reject       bool
}

func TestWhenLiteralAgreementPostgres(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()
	dsn, cleanup, err := devdb.AcquireDSN(ctx, devdb.Config{
		DSN:              os.Getenv("SQLETCH_TEST_DSN"),
		AllowDestructive: true,
		ServerVersion:    "16",
	})
	if err != nil {
		t.Fatalf("acquire: %v", err)
	}
	defer cleanup()
	runWhenLiteralSuite(t, ctx, "postgres", "16", dsn,
		"CREATE TYPE mood AS ENUM ('happy', 'sad');\n"+
			"CREATE TABLE items (id bigint PRIMARY KEY, small smallint NOT NULL, name text NOT NULL, uid uuid NOT NULL, "+
			"active boolean NOT NULL, price numeric NOT NULL, ratio real NOT NULL, seen timestamptz NOT NULL, feel mood NOT NULL);\n",
		func(string) string { return "" },
		[]whenLiteralCase{
			{"id", "1", false},
			{"id", "9223372036854775807", false},
			{"small", "32767", false},
			{"name", "'a'", false},
			// uuid maps to a Go string: a string literal compiles.
			{"uid", "'6ba7b810-9dad-11d1-80b4-00c04fd430c8'", false},
			{"active", "true", false},
			{"price", "1", false},
			{"ratio", "1", false},
			{"id", "'a'", true},
			{"id", "true", true},
			{"name", "1", true},
			{"small", "32768", true},
			{"active", "1", true},
			{"uid", "1", true},
			{"seen", "'2026-01-01'", true},
			{"feel", "'happy'", true},
		})
}

func TestWhenLiteralAgreementMySQL(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()
	dsn, cleanup, err := devdb.AcquireMySQLDSN(ctx, devdb.Config{
		DSN:              os.Getenv("SQLETCH_TEST_MYSQL_DSN"),
		AllowDestructive: true,
		ServerVersion:    "8.4",
	})
	if err != nil {
		t.Fatalf("acquire: %v", err)
	}
	defer cleanup()
	types := map[string]string{"id": "bigint", "small": "tinyint", "name": "varchar(64)", "active": "boolean", "seen": "datetime"}
	runWhenLiteralSuite(t, ctx, "mysql", "8.4", dsn,
		"CREATE TABLE items (id BIGINT PRIMARY KEY, small TINYINT NOT NULL, name VARCHAR(64) NOT NULL, "+
			"active BOOLEAN NOT NULL, seen DATETIME NOT NULL);\n",
		func(col string) string { return "-- @param m: " + types[col] + "\n" },
		[]whenLiteralCase{
			{"id", "1", false},
			{"small", "127", false},
			{"name", "'a'", false},
			// MySQL BOOLEAN is TINYINT(1): an int8 in Go.
			{"active", "1", false},
			{"active", "true", true},
			{"small", "128", true},
			{"id", "'a'", true},
			{"name", "1", true},
			{"seen", "'2026-01-01'", true},
		})
}

func runWhenLiteralSuite(t *testing.T, ctx context.Context, dialectName, version, dsn, schema string,
	annotation func(col string) string, cases []whenLiteralCase) {

	dir := t.TempDir()
	writeFile(t, dir, "db/schema.sql", schema)
	writeFile(t, dir, "sqletch.yaml", `version: 1
dialect: `+dialectName+`
server_version: "`+version+`"
database:
  dsn: `+dsn+`
schema:
  files: [db/schema.sql]
targets:
  - queries: [queries/*.sql]
    output:
      package: gen
      path: gen
`)
	configPath := filepath.Join(dir, "sqletch.yaml")
	query := func(name string, c whenLiteralCase) string {
		return fmt.Sprintf("-- name: %s :many\n%sSELECT i.id FROM items AS i\nWHERE i.%s = :m\n"+
			"@when(m = %s)\n  AND i.id > 0\n@end\nORDER BY i.id\nLIMIT 10;\n\n", name, annotation(c.col), c.col, c.literal)
	}

	var accepted strings.Builder
	n := 0
	for _, c := range cases {
		if !c.reject {
			accepted.WriteString(query(fmt.Sprintf("Ok%d", n), c))
			n++
		}
	}
	writeFile(t, dir, "queries/q.sql", accepted.String())
	var out, errW bytes.Buffer
	if code := cli.Generate(ctx, configPath, false, cli.RunOptions{AllowDestructive: true}, &out, &errW); code != cli.ExitOK {
		t.Fatalf("generate of the accepted pairs: exit %d\n%s%s", code, out.String(), errW.String())
	}
	buildWhenLiteralModule(t, ctx, dir)

	for _, c := range cases {
		if !c.reject {
			continue
		}
		t.Run(c.col+" vs "+c.literal, func(t *testing.T) {
			writeFile(t, dir, "queries/q.sql", query("Bad", c))
			var out, errW bytes.Buffer
			code := cli.Check(ctx, configPath, false, false, cli.RunOptions{AllowDestructive: true}, &out, &errW)
			if code != cli.ExitDiagnostics || !strings.Contains(out.String()+errW.String(), "SQLETCH211") {
				t.Fatalf("want SQLETCH211, got exit %d\n%s%s", code, out.String(), errW.String())
			}
		})
	}
}

// buildWhenLiteralModule builds dir/gen in a module carrying this
// repository's complete require graph, so nothing is resolved.
func buildWhenLiteralModule(t *testing.T, ctx context.Context, dir string) {
	t.Helper()
	repoRoot, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}
	parentMod, err := os.ReadFile(filepath.Join(repoRoot, "go.mod"))
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, dir, "go.mod", regexp.MustCompile(`(?m)^module .*$`).ReplaceAllString(string(parentMod), "module sqletchgen")+
		"\nrequire github.com/moznion/go-sqletch v0.0.0\n"+
		"replace github.com/moznion/go-sqletch => "+repoRoot+"\n")
	parentSum, err := os.ReadFile(filepath.Join(repoRoot, "go.sum"))
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, dir, "go.sum", string(parentSum))
	cmd := exec.CommandContext(ctx, "go", "build", "./gen/...")
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GOFLAGS=-mod=readonly", "GOPROXY=off")
	if b, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("generated package failed to build: %v\n%s", err, b)
	}
}
