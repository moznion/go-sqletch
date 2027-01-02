//go:build devdb

package mysql_test

import (
	"context"
	"os"
	"testing"
	"time"

	"github.com/moznion/go-sqletch/internal/devdb"
	"github.com/moznion/go-sqletch/internal/dialect"
	"github.com/moznion/go-sqletch/internal/dialect/mysql"
)

// That digits after a name and a dot are a name is a claim about the
// server: it finds the column only when it reads one.
func TestMySQLLexer_DigitNameMatchesServer(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	conn, cleanup, err := devdb.AcquireMySQL(ctx, devdb.Config{
		DSN: os.Getenv("SQLETCH_TEST_MYSQL_DSN"),
	})
	if err != nil {
		t.Fatalf("acquire MySQL: %v", err)
	}
	defer cleanup()
	for _, table := range []string{"o", "1d", "group"} {
		for _, column := range []string{"1limit", "1case", "1or", "1", "1e5", "0x1", "0b1", "1_0", "1$"} {
			ref := table + "." + column
			stmt, err := conn.Prepare("SELECT " + ref + " FROM (SELECT 1 AS `" + column + "`) AS `" + table + "`")
			if err != nil {
				t.Errorf("the server does not read %q as a column: %v", ref, err)
				continue
			}
			_ = stmt.Close()
			tok, err := mysql.Profile{}.NextToken([]byte(ref), len(table)+1)
			if err != nil || tok.Kind != dialect.KindIdent || tok.Text != column {
				t.Errorf("the profile reads %q after %q. (%v, %v), want the name", tok.Text, table, tok.Kind, err)
			}
		}
	}
}
