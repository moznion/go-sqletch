//go:build devdb

package e2e_test

import (
	"context"
	"os"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/moznion/go-sqletch/internal/ast"
	"github.com/moznion/go-sqletch/internal/devdb"
	"github.com/moznion/go-sqletch/internal/dialect/postgres"
	"github.com/moznion/go-sqletch/internal/nullability"
)

// acquireCastTotalityPG18 connects to a PostgreSQL 18 server: the one
// SQLETCH_TEST_PG18_DSN names, or a postgres:18-alpine container.
func acquireCastTotalityPG18(t *testing.T, schema string) (*pgx.Conn, context.Context) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	t.Cleanup(cancel)
	conn, cleanup, err := devdb.Acquire(ctx, devdb.Config{
		DSN:              os.Getenv("SQLETCH_TEST_PG18_DSN"),
		AllowDestructive: true,
		ServerVersion:    "18",
		SchemaSQL:        []string{schema},
	})
	if err != nil {
		t.Fatalf("acquire PostgreSQL 18: %v", err)
	}
	t.Cleanup(cleanup)
	return conn, ctx
}

// A cast function can return NULL for a non-null argument. PostgreSQL 18
// casts a JSON null to SQL NULL (earlier versions raise an error), and a
// user-defined cast may do so on every version. The typing of a string
// literal runs no cast function, and the casts between built-in scalar
// types other than json and jsonb return a value (design 05 §3a).
const castTotalitySchemaSQL = `
CREATE TYPE ct_mood AS ENUM ('a', 'b');
CREATE FUNCTION ct_int_to_mood(integer) RETURNS ct_mood LANGUAGE sql AS 'SELECT NULL::ct_mood';
CREATE CAST (integer AS ct_mood) WITH FUNCTION ct_int_to_mood(integer);
CREATE TABLE ct (id bigint PRIMARY KEY, v integer, m ct_mood);
`

func TestCastTotality_Postgres18(t *testing.T) {
	conn, ctx := acquireCastTotalityPG18(t, castTotalitySchemaSQL)
	oracle := postgres.NewOracle(conn)
	if _, err := conn.Exec(ctx, "INSERT INTO ct VALUES (1, NULL, NULL)"); err != nil {
		t.Fatalf("seed: %v", err)
	}
	cat, err := oracle.Snapshot(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, sql string
		null      bool // the column must come back NULL; else it must be judged non-null
		// refused: the engine returns a value, and the column must still
		// be judged nullable (the syntax cannot prove what it would take).
		refused bool
	}{
		{name: "json_null_to_int", sql: "SELECT 'null'::jsonb::int AS x", null: true},
		{name: "json_null_to_int_parenthesized", sql: "SELECT ('null'::jsonb)::int AS x", null: true},
		{name: "json_null_to_numeric", sql: "SELECT 'null'::jsonb::numeric AS x", null: true},
		{name: "coalesce_json_null", sql: "SELECT coalesce(t.v, 'null'::jsonb::int) AS x FROM ct AS t", null: true},
		{name: "user_cast_of_integer", sql: "SELECT 1::ct_mood AS x", null: true},
		{name: "user_cast_of_cast", sql: "SELECT '1'::int::ct_mood AS x", null: true},
		{name: "coalesce_user_cast", sql: "SELECT coalesce(t.m, 1::ct_mood) AS x FROM ct AS t", null: true},
		{name: "json_null_behind_text", sql: "SELECT 'null'::text::jsonb::int AS x", null: true},
		{name: "operator_to_int", sql: "SELECT (t.v = 1)::int AS x FROM ct AS t", null: true},
		{name: "negated_operator_to_int", sql: "SELECT (NOT (t.v = 1))::int AS x FROM ct AS t", null: true},
		{name: "or_with_operator_to_int", sql: "SELECT (t.v IS NOT NULL OR t.v = 1)::int AS x FROM ct AS t", null: true},
		{name: "strict_aggregate_to_int", sql: "SELECT sum(t.v)::int AS x FROM ct AS t", null: true},
		{name: "column_to_text", sql: "SELECT t.v::text AS x FROM ct AS t", null: true},
		{name: "null_test_through_user_cast", sql: "SELECT (t.v IS NULL)::int::ct_mood AS x FROM ct AS t", null: true},
		{name: "count_through_user_cast", sql: "SELECT count(*)::int::ct_mood AS x FROM ct AS t", null: true},

		{name: "string_literal_to_int", sql: "SELECT '5'::int AS x", null: false},
		{name: "string_literal_to_jsonb", sql: "SELECT 'null'::jsonb AS x", null: false},
		{name: "string_literal_to_enum", sql: "SELECT 'a'::ct_mood AS x", null: false},
		{name: "typed_literal", sql: "SELECT interval '1 day' AS x", null: false},
		{name: "integer_to_bigint", sql: "SELECT 0::bigint AS x", null: false},
		{name: "integer_to_text", sql: "SELECT 1::text AS x", null: false},
		{name: "boolean_to_int", sql: "SELECT TRUE::int AS x", null: false},
		{name: "coalesce_string_literal", sql: "SELECT coalesce(t.v, '0'::int) AS x FROM ct AS t", null: false},
		{name: "coalesce_integer", sql: "SELECT coalesce(t.v::bigint, 0::bigint) AS x FROM ct AS t", null: false},
		// Casts between built-in scalar types, from an argument that is
		// never NULL: the row of ct holds NULL in v and m.
		{name: "null_test_to_int", sql: "SELECT (t.v IS NULL)::int AS x FROM ct AS t", null: false},
		{name: "not_null_test_to_text", sql: "SELECT (NOT (t.v IS NOT NULL))::text AS x FROM ct AS t", null: false},
		{name: "boolean_test_to_int", sql: "SELECT ((t.v = 1) IS NOT TRUE)::int AS x FROM ct AS t", null: false},
		{name: "and_of_tests_to_int", sql: "SELECT (t.v IS NOT NULL AND EXISTS (SELECT 1 FROM ct AS u WHERE u.v = 1))::int AS x FROM ct AS t", null: false},
		{name: "exists_to_int", sql: "SELECT EXISTS (SELECT 1 FROM ct AS u WHERE u.v = 1)::int AS x", null: false},
		{name: "string_literal_chain", sql: "SELECT '5'::text::int AS x", null: false},
		{name: "integer_chain", sql: "SELECT 1::bigint::int::text AS x", null: false},
		{name: "date_chain", sql: "SELECT '2026-01-01'::date::timestamp::text AS x", null: false},
		{name: "coalesce_null_test", sql: "SELECT coalesce(t.v, (t.v IS NULL)::int) AS x FROM ct AS t", null: false},
		// A function call under a cast: count and now are never NULL only
		// while no user function takes the name, which the facade cannot
		// see, so the cast stays nullable.
		{name: "count_to_int", sql: "SELECT count(*)::int AS x FROM ct AS t WHERE t.id = 99", refused: true},
		{name: "count_of_nulls_chain", sql: "SELECT count(t.v)::text::int AS x FROM ct AS t", refused: true},
		{name: "now_to_date", sql: "SELECT now()::date AS x", refused: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			q := compile(t, "-- name: Q :many\n"+tc.sql+";\n")
			rs, err := ast.Renderings(postgres.Profile{}, q)
			if err != nil {
				t.Fatal(err)
			}
			desc, err := oracle.Describe(ctx, rs[0].SQL)
			if err != nil {
				t.Fatalf("describe: %v", err)
			}
			tree, err := postgres.Frontend{}.Parse(rs[0].SQL)
			if err != nil {
				t.Fatal(err)
			}
			verdict := nullability.Analyze(postgres.Profile{}, tree, rs[0], desc, cat, nil)

			var isNull bool
			if err := conn.QueryRow(ctx, "SELECT d.x IS NULL FROM ("+tc.sql+") AS d").Scan(&isNull); err != nil {
				t.Fatalf("execute: %v", err)
			}
			if isNull != tc.null {
				t.Fatalf("the engine returned NULL = %v, want %v; the case proves nothing", isNull, tc.null)
			}
			if isNull && !verdict[0] {
				t.Errorf("SOUNDNESS VIOLATION: x claimed non-nullable but execution returned NULL")
			}
			if !isNull && verdict[0] != tc.refused {
				t.Errorf("x is judged nullable = %v, want %v", verdict[0], tc.refused)
			}
		})
	}
}
