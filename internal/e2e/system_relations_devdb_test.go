//go:build devdb

package e2e_test

import (
	"context"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/moznion/go-sqletch/internal/devdb"
	"github.com/moznion/go-sqletch/internal/dialect/mysql"
	"github.com/moznion/go-sqletch/internal/dialect/postgres"
)

// The servers judge the lists of system relations: every relation they
// ship is one, and where a user can create a relation beside them, that
// relation is none. In the schemas that count as a whole, the server
// must let nobody create one.

func TestPostgresSystemRelations_MatchServer(t *testing.T) {
	for _, version := range []string{"16", "18"} {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
		defer cancel()
		dsn, cleanup, err := devdb.AcquireDSN(ctx, devdb.Config{AllowDestructive: true, ServerVersion: version})
		if err != nil {
			t.Fatal(err)
		}
		defer cleanup()
		conn, err := pgx.Connect(ctx, dsn)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = conn.Close(ctx) }()
		rows, err := conn.Query(ctx, `SELECT n.nspname, c.relname FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace
WHERE n.nspname IN ('pg_catalog', 'information_schema') AND c.relkind IN ('r', 'v', 'm', 'p', 'f')`)
		if err != nil {
			t.Fatal(err)
		}
		n := 0
		for rows.Next() {
			var schema, name string
			if err := rows.Scan(&schema, &name); err != nil {
				t.Fatal(err)
			}
			n++
			if !(postgres.Profile{}).SystemRelation(schema, name) || schema == "pg_catalog" && !(postgres.Profile{}).SystemRelation("", name) {
				t.Errorf("PostgreSQL %s: %s.%s is not on the list", version, schema, name)
			}
		}
		if rows.Err() != nil || n < 150 {
			t.Fatalf("PostgreSQL %s: %d relations, %v", version, n, rows.Err())
		}
		if _, err := conn.Exec(ctx, "CREATE VIEW pg_catalog.a_users_view AS SELECT 1 AS id"); err == nil {
			t.Errorf("PostgreSQL %s creates a user's view in pg_catalog", version)
		}
		if _, err := conn.Exec(ctx, "CREATE VIEW information_schema.a_users_view AS SELECT 1 AS id"); err != nil {
			t.Errorf("PostgreSQL %s: %v; information_schema needs no list", version, err)
		}
		if (postgres.Profile{}).SystemRelation("information_schema", "a_users_view") {
			t.Error("a user's view counts as a system relation")
		}
	}
}

func TestMySQLSystemRelations_MatchServer(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Minute)
	defer cancel()
	conn := rootMySQL(t, ctx)
	res, err := conn.Execute(`SELECT table_schema, table_name FROM information_schema.tables
WHERE table_schema IN ('information_schema', 'performance_schema', 'mysql', 'sys')`)
	if err != nil {
		t.Fatal(err)
	}
	if res.RowNumber() < 200 {
		t.Fatalf("%d relations", res.RowNumber())
	}
	for i := range res.Values {
		schema, _ := res.GetString(i, 0)
		name, _ := res.GetString(i, 1)
		if !(mysql.Profile{}).SystemRelation(schema, name) {
			t.Errorf("%s.%s is not on the list", schema, name)
		}
	}
	res.Close()
	for _, s := range []string{
		"CREATE VIEW information_schema.a_users_view AS SELECT 1 AS id",
		"CREATE VIEW performance_schema.a_users_view AS SELECT 1 AS id",
		"CREATE DATABASE Information_Schema",
		"CREATE DATABASE PERFORMANCE_SCHEMA",
	} {
		if _, err := conn.Execute(s); err == nil {
			t.Errorf("the server accepts %s", s)
		}
	}
	for _, schema := range []string{"mysql", "sys"} {
		if _, err := conn.Execute("CREATE VIEW " + schema + ".a_users_view AS SELECT 1 AS id"); err != nil {
			t.Errorf("%s needs no list: %v", schema, err)
		}
		if (mysql.Profile{}).SystemRelation(schema, "a_users_view") {
			t.Error("a user's view counts as a system relation")
		}
	}
}
