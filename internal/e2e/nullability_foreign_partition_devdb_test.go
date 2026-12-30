//go:build devdb

package e2e_test

import (
	"testing"

	"github.com/moznion/go-sqletch/internal/ast"
	"github.com/moznion/go-sqletch/internal/cache"
	"github.com/moznion/go-sqletch/internal/dialect/postgres"
	"github.com/moznion/go-sqletch/internal/nullability"
)

// PostgreSQL does not enforce a foreign table's NOT NULL (the constraint
// is the author's assertion about the remote data), and a read of a
// partitioned table returns its foreign partitions' rows. The file_fdw
// partition below returns a row with a NULL in a NOT NULL column of the
// partitioned table (design 05 §2a).
const foreignPartSchemaSQL = `
CREATE EXTENSION IF NOT EXISTS file_fdw;
DROP SERVER IF EXISTS fp_files CASCADE;
CREATE SERVER fp_files FOREIGN DATA WRAPPER file_fdw;
CREATE TABLE fp (id bigint NOT NULL, k int NOT NULL) PARTITION BY LIST (k);
CREATE TABLE fp_local PARTITION OF fp FOR VALUES IN (1);
CREATE TABLE fp_sub PARTITION OF fp FOR VALUES IN (2, 3) PARTITION BY LIST (k);
CREATE TABLE fp_sub_local PARTITION OF fp_sub FOR VALUES IN (3);
CREATE FOREIGN TABLE fp_sub_remote PARTITION OF fp_sub FOR VALUES IN (2)
  SERVER fp_files OPTIONS (program 'echo ,2', format 'csv');
-- A foreign table the search path finds before a table of the same name
-- in another schema: the catalog holds a table only for aux.ft.
DROP SCHEMA IF EXISTS aux CASCADE;
CREATE SCHEMA aux;
CREATE TABLE aux.ft (id bigint NOT NULL, k int NOT NULL);
CREATE FOREIGN TABLE ft (id bigint NOT NULL, k int NOT NULL)
  SERVER fp_files OPTIONS (program 'echo ,2', format 'csv');
-- A partitioned table without a foreign partition keeps its NOT NULL.
CREATE TABLE lp (id bigint NOT NULL, k int NOT NULL) PARTITION BY LIST (k);
CREATE TABLE lp_1 PARTITION OF lp FOR VALUES IN (1);
`

const foreignPartSeedSQL = `
INSERT INTO fp VALUES (10, 1), (30, 3);
INSERT INTO lp VALUES (10, 1);
INSERT INTO aux.ft VALUES (10, 1);
`

func TestNullabilitySoundness_ForeignPartition(t *testing.T) {
	conn, ctx := acquireWithSchema(t, foreignPartSchemaSQL)
	oracle := postgres.NewOracle(conn)
	if _, err := conn.Exec(ctx, foreignPartSeedSQL); err != nil {
		t.Fatalf("seed: %v", err)
	}
	cat, err := oracle.Snapshot(ctx)
	if err != nil {
		t.Fatal(err)
	}
	// The catalog keeps no table for the foreign partition: its
	// inheritance edge is all that tells of it.
	if cat.LookupQualified("public", "fp_sub_remote") != nil {
		t.Fatal("the snapshot holds a table for the foreign partition")
	}
	if !cat.ForeignDescendants()[cache.RelName{Schema: "public", Name: "fp"}] {
		t.Fatalf("fp has no foreign descendant in the snapshot: %+v", cat.Inherits)
	}

	for _, tc := range []struct {
		name, src string
		null      string // must come back NULL
		notNull   string // must be judged non-nullable
	}{
		{name: "partitioned_parent",
			src:  "-- name: Q :many\nSELECT p.id, p.k FROM fp AS p ORDER BY p.k;\n",
			null: "id"},
		{name: "sub_partitioned_parent",
			src:  "-- name: Q :many\nSELECT p.id, p.k FROM fp_sub AS p ORDER BY p.k;\n",
			null: "id"},
		{name: "through_derived_table",
			src:  "-- name: Q :many\nSELECT d.id FROM (SELECT p.id FROM fp AS p) AS d;\n",
			null: "id"},
		{name: "strict_aggregate",
			src:  "-- name: Q :many\nSELECT max(p.id) AS m, p.k FROM fp AS p GROUP BY p.k ORDER BY p.k;\n",
			null: "m"},
		{name: "foreign_table_before_a_schema_table",
			src:  "-- name: Q :many\nSELECT max(f.id) AS m, f.k FROM ft AS f GROUP BY f.k;\n",
			null: "m"},
		{name: "foreign_table_bare_column_aggregate",
			src:  "-- name: Q :many\nSELECT max(id) AS m, k FROM ft GROUP BY k;\n",
			null: "m"},
		{name: "schema_table_named_like_a_foreign_table",
			src:     "-- name: Q :many\nSELECT max(f.id) AS m, f.k FROM aux.ft AS f GROUP BY f.k;\n",
			notNull: "m"},
		{name: "local_partition",
			src:     "-- name: Q :many\nSELECT p.id FROM fp_local AS p;\n",
			notNull: "id"},
		{name: "filtered",
			src:     "-- name: Q :many\nSELECT p.id FROM fp AS p WHERE p.id IS NOT NULL;\n",
			notNull: "id"},
		{name: "no_foreign_partition",
			src:     "-- name: Q :many\nSELECT p.id FROM lp AS p;\n",
			notNull: "id"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			q := compile(t, tc.src)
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

			rows, err := conn.Query(ctx, rs[0].SQL)
			if err != nil {
				t.Fatalf("execute: %v", err)
			}
			sawNull := make([]bool, len(desc.Columns))
			nRows := 0
			for rows.Next() {
				vals, err := rows.Values()
				if err != nil {
					t.Fatal(err)
				}
				nRows++
				for i, v := range vals {
					sawNull[i] = sawNull[i] || v == nil
				}
			}
			rows.Close()
			if err := rows.Err(); err != nil {
				t.Fatal(err)
			}
			if nRows == 0 {
				t.Fatal("seed data produced no rows; the case proves nothing")
			}
			requireNull(t, tc.null, desc, sawNull)
			for i := range verdict {
				if !verdict[i] && sawNull[i] {
					t.Errorf("SOUNDNESS VIOLATION: column %d %q claimed non-nullable but execution returned NULL",
						i, desc.Columns[i].Name)
				}
				if verdict[i] && desc.Columns[i].Name == tc.notNull {
					t.Errorf("column %d %q is judged nullable", i, tc.notNull)
				}
			}
		})
	}
}
