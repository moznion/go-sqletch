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

// Which bytes separate tokens is a claim about the server: it prepares a
// statement with the byte between two tokens exactly when it skips it.
func TestMySQLLexer_SpaceMatchesServer(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	conn, cleanup, err := devdb.AcquireMySQL(ctx, devdb.Config{
		DSN: os.Getenv("SQLETCH_TEST_MYSQL_DSN"),
	})
	if err != nil {
		t.Fatalf("acquire MySQL: %v", err)
	}
	defer cleanup()
	for b := byte(0); b <= 0x7F; b++ {
		if b > ' ' && b < 0x7F {
			continue
		}
		sql := "SELECT 1," + string([]byte{b}) + "2"
		stmt, err := conn.Prepare(sql)
		if err == nil {
			_ = stmt.Close()
		}
		tok, lexErr := mysql.Profile{}.NextToken([]byte(sql), len("SELECT 1,"))
		if lexErr != nil {
			t.Fatalf("0x%02X: %v", b, lexErr)
		}
		if space := tok.Kind == dialect.KindWhitespace; space != (err == nil) {
			t.Errorf("0x%02X: white space to the profile: %v, accepted by the server: %v", b, space, err == nil)
		}
	}
}
