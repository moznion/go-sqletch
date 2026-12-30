//go:build devdb

package e2e_test

import (
	"context"
	"os"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/moznion/go-sqletch/internal/ast"
	"github.com/moznion/go-sqletch/internal/cache"
	"github.com/moznion/go-sqletch/internal/devdb"
	"github.com/moznion/go-sqletch/internal/dialect/postgres"
	"github.com/moznion/go-sqletch/internal/nullability"
)

// PostgreSQL 18 accepts `ADD CONSTRAINT … NOT NULL col NOT VALID`: the rows
// that were there keep their NULLs, and pg_attribute.attnotnull is true all
// the same (design 04, catalog model). The standing suites run on PostgreSQL 16, which
// has no such constraint, so this test starts its own server.
const notValidSchemaSQL = `
CREATE TABLE nv (id bigint PRIMARY KEY, c text, d text NOT NULL, b bytea);
INSERT INTO nv (id, c, d, b) VALUES (1, NULL, 'd', NULL);
ALTER TABLE nv ADD CONSTRAINT nv_c_nn NOT NULL c NOT VALID;
ALTER TABLE nv ADD CONSTRAINT nv_b_nn NOT NULL b NOT VALID;

CREATE TABLE pt (id bigint, k int NOT NULL) PARTITION BY LIST (k);
CREATE TABLE pt1 PARTITION OF pt FOR VALUES IN (1);
INSERT INTO pt (id, k) VALUES (NULL, 1);
ALTER TABLE pt ADD CONSTRAINT pt_id_nn NOT NULL id NOT VALID;

CREATE TABLE ok (id bigint PRIMARY KEY, c text);
ALTER TABLE ok ADD CONSTRAINT ok_c_nn NOT NULL c NOT VALID;
ALTER TABLE ok VALIDATE CONSTRAINT ok_c_nn;
`

func TestPostgres18NotValidNotNull(t *testing.T) {
	conn, ctx := acquirePostgres18ForNotValid(t, notValidSchemaSQL)
	oracle := postgres.NewOracle(conn)
	cat, err := oracle.Snapshot(ctx)
	if err != nil {
		t.Fatal(err)
	}

	notNull := func(table, column string) bool {
		t.Helper()
		for _, tbl := range cat.Tables {
			if tbl.Schema != "public" || tbl.Name != table {
				continue
			}
			for _, c := range tbl.Cols {
				if c.Name == column {
					return c.NotNull
				}
			}
		}
		t.Fatalf("no column %s.%s in the snapshot", table, column)
		return false
	}
	for _, tc := range []struct {
		table, column string
		want          bool
	}{
		{"nv", "id", true},
		{"nv", "c", false},
		{"nv", "d", true},
		{"nv", "b", false},
		{"pt", "id", false},
		{"pt1", "id", false},
		{"pt", "k", true},
		{"ok", "id", true},
		{"ok", "c", true}, // validated since
	} {
		if got := notNull(tc.table, tc.column); got != tc.want {
			t.Errorf("%s.%s: NotNull = %v, want %v", tc.table, tc.column, got, tc.want)
		}
	}

	// The engine is the judge: the columns do return NULL.
	for _, tc := range []struct {
		name, src string
		null      []string
		notNull   []string
	}{
		{"table", "-- name: NotValid :many\nSELECT nv.id, nv.c, nv.d, nv.b FROM nv;\n",
			[]string{"c", "b"}, []string{"id", "d"}},
		{"partitioned", "-- name: NotValidPartitioned :many\nSELECT pt.id, pt.k FROM pt;\n",
			[]string{"id"}, []string{"k"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sawNull, verdict := executeNotValid(ctx, t, conn, oracle, cat, tc.src)
			for _, name := range tc.null {
				if !sawNull[name] {
					t.Errorf("column %q never returned NULL; the case proves nothing", name)
				}
			}
			for name, null := range sawNull {
				if null && !verdict[name] {
					t.Errorf("SOUNDNESS VIOLATION: column %q claimed non-nullable but execution returned NULL", name)
				}
			}
			for _, name := range tc.notNull {
				if verdict[name] {
					t.Errorf("column %q is judged nullable", name)
				}
			}
		})
	}
}

// executeNotValid runs the query and returns, per column name, whether a NULL
// came back and whether the analyzer judges the column nullable.
func executeNotValid(ctx context.Context, t *testing.T, conn *pgx.Conn, oracle *postgres.Oracle,
	cat *cache.Catalog, src string) (sawNull, verdict map[string]bool) {

	t.Helper()
	q := compile(t, src)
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
	nullable := nullability.Analyze(postgres.Profile{}, tree, rs[0], desc, cat, nil)
	sawNull, verdict = map[string]bool{}, map[string]bool{}
	for i, c := range desc.Columns {
		verdict[c.Name] = nullable[i]
	}
	rows, err := conn.Query(ctx, rs[0].SQL)
	if err != nil {
		t.Fatalf("execute: %v", err)
	}
	defer rows.Close()
	for rows.Next() {
		vals, err := rows.Values()
		if err != nil {
			t.Fatal(err)
		}
		for i, v := range vals {
			if v == nil {
				sawNull[desc.Columns[i].Name] = true
			}
		}
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return sawNull, verdict
}

// acquirePostgres18ForNotValid connects to a PostgreSQL 18 server:
// SQLETCH_TEST_PG18_DSN when set, else a container of its own. The suite's
// SQLETCH_TEST_DSN server is PostgreSQL 16 and is never used here.
func acquirePostgres18ForNotValid(t *testing.T, schema string) (*pgx.Conn, context.Context) {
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
		t.Fatalf("acquire PostgreSQL 18 dev database: %v", err)
	}
	t.Cleanup(cleanup)
	return conn, ctx
}
