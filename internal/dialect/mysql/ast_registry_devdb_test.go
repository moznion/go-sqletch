//go:build devdb

package mysql_test

import (
	"context"
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	gomysql "github.com/go-mysql-org/go-mysql/mysql"

	"github.com/moznion/go-sqletch/internal/devdb"
	"github.com/moznion/go-sqletch/internal/dialect/mysql"
)

// The registry calls a clause a gap of the native oracle because the
// server refuses what the oracle accepts. That is a claim about the
// server, so the server is asked.
func TestASTRegistry_ServerRefusesNativeGaps(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	conn, cleanup, err := devdb.AcquireMySQL(ctx, devdb.Config{
		DSN:              os.Getenv("SQLETCH_TEST_MYSQL_DSN"),
		AllowDestructive: true,
		SchemaSQL:        []string{mysql.NativeTestDDL},
	})
	if err != nil {
		t.Fatalf("acquire MySQL: %v", err)
	}
	defer cleanup()
	prepare := func(sql string) error {
		stmt, err := conn.Prepare(sql)
		if err != nil {
			return err
		}
		return stmt.Close()
	}

	if err := prepare("SELECT id FROM users"); err != nil {
		t.Fatalf("the plain statement must prepare, or every refusal below is meaningless: %v", err)
	}
	gaps := mysql.NativeGaps()
	if len(gaps) == 0 {
		t.Fatal("no gap is registered; delete this test with the last one")
	}
	for _, gap := range gaps {
		err := prepare(gap.SQL)
		myErr, ok := errors.AsType[*gomysql.MyError](err)
		if !ok || myErr.Code != gap.ServerErr {
			t.Errorf("%s: the server answers %q with %v, want error %d", gap.Field, gap.SQL, err, gap.ServerErr)
			continue
		}
		if near := "near '" + gap.ServerNear + "'"; gap.ServerNear != "" && !strings.Contains(myErr.Message, near) {
			t.Errorf("%s: the server answers %q with %v, want it to stop %s", gap.Field, gap.SQL, err, near)
		}
	}
}

// The calls that the native oracle accepts prepare on the server, and
// those that it refuses do not.
func TestNativeCallsMatchServer(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	conn, cleanup, err := devdb.AcquireMySQL(ctx, devdb.Config{
		DSN:              os.Getenv("SQLETCH_TEST_MYSQL_DSN"),
		AllowDestructive: true,
		SchemaSQL:        []string{mysql.NativeTestDDL},
	})
	if err != nil {
		t.Fatalf("acquire MySQL: %v", err)
	}
	defer cleanup()
	for sql, accepted := range mysql.NativeCalls() {
		stmt, err := conn.Prepare(sql)
		if err == nil {
			_ = stmt.Close()
		}
		if (err == nil) != accepted {
			t.Errorf("%s: the server answers %v, want accepted = %v", sql, err, accepted)
		}
	}
}
