//go:build devdb

package cli

import (
	"context"
	"errors"
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/moznion/go-sqletch/internal/devdb"
	"github.com/moznion/go-sqletch/internal/dialect/mysql"
	"github.com/moznion/go-sqletch/internal/dialect/postgres"
)

// The server dialects of FuzzNullabilitySound_SQLite (see
// nullability_fuzz_test.go). They reach what SQLite's frontend refuses:
// RIGHT/FULL joins, LATERAL, grouping sets, data-modifying CTEs and table
// inheritance.
//
// Fuzz workers are separate processes sharing one server, so every
// table name carries the process id: the catalog snapshot covers every
// schema, and an unqualified name must resolve to this process's table.

func postgresNullDialect() nullDialect {
	return nullDialect{
		name: "postgres", rightJoin: true, fullJoin: true, lateral: true, rowField: true, nestedWith: true,
		filterAgg: true, rollup: "ROLLUP (%s)", returning: true,
		dmlCTE: true, inherit: true, tableLists: true, sfx: fmt.Sprintf("_p%d", os.Getpid()),
	}
}

func mysqlNullDialect() nullDialect {
	return nullDialect{
		name: "mysql", rightJoin: true, lateral: true, nestedWith: true,
		rollup: "%s WITH ROLLUP", sfx: fmt.Sprintf("_p%d", os.Getpid()),
	}
}

func newPostgresNullEngine(tb testing.TB) nullEngine {
	tb.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Minute)
	tb.Cleanup(cancel)
	conn, cleanup, err := devdb.Acquire(ctx, devdb.Config{DSN: os.Getenv("SQLETCH_TEST_DSN"), AllowDestructive: true})
	if err != nil {
		tb.Fatalf("acquire PostgreSQL: %v", err)
	}
	tb.Cleanup(cleanup)
	d := postgresNullDialect()
	schema := fmt.Sprintf("nullfuzz_%d", os.Getpid())
	eng := pgLeakEngine{ctx: ctx, conn: conn}
	for _, s := range append([]string{
		"DROP SCHEMA IF EXISTS " + schema + " CASCADE",
		"CREATE SCHEMA " + schema,
		"SET search_path TO " + schema,
		// A generated cross product must not stall a fuzz worker.
		"SET statement_timeout TO '2s'",
	}, nullSchema(d)...) {
		if err := eng.exec(s, nil); err != nil {
			tb.Fatalf("%s: %v", s, err)
		}
	}
	tb.Cleanup(func() { _ = eng.exec("DROP SCHEMA IF EXISTS "+schema+" CASCADE", nil) })
	ne := seedNullEngine(tb, d, eng, postgres.NewOracle(conn))
	ne.lost = func() error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if conn.IsClosed() {
			return errors.New("connection closed")
		}
		return nil
	}
	return ne
}

func TestNullabilitySound_PostgresHistoric(t *testing.T) {
	checkHistoricNull(t, postgresNullDialect(), newPostgresNullEngine(t))
}

func TestNullabilitySound_PostgresReportsLostConnection(t *testing.T) {
	eng := newPostgresNullEngine(t)
	if err := eng.lost(); err != nil {
		t.Fatalf("live connection reported lost: %v", err)
	}
	if err := eng.leakEngine.(pgLeakEngine).conn.Close(context.Background()); err != nil {
		t.Fatal(err)
	}
	if eng.lost() == nil {
		t.Error("a closed connection is not reported; the fuzz target would pass without checking anything")
	}
}

func newMySQLNullEngine(tb testing.TB) nullEngine {
	tb.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Minute)
	tb.Cleanup(cancel)
	conn, cleanup, err := devdb.AcquireMySQL(ctx, devdb.Config{
		DSN:              os.Getenv("SQLETCH_TEST_MYSQL_DSN"),
		AllowDestructive: true,
		ServerVersion:    "8.4",
	})
	if err != nil {
		tb.Fatalf("acquire MySQL: %v", err)
	}
	tb.Cleanup(cleanup)
	d := mysqlNullDialect()
	eng := mysqlLeakEngine{conn: conn}
	drop := func() {
		_ = eng.exec("DROP VIEW IF EXISTS vw"+d.sfx, nil)
		for _, t := range []string{"ta", "tb", "tc", "te"} {
			_ = eng.exec("DROP TABLE IF EXISTS "+t+d.sfx, nil)
		}
	}
	drop()
	tb.Cleanup(drop)
	// A generated cross product must not stall a fuzz worker.
	for _, s := range append([]string{"SET SESSION max_execution_time = 2000"}, nullSchema(d)...) {
		if err := eng.exec(s, nil); err != nil {
			tb.Fatalf("%s: %v", s, err)
		}
	}
	return seedNullEngine(tb, d, eng, mysql.NewOracle(conn))
}

func FuzzNullabilitySound_Postgres(f *testing.F) {
	for i := range 64 {
		f.Add(nullInput(i))
		f.Add(nullCTEInput(i))
		f.Add(nullMergedInput(i))
		f.Add(nullOuterInput(i))
		f.Add(nullCastInput(i))
		// 1, among others, has a column and ROLLUP in cases of two blocks.
		f.Add(nullBlocksInput(i))
		f.Add(nullListInput(i))
		f.Add(nullListOuterInput(i))
		f.Add(nullListBlocksInput(i))
	}
	// Null extension into a CTE, F1a, UPDATE … RETURNING (see the SQLite
	// target).
	for _, i := range []int{1834, 2781, 3684} {
		f.Add(nullInput(i))
	}
	f.Add(nullMergedInput(652))      // IS NOT NULL on a name USING merges with the null-extended column
	f.Add(nullSharedInput(6084))     // IS NOT NULL on an item named like a relation that a join group's alias hides
	f.Add(nullListInput(330))        // IS NOT NULL on a name that a table's column list gives to another column
	f.Add(nullListInput(273))        // the same with a join group's column list
	f.Add(nullListInput(85333))      // a strict aggregate over a name that a table's column list gives to another column
	f.Add(nullListOuterInput(4788))  // a filter on a name that a column list moved, with nullGen.outerReads
	f.Add(nullListOuterInput(3435))  // an outer column under the name that a column list gives it
	f.Add(nullListBlocksInput(4653)) // a filter on a name that a column list moved, with nullGen.blocks
	f.Add(nullCTEInput(32011))       // a WITH RECURSIVE body reading another CTE, null-extended outside
	f.Add(nullOuterInput(1104))      // an outer column returned by a null-extended LATERAL body
	f.Add(nullOuterInput(44912))     // the same below grouping sets
	f.Add(nullCastInput(5256))       // an outer column under casts to its own type
	f.Add(nullCastInput(11473))      // the same over a field of the row
	eng := newPostgresNullEngine(f)
	f.Fuzz(func(t *testing.T, raw []byte) {
		checkVerdictSound(t, postgresNullDialect(), eng, raw)
	})
}

func TestNullabilitySound_PostgresGeneratorIsLive(t *testing.T) {
	checkNullGeneratorLive(t, postgresNullDialect(), newPostgresNullEngine(t), nullInput, 1500,
		"@if-present", "@when", "RIGHT JOIN", "FULL JOIN", "LATERAL", "ROLLUP", "UNION", "RETURNING", "UPDATE", "th_",
		"WITH RECURSIVE", "USING (id)", "SELECT DISTINCT", "FILTER", "HAVING", "SELECT *", "INTERSECT", "ON CONFLICT", "DELETE FROM",
		"AS (UPDATE", "ONLY th", "ROLLUP (coalesce")
}

// Each block has a verified rendering with the other's first case only: none
// has max without GROUP BY, which on an empty table is NULL.
func TestNullabilitySound_PostgresAggregateAcrossChooseCases(t *testing.T) {
	d := postgresNullDialect()
	c := checkVerdictSoundSrc(t, d, newPostgresNullEngine(t), `-- name: Q :many
SELECT
@choose(v)
@case(one)
1
@default
max(t.n)
@end AS k
FROM te`+d.sfx+` AS t
@choose(g)
@case(id)
GROUP BY t.id
@default
@end
`, false)
	if !c.sawNulls {
		t.Errorf("no NULL was returned; the case proves nothing: %+v", c)
	}
}

func TestNullabilitySound_PostgresChooseBlocksAreLive(t *testing.T) {
	checkNullGeneratorLive(t, postgresNullDialect(), newPostgresNullEngine(t), nullBlocksInput, 1500,
		append([]string{"a column and grouping sets from two blocks"}, nullBlocksKinds...)...)
}

func TestNullabilitySound_PostgresCTEReadsAreLive(t *testing.T) {
	checkNullGeneratorLive(t, postgresNullDialect(), newPostgresNullEngine(t), nullCTEInput, 1500,
		append([]string{"WITH RECURSIVE"}, nullCTEReadKinds...)...)
}

func TestNullabilitySound_PostgresOuterReadsAreLive(t *testing.T) {
	checkNullGeneratorLive(t, postgresNullDialect(), newPostgresNullEngine(t), nullOuterInput, 2000,
		"LEFT JOIN LATERAL", "FROM LATERAL", "ROLLUP", "star of an outer relation", ").n", "sublink reads a CTE")
}

func TestNullabilitySound_PostgresCastCallsAreLive(t *testing.T) {
	checkNullGeneratorLive(t, postgresNullDialect(), newPostgresNullEngine(t), nullCastInput, 2000,
		"LEFT JOIN LATERAL", "ROLLUP (int4(", "int4((", ").int4")
}

// FuzzNullabilitySound_MySQL also decodes nullGen.named: MySQL reports the
// source of a derived table's column by names the query chose.
func FuzzNullabilitySound_MySQL(f *testing.F) {
	for i := range 64 {
		f.Add(nullInput(i))
		f.Add(nullCTEInput(i))
		f.Add(nullNamedInput(i))
		f.Add(nullImplicitInput(i))
		f.Add(nullMergedInput(i))
		f.Add(nullOuterInput(i))
		f.Add(nullBlocksInput(i)) // 2 is like 1 on PostgreSQL
	}
	// See FuzzNullabilitySound_SQLite; 0 is any place. 938 reads a column of the
	// outer query under the alias of a subquery's star body, 2611 has
	// count(*) in WHERE below a CTE that a subquery reads.
	for _, i := range []int{470, 626, 1598, 938, 2611} {
		f.Add(nullImplicitInput(i))
	}
	f.Add(nullMergedInput(1597)) // IS NOT NULL on a name NATURAL merges with the null-extended column
	f.Add(nullNamedInput(864))   // the reported table is only an alias, the column name is right
	f.Add(nullNamedInput(28954)) // RIGHT JOIN USING lists its right side first
	f.Add(nullNamedInput(67656)) // so does NATURAL RIGHT JOIN
	eng := newMySQLNullEngine(f)
	f.Fuzz(func(t *testing.T, raw []byte) {
		checkVerdictSound(t, mysqlNullDialect(), eng, raw)
	})
}

func TestNullabilitySound_MySQLGeneratorIsLive(t *testing.T) {
	checkNullGeneratorLive(t, mysqlNullDialect(), newMySQLNullEngine(t), nullInput, 1500,
		"@if-present", "@when", "RIGHT JOIN", "LATERAL", "ROLLUP", "GROUP BY", "WITH ", "DISTINCT")
}

func TestNullabilitySound_MySQLChooseBlocksAreLive(t *testing.T) {
	checkNullGeneratorLive(t, mysqlNullDialect(), newMySQLNullEngine(t), nullBlocksInput, 1500,
		append([]string{"a column and grouping sets from two blocks"}, nullBlocksKinds...)...)
}

func TestNullabilitySound_MySQLCTEReadsAreLive(t *testing.T) {
	checkNullGeneratorLive(t, mysqlNullDialect(), newMySQLNullEngine(t), nullCTEInput, 1500, nullCTEReadKinds...)
}

func TestNullabilitySound_MySQLImplicitAggregatesAreLive(t *testing.T) {
	checkNullGeneratorLive(t, mysqlNullDialect(), newMySQLNullEngine(t), nullImplicitInput, 1500,
		append([]string{"aggregate in HAVING", "aggregate where a subquery cannot aggregate"}, nullImplicitKinds...)...)
}

func TestNullabilitySound_MySQLOuterReadsAreLive(t *testing.T) {
	checkNullGeneratorLive(t, mysqlNullDialect(), newMySQLNullEngine(t), nullOuterInput, 3000,
		"LEFT JOIN LATERAL", "FROM LATERAL", "sublink reads a CTE")
}

func TestNullabilitySound_MySQLNamesAreLive(t *testing.T) {
	checkNullGeneratorLive(t, mysqlNullDialect(), newMySQLNullEngine(t), nullNamedInput, 1500,
		"alias named like a table", "CTE column list", "LATERAL column list", "star over USING", "star over NATURAL")
}

func TestNullabilitySound_PostgresMergedColumnsAreLive(t *testing.T) {
	checkNullGeneratorLive(t, postgresNullDialect(), newPostgresNullEngine(t), nullMergedInput, 1500, nullMergedKinds...)
}

func TestNullabilitySound_PostgresSharedNamesAreLive(t *testing.T) {
	checkNullGeneratorLive(t, postgresNullDialect(), newPostgresNullEngine(t), nullSharedInput, 1500, "item named like a hidden relation")
}

func TestNullabilitySound_PostgresColumnListsAreLive(t *testing.T) {
	checkNullGeneratorLive(t, postgresNullDialect(), newPostgresNullEngine(t), nullListInput, 1500,
		nullListKinds...)
}

func TestNullabilitySound_PostgresColumnListsWithOuterReadsAreLive(t *testing.T) {
	checkNullGeneratorLive(t, postgresNullDialect(), newPostgresNullEngine(t), nullListOuterInput, 1500,
		append([]string{"JOIN LATERAL"}, nullListKinds...)...)
}

func TestNullabilitySound_PostgresColumnListsWithChooseBlocksAreLive(t *testing.T) {
	checkNullGeneratorLive(t, postgresNullDialect(), newPostgresNullEngine(t), nullListBlocksInput, 1500,
		append([]string{"a column and grouping sets from two blocks"}, nullListKinds...)...)
}

func TestNullabilitySound_MySQLMergedColumnsAreLive(t *testing.T) {
	checkNullGeneratorLive(t, mysqlNullDialect(), newMySQLNullEngine(t), nullMergedInput, 1500, nullMergedKinds...)
}
