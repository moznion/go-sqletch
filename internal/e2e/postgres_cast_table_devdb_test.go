//go:build devdb

package e2e_test

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/moznion/go-sqletch/internal/devdb"
	"github.com/moznion/go-sqletch/internal/dialect/postgres"
)

// serverBuiltinCasts reads the built-in pg_cast rows between the given
// pg_catalog types, as sorted (source, target) pairs. A row that
// converts through the I/O functions (castmethod i) is left out: it
// names no function of its own, and no built-in row is one.
func serverBuiltinCasts(ctx context.Context, t *testing.T, conn *pgx.Conn, types []string) [][2]string {
	t.Helper()
	rows, err := conn.Query(ctx, `
SELECT s.typname::text, d.typname::text
FROM pg_catalog.pg_cast AS c
JOIN pg_catalog.pg_type AS s ON s.oid = c.castsource
JOIN pg_catalog.pg_type AS d ON d.oid = c.casttarget
WHERE c.oid < 16384 AND c.castmethod IN ('f', 'b')
  AND s.typnamespace = 'pg_catalog'::regnamespace AND d.typnamespace = 'pg_catalog'::regnamespace
  AND s.typname::text = ANY($1) AND d.typname::text = ANY($1)`, types)
	if err != nil {
		t.Fatal(err)
	}
	pairs, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) ([2]string, error) {
		var p [2]string
		return p, row.Scan(&p[0], &p[1])
	})
	if err != nil {
		t.Fatal(err)
	}
	slices.SortFunc(pairs, func(a, b [2]string) int { return slices.Compare(a[:], b[:]) })
	return pairs
}

// castIsNull runs a one-column boolean query in a transaction of its own
// (a savepoint inside one); failed is the engine refusing it.
func castIsNull(ctx context.Context, t *testing.T, db interface {
	Begin(context.Context) (pgx.Tx, error)
}, sql string) (null, failed bool) {
	t.Helper()
	sp, err := db.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = sp.Rollback(ctx) }()
	if err := sp.QueryRow(ctx, sql).Scan(&null); err != nil {
		var pgErr *pgconn.PgError
		if !errors.As(err, &pgErr) {
			t.Fatalf("%s: %v", sql, err)
		}
		return false, true
	}
	return null, false
}

func castLiteral(v string) string { return "'" + strings.ReplaceAll(v, "'", "''") + "'" }

// castSamples are values of each type of the cast rule, as string
// literals the type's input function reads.
var castSamples = map[string][]string{
	"bit":         {"1", "0", "10101010101010101010101010101010"},
	"bool":        {"true", "false"},
	"bpchar":      {"", "x", "  "},
	"bytea":       {"", "\\x00"},
	"date":        {"2026-01-01", "infinity", "-infinity", "0001-01-01 BC"},
	"float4":      {"0", "-1.5", "NaN", "Infinity", "-Infinity", "1e30"},
	"float8":      {"0", "-1.5", "NaN", "Infinity", "-Infinity", "1e300"},
	"int2":        {"0", "-32768", "32767"},
	"int4":        {"0", "-2147483648", "2147483647"},
	"int8":        {"0", "-9223372036854775808", "9223372036854775807"},
	"interval":    {"0", "1 day", "-178000000 years", "25:00:00"},
	"numeric":     {"0", "-1.5", "NaN", "Infinity", "-Infinity", "1e100"},
	"text":        {"", "x", "  "},
	"time":        {"00:00:00", "24:00:00", "12:34:56.789"},
	"timestamp":   {"2026-01-01 12:34:56", "infinity", "-infinity", "0001-01-01 00:00:00 BC"},
	"timestamptz": {"2026-01-01 12:34:56+09", "infinity", "-infinity"},
	"timetz":      {"00:00:00+00", "24:00:00-12"},
	"uuid":        {"00000000-0000-0000-0000-000000000000"},
	"varbit":      {"", "1", "10101010101010101010101010101010"},
	"varchar":     {"", "x", "  "},
}

// The PostgreSQL cast rule (design 05 §3a) trusts a cast between two
// built-in scalar types only when pg_cast holds a built-in row for the
// pair and the cast returns a value for every non-null argument
// (postgres.BuiltinCasts). This re-derives the pairs from a PostgreSQL
// 16 server, drops the ones that return NULL for a sample value,
// compares the rest with the committed table
// (SQLETCH_UPDATE_CASTTABLE=1 rewrites it), and asks the engine for the
// facts the rule rests on:
//   - CREATE CAST refuses a pair that has a row, and DROP CAST refuses a
//     built-in row, so no user-defined cast function runs for a listed
//     pair;
//   - a type that takes a modifier has its own length coercion listed,
//     and for any other type a cast to the same type runs nothing, a
//     user-defined cast of the type to itself included;
func TestBuiltinCastTableMatchesServer(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	conn, cleanup, err := devdb.Acquire(ctx, devdb.Config{
		DSN:              os.Getenv("SQLETCH_TEST_DSN"),
		AllowDestructive: true,
		ServerVersion:    "16",
	})
	if err != nil {
		t.Fatalf("acquire: %v", err)
	}
	defer cleanup()

	types := postgres.CastScalarTypes()
	server := serverBuiltinCasts(ctx, t, conn, types)
	if len(server) < 40 {
		t.Fatalf("only %d casts derived; the extraction query is broken", len(server))
	}
	// Everything below runs in one transaction that is rolled back: a
	// cast between built-in types would outlive the schema reset.
	tx, err := conn.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(context.Background()) }()
	// try runs one statement under a savepoint and returns its SQLSTATE
	// ("" on success).
	try := func(sql string) string {
		t.Helper()
		sp, err := tx.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		_, err = sp.Exec(ctx, sql)
		if err == nil {
			if err := sp.Commit(ctx); err != nil {
				t.Fatal(err)
			}
			return ""
		}
		if rerr := sp.Rollback(ctx); rerr != nil {
			t.Fatal(rerr)
		}
		var pgErr *pgconn.PgError
		if !errors.As(err, &pgErr) {
			t.Fatalf("%s: %v", sql, err)
		}
		return pgErr.Code
	}
	must := func(sql string) {
		t.Helper()
		if code := try(sql); code != "" {
			t.Fatalf("%s: SQLSTATE %s", sql, code)
		}
	}
	qual := func(typ string) string { return "pg_catalog." + typ }

	takesModifier := map[string]bool{}
	for _, typ := range types {
		if len(castSamples[typ]) == 0 {
			t.Fatalf("no sample values for %s", typ)
		}
		var exists, modifier bool
		err := tx.QueryRow(ctx, `SELECT count(*) = 1, coalesce(bool_or(typmodin <> 0), false) FROM pg_catalog.pg_type
WHERE typnamespace = 'pg_catalog'::regnamespace AND typname = $1`, typ).Scan(&exists, &modifier)
		if err != nil {
			t.Fatal(err)
		}
		if !exists {
			t.Errorf("%s is not a pg_catalog type", typ)
		}
		takesModifier[typ] = modifier
	}

	isNull := func(sql string) (null, failed bool) {
		t.Helper()
		return castIsNull(ctx, t, tx, sql)
	}
	lit := castLiteral

	// A string literal typed as one of the types: the input function,
	// and with a modifier the type's own length coercion, return a value
	// or refuse the string.
	modified := func(typ string) []string {
		targets := []string{qual(typ)}
		if takesModifier[typ] {
			switch typ {
			case "numeric":
				targets = append(targets, qual(typ)+"(5, 2)")
			case "interval":
				targets = append(targets, qual(typ)+"(1)", "interval day")
			default:
				targets = append(targets, qual(typ)+"(1)")
			}
		}
		return targets
	}
	for _, typ := range types {
		answered := 0
		for _, v := range slices.Concat(castSamples[typ], []string{"", " ", "null", "NULL", "x"}) {
			for _, target := range modified(typ) {
				sql := fmt.Sprintf("SELECT %s::%s IS NULL", lit(v), target)
				null, failed := isNull(sql)
				if null {
					t.Errorf("%s returned NULL", sql)
				}
				if !failed {
					answered++
				}
			}
		}
		if answered == 0 {
			t.Errorf("%s refused every sample string; the case proves nothing", typ)
		}
	}

	// A built-in cast function can return NULL too (an infinite timestamp
	// has no time of day): a pair is listed only when its cast returns a
	// value for every sample; an error is the cast refusing the value.
	var total, partial [][2]string
	for _, p := range server {
		targets := modified(p[1])
		answered, returnsNull := 0, false
		for _, v := range castSamples[p[0]] {
			for _, target := range targets {
				sql := fmt.Sprintf("SELECT (%s::%s)::%s IS NULL", lit(v), qual(p[0]), target)
				null, failed := isNull(sql)
				if null {
					returnsNull = true
				}
				if !failed {
					answered++
				}
			}
		}
		if answered == 0 {
			t.Errorf("the cast %s to %s refused every sample value; the case proves nothing", p[0], p[1])
		}
		if returnsNull {
			partial = append(partial, p)
		} else {
			total = append(total, p)
		}
	}
	// The samples must keep finding the casts known to return NULL.
	wantPartial := [][2]string{{"timestamp", "time"}, {"timestamptz", "time"}, {"timestamptz", "timetz"}}
	if !slices.Equal(partial, wantPartial) {
		t.Errorf("built-in casts that returned NULL for a sample: %v, want %v", partial, wantPartial)
	}

	if os.Getenv("SQLETCH_UPDATE_CASTTABLE") == "1" {
		writeBuiltinCastTable(t, total)
		return
	}
	committed := postgres.BuiltinCasts()
	if !slices.Equal(committed, total) {
		t.Fatalf("committed cast table (%d pairs) differs from the one derived from the server (%d pairs); rerun with SQLETCH_UPDATE_CASTTABLE=1", len(committed), len(total))
	}
	listed := map[[2]string]bool{}
	for _, p := range committed {
		listed[p] = true
	}

	for _, typ := range types {
		if takesModifier[typ] && !listed[[2]string{typ, typ}] {
			t.Errorf("%s takes a type modifier and has no listed length coercion: a user can define one", typ)
		}
	}

	// A listed pair cannot get a user-defined cast.
	for i, p := range committed {
		src, dst := qual(p[0]), qual(p[1])
		fn := fmt.Sprintf("bc_listed_%d", i)
		args := src
		if p[0] == p[1] {
			args += ", integer" // CREATE CAST wants a length coercion here
		}
		must(fmt.Sprintf("CREATE FUNCTION %s(%s) RETURNS %s LANGUAGE sql AS 'SELECT NULL::%s'", fn, args, dst, dst))
		if code := try(fmt.Sprintf("CREATE CAST (%s AS %s) WITH FUNCTION %s(%s)", src, dst, fn, args)); code != "42710" {
			t.Errorf("CREATE CAST (%s AS %s): SQLSTATE %q, want 42710 (duplicate_object)", p[0], p[1], code)
		}
		if code := try(fmt.Sprintf("DROP CAST (%s AS %s)", src, dst)); code != "2BP01" {
			t.Errorf("DROP CAST (%s AS %s): SQLSTATE %q, want 2BP01 (dependent_objects_still_exist)", p[0], p[1], code)
		}
	}

	// A type without a modifier: the engine accepts a user-defined cast
	// of the type to itself and never applies it.
	for _, typ := range types {
		if takesModifier[typ] {
			continue
		}
		fn := "bc_self_" + typ
		must(fmt.Sprintf("CREATE FUNCTION %s(%s, integer) RETURNS %s LANGUAGE sql AS 'SELECT NULL::%s'", fn, qual(typ), qual(typ), qual(typ)))
		must(fmt.Sprintf("CREATE CAST (%s AS %s) WITH FUNCTION %s(%s, integer)", qual(typ), qual(typ), fn, qual(typ)))
		for _, v := range castSamples[typ] {
			for _, sql := range []string{
				fmt.Sprintf("SELECT (%s::%s)::%s IS NULL", lit(v), qual(typ), qual(typ)),
				fmt.Sprintf("SELECT (%s::%s)::%s IS NULL", lit(v), typ, typ),
				fmt.Sprintf("SELECT CAST(CAST(%s AS %s) AS %s) IS NULL", lit(v), typ, typ),
			} {
				if null, failed := isNull(sql); null || failed {
					t.Errorf("%s: NULL = %v, failed = %v, want a value", sql, null, failed)
				}
			}
		}
	}
}

func writeBuiltinCastTable(t *testing.T, pairs [][2]string) {
	t.Helper()
	_, self, _, _ := runtime.Caller(0)
	path := filepath.Join(filepath.Dir(self), "..", "dialect", "postgres", "cast_table.go")
	var b strings.Builder
	b.WriteString("// Code generated by TestBuiltinCastTableMatchesServer (SQLETCH_UPDATE_CASTTABLE=1); DO NOT EDIT.\n\n")
	b.WriteString("package postgres\n\n")
	b.WriteString("// builtinCasts are the pairs (source, target) of castScalarTypes for\n")
	b.WriteString("// which PostgreSQL 16's pg_cast holds a built-in row whose cast returned\n")
	b.WriteString("// a value for every sample argument, extracted from a server.\n")
	b.WriteString("var builtinCasts = [...][2]string{\n")
	for _, p := range pairs {
		fmt.Fprintf(&b, "\t{%q, %q},\n", p[0], p[1])
	}
	b.WriteString("}\n")
	if err := os.WriteFile(path, []byte(b.String()), 0o644); err != nil {
		t.Fatal(err)
	}
}
