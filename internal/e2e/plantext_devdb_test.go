//go:build devdb

package e2e_test

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/moznion/go-sqletch/internal/devdb"
	"github.com/moznion/go-sqletch/internal/dialect/postgres"
)

// `explain --analyze` plans a rendering and never runs it. PostgreSQL's
// simple query protocol, which GENERIC_PLAN needs, runs every statement
// of its text, and the EXPLAIN in front covers the first one only.
func TestPostgresPlanText_RunsNothing(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	conn, cleanup, err := devdb.Acquire(ctx, devdb.Config{
		DSN:              os.Getenv("SQLETCH_TEST_DSN"),
		AllowDestructive: true,
		ServerVersion:    "16",
		SchemaSQL:        []string{"CREATE TABLE u (id bigint PRIMARY KEY, name text)"},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	o := postgres.NewOracle(conn)

	for _, sql := range []string{
		"SELECT id FROM u ORDER BY id; CREATE TABLE planted ()",
		"SELECT id FROM u; INSERT INTO u VALUES (1, 'x')",
		"SELECT id FROM u WHERE name = $1; DROP TABLE u",
		"SELECT 1;; SELECT set_config('application_name', 'planted', false)",
	} {
		if plan, err := o.PlanText(ctx, sql); err == nil {
			t.Errorf("%s: planned without an error:\n%s", sql, plan)
		}
	}
	var planted, kept bool
	var rows int
	if err := conn.QueryRow(ctx, "SELECT to_regclass('public.planted') IS NOT NULL OR current_setting('application_name') = 'planted', to_regclass('public.u') IS NOT NULL").Scan(&planted, &kept); err != nil {
		t.Fatal(err)
	}
	if planted || !kept {
		t.Fatal("a statement behind the planned one was executed")
	}
	if err := conn.QueryRow(ctx, "SELECT count(*) FROM u").Scan(&rows); err != nil {
		t.Fatal(err)
	}
	if rows != 0 {
		t.Errorf("u holds %d rows, want 0", rows)
	}

	// One statement is planned, whatever follows it that is none.
	for _, sql := range []string{
		"SELECT id FROM u WHERE name = $1",
		"SELECT id FROM u; -- done; really",
		"SELECT ';' AS semicolon FROM u;",
		"DELETE FROM u WHERE id = $1",
	} {
		plan, err := o.PlanText(ctx, sql)
		if err != nil {
			t.Errorf("%s: %v", sql, err)
		} else if !strings.Contains(plan, " on u") {
			t.Errorf("%s: no plan for u:\n%s", sql, plan)
		}
	}
}
