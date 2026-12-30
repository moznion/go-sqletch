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
		name, sql     string
		null, refused bool
	}{
		{name: "quoted_name_of_a_sql_spelling", sql: `SELECT 1::"bigint" AS x`, null: true},
		{name: "quoted_name_as_source", sql: `SELECT 'a'::"bigint"::text AS x`, null: true},
		{name: "user_cast_between_builtin_types", sql: "SELECT 1::date AS x", null: true},
		{name: "user_cast_replacing_io_conversion", sql: "SELECT '5'::text::int AS x", null: true},
		{name: "user_cast_replacing_io_conversion_to_text", sql: "SELECT 1::text AS x", null: true},
		{name: "user_cast_after_builtin_cast", sql: "SELECT TRUE::int::text AS x", null: true},
		{name: "user_cast_of_null_test", sql: "SELECT (t.v IS NULL)::int::date AS x FROM uc AS t", null: true},
		{name: "coalesce_user_cast", sql: "SELECT coalesce(t.v, '5'::text::int) AS x FROM uc AS t", null: true},

		// The engine reads the literal; the name says nothing of the type.
		{name: "string_literal_to_quoted_name", sql: `SELECT 'a'::"bigint" AS x`, refused: true},

		// The casts pg_cast already holds stay total: no user cast can
		// take their place.
		{name: "integer_to_bigint", sql: "SELECT 1::bigint AS x"},
		{name: "boolean_to_int", sql: "SELECT (t.v IS NULL)::int AS x FROM uc AS t"},
		{name: "boolean_to_text", sql: "SELECT (t.v IS NULL)::pg_catalog.text AS x FROM uc AS t"},
		{name: "text_to_varchar", sql: "SELECT 'x'::pg_catalog.text::varchar(3) AS x"},
		{name: "date_to_timestamp", sql: "SELECT '2026-01-01'::pg_catalog.date::timestamp AS x"},
		{name: "integer_to_integer", sql: "SELECT 1::int AS x"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			judgeCast(ctx, t, conn, oracle, cat, tc.sql, tc.null, tc.refused)
		})
	}
}

// What a bare type name denotes is the session's decision: search_path
// can put a schema before pg_catalog (and pg_temp always comes first), so
// date and int8 here are user types with NULL-returning casts. A string
// literal is not safe for every type either: myvc is a base type whose
// length coercion returns NULL, and mydom a domain over myvc(5).
const shadowedTypeSchemaSQL = `
SET search_path = public, pg_catalog;
CREATE TYPE date AS ENUM ('a');
CREATE TYPE int8 AS ENUM ('a');
CREATE FUNCTION sh_ts_to_date(timestamp) RETURNS public.date LANGUAGE sql AS 'SELECT NULL::public.date';
CREATE CAST (timestamp AS public.date) WITH FUNCTION sh_ts_to_date(timestamp);
CREATE FUNCTION sh_int_to_int8(integer) RETURNS public.int8 LANGUAGE sql AS 'SELECT NULL::public.int8';
CREATE CAST (integer AS public.int8) WITH FUNCTION sh_int_to_int8(integer);
CREATE TYPE myvc;
CREATE FUNCTION myvc_in(cstring, oid, integer) RETURNS myvc LANGUAGE internal STRICT IMMUTABLE AS 'varcharin';
CREATE FUNCTION myvc_out(myvc) RETURNS cstring LANGUAGE internal STRICT IMMUTABLE AS 'varcharout';
CREATE FUNCTION myvc_typmod_in(cstring[]) RETURNS integer LANGUAGE internal STRICT IMMUTABLE AS 'varchartypmodin';
CREATE TYPE myvc (INPUT = myvc_in, OUTPUT = myvc_out, TYPMOD_IN = myvc_typmod_in, LIKE = pg_catalog.varchar);
CREATE FUNCTION myvc_len(myvc, integer, boolean) RETURNS myvc LANGUAGE sql AS 'SELECT NULL::myvc';
CREATE CAST (myvc AS myvc) WITH FUNCTION myvc_len(myvc, integer, boolean) AS IMPLICIT;
CREATE DOMAIN mydom AS myvc(5);
CREATE TABLE sh (id bigint PRIMARY KEY, v integer);
`

func TestCastTotality_ShadowedTypeNames(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	conn, cleanup, err := devdb.Acquire(ctx, devdb.Config{
		DSN:              os.Getenv("SQLETCH_TEST_DSN"),
		AllowDestructive: true,
		ServerVersion:    "16",
		SchemaSQL:        []string{shadowedTypeSchemaSQL},
	})
	if err != nil {
		t.Fatalf("acquire: %v", err)
	}
	defer cleanup()
	oracle := postgres.NewOracle(conn)
	if _, err := conn.Exec(ctx, "SET search_path = public, pg_catalog"); err != nil {
		t.Fatal(err)
	}
	if _, err := conn.Exec(ctx, "INSERT INTO sh VALUES (1, NULL)"); err != nil {
		t.Fatalf("seed: %v", err)
	}
	cat, err := oracle.Snapshot(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, sql     string
		null, refused bool
	}{
		{name: "timestamp_to_date", sql: "SELECT '2026-01-01'::timestamp::date AS x", null: true},
		{name: "int_to_int8", sql: "SELECT 1::int8 AS x", null: true},
		{name: "coalesce_int8", sql: "SELECT coalesce(t.v::int8, 0::int8) AS x FROM sh AS t", null: true},
		{name: "null_test_chain", sql: "SELECT (t.v IS NULL)::int::int8 AS x FROM sh AS t", null: true},
		{name: "literal_length_coercion", sql: "SELECT 'abc'::myvc(2) AS x", null: true},
		{name: "literal_domain", sql: "SELECT 'abc'::mydom AS x", null: true},
		{name: "coalesce_literal_domain", sql: "SELECT coalesce(t.v::text::mydom, 'abc'::mydom) AS x FROM sh AS t", null: true},

		// The engine returns a value, and nothing in the syntax says
		// which type the name is.
		{name: "literal_to_shadowing_type", sql: "SELECT 'a'::date AS x", refused: true},
		{name: "literal_to_bare_text", sql: "SELECT 'x'::text AS x", refused: true},
		{name: "literal_to_user_type", sql: "SELECT 'abc'::myvc AS x", refused: true},

		// pg_catalog-qualified, by the grammar or by the author.
		{name: "qualified_int8", sql: "SELECT 1::pg_catalog.int8 AS x"},
		{name: "sql_spelling", sql: "SELECT 1::bigint AS x"},
		{name: "qualified_date", sql: "SELECT '2026-01-01'::timestamp::pg_catalog.date AS x"},
		{name: "literal_to_qualified_text", sql: "SELECT 'x'::pg_catalog.text AS x"},
		{name: "literal_to_varchar_with_length", sql: "SELECT 'abc'::varchar(2) AS x"},
		{name: "coalesce_qualified", sql: "SELECT coalesce(t.v::pg_catalog.int8, 0::pg_catalog.int8) AS x FROM sh AS t"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			judgeCast(ctx, t, conn, oracle, cat, tc.sql, tc.null, tc.refused)
		})
	}
}
