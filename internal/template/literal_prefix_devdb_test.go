//go:build devdb

package template_test

import (
	"context"
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/moznion/go-sqletch/internal/devdb"
	"github.com/moznion/go-sqletch/internal/dialect/mysql"
)

// The server and the parser each have a say: behind a dot (`t.x'41'`)
// only the parser reads a literal, and sqletch would then check another
// statement than the server runs.
func TestScan_LiteralPrefixAcrossAConstruct_MySQLServer(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	conn, cleanup, err := devdb.AcquireMySQL(ctx, devdb.Config{DSN: os.Getenv("SQLETCH_TEST_MYSQL_DSN")})
	if err != nil {
		t.Fatalf("acquire MySQL: %v", err)
	}
	defer cleanup()
	checkLiteralPrefixes(t, mysql.Profile{}, func(expr string) string {
		res, err := conn.Execute(engineQuery(expr))
		if err != nil {
			return "refused"
		}
		defer res.Close()
		v, err := res.GetString(0, 0)
		if err != nil {
			t.Fatal(err)
		}
		return fmt.Sprintf("server %q, parser %s", v, tidbReading(expr))
	})
}
