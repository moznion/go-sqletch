//go:build devdb

package e2e_test

import (
	"context"
	"os"
	"testing"
	"time"

	"github.com/moznion/go-sqletch/internal/devdb"
	"github.com/moznion/go-sqletch/internal/dialect/postgres"
)

// A user can define a cast wherever pg_cast holds no row for the pair of
// types, between two built-in types included (that needs the ownership
// of a built-in type: the dev database's user is a superuser), and a
// quoted identifier can name a user type like a SQL spelling of a
// built-in one ("bigint" is not pg_catalog.int8). Each cast function
// here returns NULL.
const userCastSchemaSQL = `
CREATE TYPE "bigint" AS ENUM ('a');
CREATE FUNCTION uc_int_to_quoted(integer) RETURNS "bigint" LANGUAGE sql AS 'SELECT NULL::"bigint"';
CREATE CAST (integer AS "bigint") WITH FUNCTION uc_int_to_quoted(integer);
CREATE FUNCTION uc_quoted_to_text("bigint") RETURNS text LANGUAGE sql AS 'SELECT NULL::text';
CREATE CAST ("bigint" AS text) WITH FUNCTION uc_quoted_to_text("bigint");
CREATE FUNCTION uc_int_to_date(integer) RETURNS date LANGUAGE sql AS 'SELECT NULL::date';
CREATE CAST (integer AS date) WITH FUNCTION uc_int_to_date(integer);
CREATE FUNCTION uc_text_to_int(text) RETURNS integer LANGUAGE sql AS 'SELECT NULL::integer';
CREATE CAST (text AS integer) WITH FUNCTION uc_text_to_int(text);
CREATE FUNCTION uc_int_to_text(integer) RETURNS text LANGUAGE sql AS 'SELECT NULL::text';
CREATE CAST (integer AS text) WITH FUNCTION uc_int_to_text(integer);
CREATE TABLE uc (id bigint PRIMARY KEY, v integer);
`

func TestCastTotality_UserCasts(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	conn, cleanup, err := devdb.Acquire(ctx, devdb.Config{
		DSN:              os.Getenv("SQLETCH_TEST_DSN"),
		AllowDestructive: true,
		ServerVersion:    "16",
		SchemaSQL:        []string{userCastSchemaSQL},
	})
	if err != nil {
		t.Fatalf("acquire: %v", err)
	}
	defer cleanup()
	// A cast between built-in types lives outside the schema the next
	// reset drops.
	defer func() {
		for _, c := range []string{"integer AS date", "text AS integer", "integer AS text"} {
			if _, err := conn.Exec(context.Background(), "DROP CAST IF EXISTS ("+c+")"); err != nil {
				t.Errorf("drop cast (%s): %v", c, err)
			}
		}
	}()
	oracle := postgres.NewOracle(conn)
	if _, err := conn.Exec(ctx, "INSERT INTO uc VALUES (1, NULL)"); err != nil {
		t.Fatalf("seed: %v", err)
	}
	cat, err := oracle.Snapshot(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, sql string
		null      bool
	}{
		{name: "quoted_name_of_a_sql_spelling", sql: `SELECT 1::"bigint" AS x`, null: true},
		{name: "quoted_name_as_source", sql: `SELECT 'a'::"bigint"::text AS x`, null: true},
		{name: "user_cast_between_builtin_types", sql: "SELECT 1::date AS x", null: true},
		{name: "user_cast_replacing_io_conversion", sql: "SELECT '5'::text::int AS x", null: true},
		{name: "user_cast_replacing_io_conversion_to_text", sql: "SELECT 1::text AS x", null: true},
		{name: "user_cast_after_builtin_cast", sql: "SELECT TRUE::int::text AS x", null: true},
		{name: "user_cast_of_null_test", sql: "SELECT (t.v IS NULL)::int::date AS x FROM uc AS t", null: true},
		{name: "coalesce_user_cast", sql: "SELECT coalesce(t.v, '5'::text::int) AS x FROM uc AS t", null: true},

		// The casts pg_cast already holds stay total: no user cast can
		// take their place.
		{name: "string_literal_to_quoted_name", sql: `SELECT 'a'::"bigint" AS x`},
		{name: "integer_to_bigint", sql: "SELECT 1::bigint AS x"},
		{name: "boolean_to_int", sql: "SELECT (t.v IS NULL)::int AS x FROM uc AS t"},
		{name: "boolean_to_text", sql: "SELECT (t.v IS NULL)::text AS x FROM uc AS t"},
		{name: "text_to_varchar", sql: "SELECT 'x'::text::varchar(3) AS x"},
		{name: "date_to_timestamp", sql: "SELECT '2026-01-01'::date::timestamp AS x"},
		{name: "integer_to_integer", sql: "SELECT 1::int4 AS x"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			judgeCast(ctx, t, conn, oracle, cat, tc.sql, tc.null, false)
		})
	}
}
