//go:build devdb

package e2e_test

import (
	"context"
	"os"
	"slices"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/moznion/go-sqletch/internal/ast"
	"github.com/moznion/go-sqletch/internal/devdb"
	"github.com/moznion/go-sqletch/internal/dialect/postgres"
	"github.com/moznion/go-sqletch/internal/nullability"
)

// PostgreSQL 18 reads the row before and the row after the change through
// `old` and `new` in a RETURNING list (design 05 §3b). The standing suites
// run on PostgreSQL 16, which has neither, so this one starts its own server.

const returningOldNewSchemaSQL = `
CREATE TABLE t (id bigint PRIMARY KEY, v text NOT NULL, w text, b bytea NOT NULL DEFAULT '\\x00');
CREATE TABLE s (id bigint PRIMARY KEY, v text NOT NULL);
`

const returningOldNewSeedSQL = `
TRUNCATE t, s;
INSERT INTO t (id, v, w) VALUES (1, 'a', 'x'), (2, 'b', NULL);
INSERT INTO s (id, v) VALUES (1, 's');
`

var returningOldNewCases = []struct {
	name string
	src  string
	// null are columns that must come back NULL, or the case proves nothing.
	null []string
	// notNull are columns that must be judged non-nullable.
	notNull []string
}{
	{
		name: "insert_old",
		src: `-- name: InsertOld :one
INSERT INTO t (id, v) VALUES (10, 'n') RETURNING old.id AS old_id, old.b AS old_b, new.v AS new_v, id;
`,
		null:    []string{"old_id", "old_b"},
		notNull: []string{"new_v", "id"},
	},
	{
		name: "upsert_that_inserts",
		src: `-- name: Upsert :one
INSERT INTO t (id, v) VALUES (10, 'n') ON CONFLICT (id) DO UPDATE SET v = EXCLUDED.v
RETURNING old.v AS old_v, new.v AS new_v;
`,
		null:    []string{"old_v"},
		notNull: []string{"new_v"},
	},
	{
		name: "insert_old_star",
		src: `-- name: InsertOldStar :one
INSERT INTO t (id, v) VALUES (10, 'n') RETURNING old.*;
`,
		null: []string{"id", "v", "b"},
	},
	{
		name: "insert_old_row_field",
		src: `-- name: InsertOldRowField :one
INSERT INTO t (id, v) VALUES (10, 'n') RETURNING (old).v AS old_v, v;
`,
		null:    []string{"old_v"},
		notNull: []string{"v"},
	},
	{
		name: "insert_quoted_old",
		src: `-- name: InsertQuotedOld :one
INSERT INTO t (id, v) VALUES (10, 'n') RETURNING "old".v AS old_v;
`,
		null: []string{"old_v"},
	},
	{
		name: "delete_new",
		src: `-- name: DeleteNew :many
DELETE FROM t WHERE id = 1 RETURNING new.v AS new_v, old.v AS old_v, id;
`,
		null:    []string{"new_v"},
		notNull: []string{"old_v", "id"},
	},
	{
		name: "delete_new_past_a_filter",
		src: `-- name: DeleteNewFiltered :many
DELETE FROM t WHERE t.w IS NOT NULL RETURNING new.w AS new_w, old.w AS old_w;
`,
		null:    []string{"new_w"},
		notNull: []string{"old_w"},
	},
	{
		name: "delete_new_star",
		src: `-- name: DeleteNewStar :many
DELETE FROM t WHERE id = 1 RETURNING new.*;
`,
		null: []string{"id", "v"},
	},
	{
		name: "delete_new_behind_a_join_group_alias",
		src: `-- name: DeleteNewJoinGroup :many
DELETE FROM t USING (s AS new CROSS JOIN s AS z) AS g WHERE t.id = 1 RETURNING new.v AS new_v;
`,
		null: []string{"new_v"},
	},
	{
		name: "insert_old_through_a_cte",
		src: `-- name: InsertOldCTE :many
WITH m AS (INSERT INTO t (id, v) VALUES (10, 'n') RETURNING old.v AS x)
SELECT m.x FROM m JOIN t AS z ON true;
`,
		null: []string{"x"},
	},
	// ---- the absent row as a whole: every carrier of one of its columns ----
	{
		name: "insert_old_field_call",
		src: `-- name: InsertOldFieldCall :one
INSERT INTO t (id, v) VALUES (10, 'n') RETURNING v(old) AS old_v, v(new) AS new_v;
`,
		null: []string{"old_v"},
	},
	{
		name: "delete_new_field_call",
		src: `-- name: DeleteNewFieldCall :many
DELETE FROM t WHERE id = 1 RETURNING v(new) AS new_v;
`,
		null: []string{"new_v"},
	},
	{
		name: "insert_old_cast_field",
		src: `-- name: InsertOldCastField :one
INSERT INTO t (id, v) VALUES (10, 'n') RETURNING (old::t).v AS old_v;
`,
		null: []string{"old_v"},
	},
	{
		name: "insert_old_whole_row",
		src: `-- name: InsertOldWholeRow :one
INSERT INTO t (id, v) VALUES (10, 'n') RETURNING old AS old_row, row_to_json(old) AS old_json, old IS NULL AS no_old;
`,
		null: []string{"old_row", "old_json"},
	},
	{
		name: "insert_old_row_star",
		src: `-- name: InsertOldRowStar :one
INSERT INTO t (id, v) VALUES (10, 'n') RETURNING (old).*;
`,
		null: []string{"id", "v", "b"},
	},
	{
		name: "delete_new_whole_row",
		src: `-- name: DeleteNewWholeRow :many
DELETE FROM t WHERE id = 1 RETURNING to_jsonb(new) ->> 'v' AS new_v, (SELECT x.v FROM (SELECT new.*) AS x) AS sub_v, (new::t).b AS new_b;
`,
		null: []string{"new_v", "sub_v", "new_b"},
	},
	// ---- positive: both rows exist, or the name is a relation ----
	{
		name: "update_whole_rows",
		src: `-- name: UpdateWholeRows :many
UPDATE t SET v = 'z' RETURNING v(old) AS old_v, (new::t).v AS new_v;
`,
		notNull: []string{"old_v", "new_v"},
	},
	{
		name: "insert_target_named_old_whole_row",
		src: `-- name: InsertTargetNamedOldWholeRow :one
INSERT INTO t AS old (id, v) VALUES (10, 'n') RETURNING v(old) AS v, (old::t).b AS b;
`,
		notNull: []string{"v", "b"},
	},
	{
		name: "update_old_and_new",
		src: `-- name: UpdateOldNew :many
UPDATE t SET v = 'z' RETURNING old.v AS old_v, new.v AS new_v, old.w AS old_w;
`,
		null:    []string{"old_w"},
		notNull: []string{"old_v", "new_v"},
	},
	{
		name: "upsert_that_updates",
		src: `-- name: UpsertUpdates :one
INSERT INTO t (id, v) VALUES (1, 'n') ON CONFLICT (id) DO UPDATE SET v = EXCLUDED.v
RETURNING new.v AS new_v, new.w AS new_w;
`,
		notNull: []string{"new_v"},
	},
	{
		name: "insert_target_named_old",
		src: `-- name: InsertTargetNamedOld :one
INSERT INTO t AS old (id, v) VALUES (10, 'n') RETURNING old.v AS v, old.w AS w;
`,
		null:    []string{"w"},
		notNull: []string{"v"},
	},
	{
		name: "delete_target_named_new",
		src: `-- name: DeleteTargetNamedNew :many
DELETE FROM t AS new WHERE new.id = 2 RETURNING new.v AS v, new.w AS w;
`,
		null:    []string{"w"},
		notNull: []string{"v"},
	},
	{
		name: "delete_using_a_relation_named_new",
		src: `-- name: DeleteUsingNamedNew :many
DELETE FROM t USING s AS new WHERE t.id = 2 RETURNING new.v AS v, t.w AS w;
`,
		null:    []string{"w"},
		notNull: []string{"v"},
	},
}

func TestPostgres18ReturningOldNew(t *testing.T) {
	conn, ctx := acquirePostgres18ForReturning(t, returningOldNewSchemaSQL)
	oracle := postgres.NewOracle(conn)
	cat, err := oracle.Snapshot(ctx)
	if err != nil {
		t.Fatal(err)
	}

	for _, tc := range returningOldNewCases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := conn.Exec(ctx, returningOldNewSeedSQL); err != nil {
				t.Fatalf("seed: %v", err)
			}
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
					if v == nil {
						sawNull[i] = true
					}
				}
			}
			rows.Close()
			if err := rows.Err(); err != nil {
				t.Fatal(err)
			}
			if nRows == 0 {
				t.Fatal("the statement returned no rows; the case proves nothing")
			}

			for i, c := range desc.Columns {
				t.Logf("column %d %q: SrcRel=%d SrcAtt=%d -> nullable=%v, NULL returned=%v",
					i, c.Name, c.SrcRel, c.SrcAtt, verdict[i], sawNull[i])
				if !verdict[i] && sawNull[i] {
					t.Errorf("SOUNDNESS VIOLATION: column %d %q claimed non-nullable but execution returned NULL", i, c.Name)
				}
				if verdict[i] && slices.Contains(tc.notNull, c.Name) {
					t.Errorf("column %d %q is judged nullable", i, c.Name)
				}
				if !sawNull[i] && slices.Contains(tc.null, c.Name) {
					t.Errorf("column %d %q never returned NULL; the case proves nothing", i, c.Name)
				}
			}
		})
	}
}

// acquirePostgres18ForReturning connects to a PostgreSQL 18 server:
// SQLETCH_TEST_PG18_DSN when set, else a container of its own. The suite's
// SQLETCH_TEST_DSN server is PostgreSQL 16 and is never used here.
func acquirePostgres18ForReturning(t *testing.T, schema string) (*pgx.Conn, context.Context) {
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
