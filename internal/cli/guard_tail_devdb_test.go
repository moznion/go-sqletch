//go:build devdb

package cli

import (
	"context"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/moznion/go-sqletch/internal/devdb"
)

// The server dialects of TestGuardTail_Counterexample_SQLite.

func TestGuardTail_Counterexample_Postgres(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	t.Cleanup(cancel)
	// No SchemaSQL: nothing is reset; the tables live in a schema of
	// this process.
	conn, cleanup, err := devdb.Acquire(ctx, devdb.Config{DSN: os.Getenv("SQLETCH_TEST_DSN")})
	if err != nil {
		t.Fatalf("acquire PostgreSQL: %v", err)
	}
	t.Cleanup(cleanup)
	eng := pgLeakEngine{ctx: ctx, conn: conn}
	schema := fmt.Sprintf("guardtail_%d", os.Getpid())
	t.Cleanup(func() { _ = eng.exec("DROP SCHEMA IF EXISTS "+schema+" CASCADE", nil) })
	for _, s := range append([]string{
		"DROP SCHEMA IF EXISTS " + schema + " CASCADE",
		"CREATE SCHEMA " + schema,
		"SET search_path TO " + schema,
	}, guardTailSchema()...) {
		if err := eng.exec(s, nil); err != nil {
			t.Fatalf("%s: %v", s, err)
		}
	}
	same := func(s string) string { return s }
	checkGuardTailCases(t, "postgres", eng, same)
	checkJoinTailWords(t, "postgres", eng, same)
	checkJoinTailComma(t, "postgres", eng, same)
}

func TestGuardTail_Counterexample_MySQL(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	t.Cleanup(cancel)
	conn, cleanup, err := devdb.AcquireMySQL(ctx, devdb.Config{
		DSN:           os.Getenv("SQLETCH_TEST_MYSQL_DSN"),
		ServerVersion: "8.4",
	})
	if err != nil {
		t.Fatalf("acquire MySQL: %v", err)
	}
	t.Cleanup(cleanup)
	eng := mysqlLeakEngine{conn: conn}
	sfx := fmt.Sprintf("_p%d", os.Getpid())
	rename := strings.NewReplacer("gt_t", "gt_t"+sfx, "gt_u", "gt_u"+sfx, "gt_v", "gt_v"+sfx, "gt_e", "gt_e"+sfx).Replace
	drop := rename("DROP TABLE IF EXISTS gt_t, gt_u, gt_v, gt_e")
	t.Cleanup(func() { _ = eng.exec(drop, nil) })
	for _, s := range append([]string{drop}, guardTailSchema()...) {
		if err := eng.exec(rename(s), nil); err != nil {
			t.Fatalf("%s: %v", s, err)
		}
	}
	checkGuardTailCases(t, "mysql", eng, rename)
	checkJoinTailWords(t, "mysql", eng, rename)
	checkJoinTailComma(t, "mysql", eng, rename)
}
