//go:build devdb

package policy

import (
	"context"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/moznion/go-sqletch/internal/devdb"
	"github.com/moznion/go-sqletch/internal/dialect/postgres"
)

// TestPolicyRelationCoverage_PostgresWithoutColumns replays the models of
// TestPolicyRelationCoverage_Postgres with the columns taken away from
// every relation that can lose them. Such a relation returns the same rows
// (a query can count them), so the model is the same one, and the
// snapshot must still hold every relation and every edge.
func TestPolicyRelationCoverage_PostgresWithoutColumns(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()
	conn, cleanup, err := devdb.Acquire(ctx, devdb.Config{})
	if err != nil {
		t.Fatalf("start a PostgreSQL container: %v", err)
	}
	defer cleanup()

	var models []relModel
	for _, c := range fixedRelationCases() {
		models = append(models, c.m)
	}
	for _, data := range relationCorpus(60)[len(models):] {
		models = append(models, decodeRelModel(data))
	}
	var views, tables int
	for _, m := range models {
		m.age = ageCurrent
		for i := range m.rels {
			m.rels[i].unknown = false
		}
		buildModel(t, ctx, conn, m)
		ref := func(i int) string {
			n := m.relName(i)
			return n.Schema + `."` + n.Name + `"`
		}
		for i, r := range m.rels {
			// The views over a relation name its columns.
			if slices.ContainsFunc(m.rels, func(v modelRel) bool { return slices.Contains(v.reads, i) }) {
				continue
			}
			var stmts []string
			switch {
			case r.view && len(r.reads) > 0:
				views++
				var arms []string
				for _, d := range r.reads {
					arms = append(arms, "SELECT FROM "+ref(d))
				}
				stmts = []string{"DROP VIEW " + ref(i), "CREATE VIEW " + ref(i) + " AS " + strings.Join(arms, " UNION ALL ")}
			case !r.view && r.kind == relPlain && len(r.parents) == 0:
				tables++
				stmts = []string{"ALTER TABLE " + ref(i) + " DROP COLUMN id, DROP COLUMN tenant_id"}
			default:
				continue
			}
			// Counted, not taken from buildModel: that leaves out the row of a
			// constant view, which has no table's id.
			before := countRows(t, ctx, conn, ref(i), m)
			for _, s := range stmts {
				if _, err := conn.Exec(ctx, s); err != nil {
					t.Fatalf("%s: %v\nmodel:\n%s", s, err, m)
				}
			}
			if after := countRows(t, ctx, conn, ref(i), m); after != before {
				t.Fatalf("relation %d returns %d rows without columns and %d with them\n%s", i, after, before, m)
			}
		}
		cat, err := postgres.NewOracle(conn).Snapshot(ctx)
		if err != nil {
			t.Fatalf("snapshot: %v\n%s", err, m)
		}
		if len(cat.Tables) != len(m.rels) {
			t.Fatalf("the snapshot holds %d relations of %d\n%s", len(cat.Tables), len(m.rels), m)
		}
		if got, want := factsOf(cat), m.facts(); !reflect.DeepEqual(got, want) {
			t.Fatalf("the snapshot's closures differ from the model's:\n got %+v\nwant %+v\n%s", got, want, m)
		}
	}
	t.Logf("models %d; views without columns %d, tables without columns %d", len(models), views, tables)
	if views < 20 || tables < 20 {
		t.Errorf("views without columns %d, tables %d: want at least 20 of each", views, tables)
	}
}

func countRows(t *testing.T, ctx context.Context, conn *pgx.Conn, ref string, m relModel) int {
	t.Helper()
	var n int
	if err := conn.QueryRow(ctx, "SELECT count(*) FROM "+ref).Scan(&n); err != nil {
		t.Fatalf("count %s: %v\n%s", ref, err, m)
	}
	return n
}
