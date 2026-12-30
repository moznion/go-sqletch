package postgres

import "testing"

// A string literal is read by the type's input function, which returns
// a value for every string it accepts. Any other cast runs a cast
// function, and a cast function can return NULL for a non-null argument
// (PostgreSQL 18: 'null'::jsonb::int; any version: CREATE CAST ... WITH
// FUNCTION, between built-in types too wherever pg_cast has no row).
// Such a cast is total only from a total argument whose type the syntax
// fixes to a scalar type of castScalarTypes, toward the same type or one
// pg_cast holds a built-in row for (builtinCasts). A type counts only as
// pg_catalog.<name>, which is what the parser writes for the SQL
// spellings; a string literal is trusted for such a target only. The engine side is
// TestCastTotality_Postgres18, TestCastTotality_UserCasts and
// TestBuiltinCastTableMatchesServer in internal/e2e.
func TestTargetItems_TotalCasts(t *testing.T) {
	for _, tc := range []struct {
		item string
		want bool
	}{
		{"'x'", true},
		{"1", true},
		{"NULL", false},

		// the typing of a string literal: a pg_catalog scalar type only
		{"'5'::int", true},
		{"CAST('5' AS int)", true},
		{"('5')::int", true},
		{"'x'::pg_catalog.text", true},
		{"E'x'::pg_catalog.text", true},
		{"'abc'::varchar(2)", true},
		{"'abc'::char(2)", true},
		{"'abc'::character varying", true},
		{"interval '1 day'", true},
		{"interval '1 day' day to hour", true},
		{"timestamp '2026-01-01 00:00:00'", true},
		{"timestamp with time zone '2026-01-01 00:00:00+00'", true},
		{"'2026-01-01'::pg_catalog.date", true},
		{"'true'::boolean", true},
		{"'1.5'::numeric(5, 2)", true},
		{"'a'::pg_catalog.bytea", true},
		{"NULL::int", false},
		// a user type: its length coercion is a user-defined cast, and a
		// domain applies the one of its base type
		{"'a'::mood", false},
		{"'a'::s.mood", false},
		{"'abc'::myvc(2)", false},
		{"'abc'::mydom", false},
		{"'a'::public.text", false},
		// not one of the scalar types
		{"'{1}'::int[]", false},
		{"'{1}'::pg_catalog.int4[]", false},
		{"'{}'::pg_catalog.jsonb", false},
		{"'1'::pg_catalog.oid", false},
		{"'x'::pg_catalog.name", false},

		// a one-part name is the session's to resolve (search_path,
		// pg_temp): unknown as a target and as a source
		{"'x'::text", false},
		{"E'x'::text", false},
		{"date '2026-01-01'", false},
		{"'2026-01-01'::date", false},
		{"'1'::int4", false},
		{"'1'::bool", false},
		{"'a'::uuid", false},
		{"'2026-01-01 00:00:00+00'::timestamptz", false},
		{"1::int8", false},
		{"1::int4", false},
		{"1::float8", false},
		{"TRUE::int4", false},
		{"1::\"int8\"", false},
		{"'2026-01-01'::date::timestamp", false},
		{"'2026-01-01'::timestamp::date", false},
		{"'x'::text::varchar(3)", false},
		{"'x'::varchar(3)::text", false},
		{"'x'::text::text", false},
		{"(t.c IS NOT TRUE)::text", false},
		{"coalesce(t.c, 0::int8)", false},
		{"coalesce(t.c, '0'::int8)", false},

		// a typed constant: built-in targets only
		{"1::bigint", true},
		{"1::pg_catalog.int8", true},
		{"1::pg_catalog.int4", true}, // the same type: the engine applies nothing
		{"1::int", true},
		{"1::boolean", true},
		{"3000000000::boolean", false}, // int8 has no cast to bool
		{"1::pg_catalog.\"int8\"", true},
		{"1.5::numeric(5, 2)", true},
		{"TRUE::int", true},
		{"B'1'::int", true},
		{"1::numeric", true},
		{"3000000000::int", true}, // int8 to int4
		{"3000000000::bigint", true},
		{"3000000000::bit(8)", true}, // int8 has a cast to bit, numeric has none
		{"1.5::bit(8)", false},
		{"99999999999999999999::bit(8)", false}, // too large for int8: numeric
		{"1e3::int", true},
		{"1::mood", false},
		{"1::s.int8", false},
		{"1.5::mood", false},
		{"TRUE::mood", false},
		{"B'1'::mood", false},

		// a chain of built-in scalar types, judged link by link
		{"1::bigint::int", true},
		{"CAST(CAST(1 AS bigint) AS int)", true},
		{"1::bigint::int::numeric(5, 2)", true},
		{"'x'::pg_catalog.text::varchar(3)", true},
		{"'x'::varchar(3)::pg_catalog.text::char", true},
		{"'2026-01-01'::pg_catalog.date::timestamp", true},
		{"'2026-01-01'::timestamp::pg_catalog.date::timestamp with time zone", true},
		{"'1'::boolean::int::boolean", true},
		{"'x'::pg_catalog.text::pg_catalog.text", true},
		{"'a'::pg_catalog.bytea::pg_catalog.bytea", true},
		{"'5'::text::int[]", false},
		{"1::int[]", false},

		// no built-in row in pg_cast for the pair: the engine converts
		// through the I/O functions or refuses, and CREATE CAST can put a
		// function there
		{"1::text", false},
		{"1::varchar(3)", false},
		{"'5'::text::int", false},
		{"CAST(CAST('5' AS text) AS int)", false},
		{"1::bigint::int::text", false},
		{"'2026-01-01'::date::timestamp::text", false},
		{"'2026-01-01'::date::text", false},
		{"'x'::text::date", false},
		{"1::date", false},
		{"1::uuid", false},
		{"TRUE::bigint", false},
		{"1.5::text", false},
		{"'x'::text::bytea", false},
		{"'x'::bytea::text", false},
		{"1::text::varchar(3)", false},

		// a built-in cast function that returns NULL (an infinite
		// timestamp has no time of day)
		{"'infinity'::timestamp::time", false},
		{"'infinity'::timestamptz::time", false},
		{"'infinity'::timestamptz::timetz", false},
		{"'infinity'::date::timestamp::time(0)", false},
		{"'infinity'::timestamp with time zone::time", false},
		{"'infinity'::timestamp with time zone::time with time zone", false},
		{"'infinity'::timestamp::pg_catalog.date", true},
		{"'12:00'::time with time zone::time", true},

		// a quoted identifier that spells a SQL type name is a user type
		{"1::\"bigint\"", false},
		{"1::\"integer\"", false},
		{"TRUE::\"int\"", false},
		{"1::\"decimal\"", false},
		{"1::\"double precision\"", false},
		{"1::\"boolean\"", false},
		{"'a'::\"bigint\"", false},
		{"'a'::\"bigint\"::text", false},
		{"'1'::\"integer\"::bigint", false},
		{"'1'::\"int\"::\"bigint\"", false},
		{"'x'::\"character varying\"::text", false},
		{"'x'::\"char\"::text", false}, // pg_catalog."char", not one of the scalar types
		{"1::pg_catalog.\"bigint\"", false},
		{"1::\"INT8\"", false},
		{"1::pg_catalog.\"INT8\"", false},
		{"1::\"pg_catalog.int8\"", false},
		{"1::public.int8", false},
		{"1::pg_catalog.public.int8", false},
		{"1::oid", false},
		{"1::regclass", false},
		{"'null'::jsonb::int", false},
		{"('null'::jsonb)::int", false},
		{"'null'::json::text", false},
		{"'null'::pg_catalog.jsonb::int", false},
		{"'null'::text::jsonb::int", false},
		{"'null'::jsonb::text::int", false},
		{"'a'::mood::text", false},
		{"'a'::s.text::int", false},
		{"1::bigint::mood", false},
		{"'{1}'::int[]::text", false},
		{"'x'::pg_catalog.unknown::int", false},
		{"NULL::int::text", false},

		// booleans that no user operator can define
		{"(t.c IS NULL)::int", true},
		{"(t.c IS NOT TRUE)::pg_catalog.text", true},
		{"EXISTS (SELECT 1)::int", true},
		{"(NOT (t.c IS NULL))::int", true},
		{"(t.c IS NULL AND EXISTS (SELECT 1))::int", true},
		{"(t.c IS NULL OR TRUE)::int", true},
		{"(t.c IS NULL)::int::text", false},
		{"(t.c IS NULL)::pg_catalog.text::varchar(5)", true},
		{"(t.c IS NULL)::int::bigint", true},
		{"(t.c IS NULL)::bigint", false}, // bool has a cast to int4 only
		{"(t.c IS NULL)::mood", false},
		{"(t.c = 1)::int", false},
		{"(t.c IS NULL OR t.c = 1)::int", false},
		{"(NOT t.b)::int", false},
		{"(NOT 'true')::int", false},
		{"(t.c IS NULL AND NULL)::int", false},
		{"(SELECT true)::int", false},
		{"(1 IN (SELECT 1))::int", false},

		// no function call, the analyzer's never-NULL builtins included: a
		// user function can take the name, and only the catalog shows it
		{"count(*)::int", false},
		{"count(t.c)::text::int", false},
		{"pg_catalog.count(*)::int", false},
		{"now()::date", false},
		{"count(*)::mood", false},
		{"count(*)::text::jsonb::int", false},
		{"s.count(*)::int", false},
		{"\"COUNT\"(1)::int", false},
		{"sum(t.c)::int", false},
		{"to_jsonb(1)::int", false},
		{"lower('x')::text", false},

		// everything else
		{"coalesce(t.c, 0)::bigint", false},
		{"coalesce(1, 0)::bigint", false},
		{"current_user::text", false},
		{"t.c::int", false},
		{"(1 + 1)::bigint", false},
		{"(-1)::bigint", true}, // the parser folds the sign into the constant
		{"(CASE WHEN true THEN 1 ELSE 2 END)::bigint", false},

		// inside coalesce the same rule decides each argument
		{"coalesce(t.c, '5'::int)", true},
		{"coalesce(t.c, 0::bigint)", true},
		{"coalesce(t.c, 'null'::jsonb::int)", false},
		{"coalesce(t.c, 1::mood)", false},
		{"coalesce(t.c, 'null'::jsonb::int, 0)", true},
		{"coalesce(t.c, (t.c IS NULL)::int)", true},
		{"coalesce(t.c, count(*)::int)", false},
	} {
		items := mustParse(t, "SELECT "+tc.item+" AS x FROM t").TargetItems()
		if len(items) != 1 {
			t.Fatalf("%s: %d items", tc.item, len(items))
		}
		if items[0].Total != tc.want {
			t.Errorf("%s: Total = %v, want %v", tc.item, items[0].Total, tc.want)
		}
	}
}
