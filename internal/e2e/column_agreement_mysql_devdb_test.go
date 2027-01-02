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
)

// MySQL computes the type of an expression from its operands, so two
// @choose blocks in one expression can have a type together that neither
// gives it alone. Annotations do not take part: the server reports the
// types.
func TestMySQLColumnAgreement(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	dsn, cleanup, err := devdb.AcquireMySQLDSN(ctx, devdb.Config{DSN: os.Getenv("SQLETCH_TEST_MYSQL_DSN"), AllowDestructive: true})
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()

	for _, tc := range []struct {
		name, item string
		accepted   bool
	}{
		{"two blocks together",
			"@choose(a) @case(d) i.d @case(n) i.n @end + @choose(b) @case(d) i.d @case(n) i.n @end", false},
		{"one block", "@choose(a) @case(d) i.d @case(n) i.n @end", false},
		// The server tells them apart, generated code does not.
		// NULL scans into every nullable field.
		{"a NULL string case", "@choose(a) @case(v) i.v @default NULL @end", true},
		{"a NULL number case", "@choose(a) @case(n) i.n @default NULL @end", true},
		{"types of one Go type", "@choose(a) @case(c) i.c @case(v) i.v @case(t) i.t @case(l) lower(i.v) @end", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			writeFile(t, dir, "schema.sql", "CREATE TABLE items (id BIGINT PRIMARY KEY, n BIGINT NOT NULL, d DOUBLE NOT NULL, c CHAR(8) NOT NULL, v VARCHAR(64) NOT NULL, t TEXT NOT NULL);")
			writeFile(t, dir, "queries/q.sql", "-- name: Q :many\nSELECT "+tc.item+" AS v FROM items AS i;\n")
			writeFile(t, dir, "sqletch.yaml", "version: 1\ndialect: mysql\nserver_version: \"8.4\"\ndatabase:\n  dsn: "+dsn+
				"\nschema:\n  files: [schema.sql]\ntargets:\n  - queries: [queries/*.sql]\n    output:\n      package: gen\n      path: gen\n")
			var out, errW bytes.Buffer
			code := cli.Generate(ctx, filepath.Join(dir, "sqletch.yaml"), false, cli.RunOptions{AllowDestructive: true}, &out, &errW)
			t.Log(errW.String())
			if tc.accepted {
				if code != cli.ExitOK {
					t.Fatalf("generate: exit %d, want it accepted", code)
				}
				gen, err := os.ReadFile(filepath.Join(dir, "gen", "q.sql.gen.go"))
				if err != nil {
					t.Fatal(err)
				}
				if strings.Contains(tc.item, "NULL") && !strings.Contains(string(gen), "optional.Option[") {
					t.Errorf("a NULL case needs a nullable field:\n%s", gen)
				}
				return
			}
			if code != cli.ExitDiagnostics || !strings.Contains(errW.String(), "SQLETCH210") {
				t.Errorf("generate: exit %d, want SQLETCH210", code)
			}
		})
	}
}
