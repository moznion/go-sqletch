//go:build devdb

package devdb

import (
	"context"
	"os"
	"testing"
	"time"
)

// A configured MySQL dev database is reset before every schema
// application. The reset must take the views with it: one left behind
// makes the schema's own CREATE VIEW fail on the second run.
func TestAcquireMySQL_ResetDropsViews(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	dsn, cleanup, err := AcquireMySQLDSN(ctx, Config{
		DSN:              os.Getenv("SQLETCH_TEST_MYSQL_DSN"),
		AllowDestructive: true,
		ServerVersion:    "8.4",
	})
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()

	schema := []string{`CREATE TABLE reset_t (id BIGINT PRIMARY KEY);
CREATE VIEW reset_v AS SELECT id FROM reset_t;
CREATE VIEW reset_w AS SELECT id FROM reset_v;`}
	for run := 1; run <= 2; run++ {
		_, done, err := AcquireMySQL(ctx, Config{DSN: dsn, AllowDestructive: true, ServerVersion: "8.4", SchemaSQL: schema})
		if err != nil {
			t.Fatalf("run %d: %v", run, err)
		}
		done()
	}

	// A schema without the views leaves none behind.
	conn, done, err := AcquireMySQL(ctx, Config{DSN: dsn, AllowDestructive: true, ServerVersion: "8.4",
		SchemaSQL: []string{"CREATE TABLE reset_t (id BIGINT PRIMARY KEY);"}})
	if err != nil {
		t.Fatal(err)
	}
	defer done()
	res, err := conn.Execute("SELECT count(*) FROM information_schema.tables WHERE table_schema = DATABASE() AND table_type = 'VIEW'")
	if err != nil {
		t.Fatal(err)
	}
	defer res.Close()
	// A failed read must not pass as "no views".
	n, err := res.GetInt(0, 0)
	if err != nil {
		t.Fatal(err)
	}
	if n != 0 {
		t.Errorf("%d views survived the reset", n)
	}
}
