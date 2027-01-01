//go:build devdb

package cli

import (
	"context"
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/moznion/go-sqletch/internal/config"
	"github.com/moznion/go-sqletch/internal/devdb"
	"github.com/moznion/go-sqletch/internal/dialect/mysql"
	"github.com/moznion/go-sqletch/internal/dialect/postgres"
)

// The server dialects of TestReachableShapes_SQLite.

func TestReachableShapes_Postgres(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	t.Cleanup(cancel)
	// No SchemaSQL: nothing is reset; the tables live in a schema of
	// this process.
	conn, cleanup, err := devdb.Acquire(ctx, devdb.Config{DSN: os.Getenv("SQLETCH_TEST_DSN"), AllowDestructive: true})
	if err != nil {
		t.Fatalf("acquire PostgreSQL: %v", err)
	}
	t.Cleanup(cleanup)
	eng := pgLeakEngine{ctx: ctx, conn: conn}
	schema := fmt.Sprintf("reachable_%d", os.Getpid())
	rename := func(s string) string {
		return shapeSchemaRe.ReplaceAllString(s, fmt.Sprintf("${0}_p%d", os.Getpid()))
	}
	t.Cleanup(func() { _ = eng.exec(rename("DROP SCHEMA IF EXISTS "+schema+", sh_archive, sh_store CASCADE"), nil) })
	for _, s := range append([]string{
		"DROP SCHEMA IF EXISTS " + schema + " CASCADE",
		"CREATE SCHEMA " + schema,
		"SET search_path TO " + schema,
	}, shapeSchema("postgres")...) {
		if err := eng.exec(rename(s), nil); err != nil {
			t.Fatalf("%s: %v", s, err)
		}
	}
	l := &shapeLab{name: "postgres", drv: driverFor(config.Config{Dialect: "postgres"}), eng: eng,
		oracle: postgres.NewOracle(conn), rename: rename}
	if l.cat, err = l.oracle.Snapshot(ctx); err != nil {
		t.Fatal(err)
	}
	checkShapeCases(t, l)
}

func TestReachableShapes_MySQL(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	t.Cleanup(cancel)
	conn, cleanup, err := devdb.AcquireMySQL(ctx, devdb.Config{
		DSN:              os.Getenv("SQLETCH_TEST_MYSQL_DSN"),
		AllowDestructive: true,
		ServerVersion:    "8.4",
	})
	if err != nil {
		t.Fatalf("acquire MySQL: %v", err)
	}
	t.Cleanup(cleanup)
	eng := mysqlLeakEngine{conn: conn}
	rename := func(s string) string {
		return shapeTableRe.ReplaceAllString(s, fmt.Sprintf("${0}_p%d", os.Getpid()))
	}
	drop := func() {
		for _, s := range shapeSchema("mysql") {
			var name string
			if _, err := fmt.Sscanf(s, "CREATE TABLE %s", &name); err == nil {
				_ = eng.exec(rename("DROP TABLE IF EXISTS "+name), nil)
			}
		}
	}
	drop()
	t.Cleanup(drop)
	for _, s := range shapeSchema("mysql") {
		if err := eng.exec(rename(s), nil); err != nil {
			t.Fatalf("%s: %v", s, err)
		}
	}
	l := &shapeLab{name: "mysql", drv: driverFor(config.Config{Dialect: "mysql"}), eng: eng,
		oracle: mysql.NewOracle(conn), rename: rename}
	if l.cat, err = l.oracle.Snapshot(ctx); err != nil {
		t.Fatal(err)
	}
	checkShapeCases(t, l)
}
