//go:build devdb

package policy

import (
	"context"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/moznion/go-sqletch/internal/devdb"
	"github.com/moznion/go-sqletch/internal/dialect"
	"github.com/moznion/go-sqletch/internal/dialect/postgres"
)

// ddl writes the model as PostgreSQL DDL plus one row per table that can
// hold one: table i holds the row with id i.
func (m relModel) ddl() []string {
	ref := func(i int) string {
		n := m.relName(i)
		return n.Schema + `."` + n.Name + `"`
	}
	// The values a partition accepts: its own id, or the ids of the
	// leaves below a partitioned table (a made-up one if it has none).
	var values func(i int) []string
	values = func(i int) []string {
		if m.rels[i].kind == relPartition {
			return []string{fmt.Sprint(i)}
		}
		var out []string
		for j, r := range m.rels {
			if !r.view && slices.Contains(r.parents, i) {
				out = append(out, values(j)...)
			}
		}
		if len(out) == 0 {
			out = []string{fmt.Sprint(1000 + i)}
		}
		return out
	}
	var out []string
	for i, r := range m.rels {
		switch {
		case r.view && len(r.reads) == 0:
			out = append(out, "CREATE VIEW "+ref(i)+" AS SELECT (-1)::bigint AS id, 0::bigint AS tenant_id")
		case r.view:
			var arms []string
			for _, d := range r.reads {
				arms = append(arms, "SELECT id, tenant_id FROM "+ref(d))
			}
			out = append(out, "CREATE VIEW "+ref(i)+" AS "+strings.Join(arms, " UNION ALL "))
		case r.kind == relPlain:
			stmt := "CREATE TABLE " + ref(i) + " (id bigint, tenant_id bigint)"
			if len(r.parents) > 0 {
				var ps []string
				for _, p := range r.parents {
					ps = append(ps, ref(p))
				}
				stmt += " INHERITS (" + strings.Join(ps, ", ") + ")"
			}
			out = append(out, stmt, fmt.Sprintf("INSERT INTO %s (id, tenant_id) VALUES (%d, 1)", ref(i), i))
		default:
			stmt := "CREATE TABLE " + ref(i)
			if len(r.parents) > 0 {
				stmt += " PARTITION OF " + ref(r.parents[0]) + " FOR VALUES IN (" + strings.Join(values(i), ", ") + ")"
			} else {
				stmt += " (id bigint, tenant_id bigint)"
			}
			if r.kind == relPartitioned {
				stmt += " PARTITION BY LIST (id)"
			}
			out = append(out, stmt)
			if r.kind == relPartition {
				out = append(out, fmt.Sprintf("INSERT INTO %s (id, tenant_id) VALUES (%d, 1)", ref(i), i))
			}
		}
	}
	return out
}

// TestPolicyRelationCoverage_Postgres asks PostgreSQL about the same
// models. A catalog written by hand cannot show a snapshot that leaves an
// edge out, and the model itself could be wrong about which relations
// return which rows. For each model, built from its DDL:
//
//   - the rows a read of each relation returns are the model's row
//     sources (the engine judges the model);
//   - the snapshot's closures are the model's (the engine's catalog
//     judges the snapshot queries);
//   - reading each relation is refused exactly as the model says, with
//     the real snapshot;
//   - whatever the model says: a relation that returns a row a designated
//     table also returns is refused, unless the policy designates it.
//
// It runs in a container of its own: every model replaces the schemas
// public and alt.
func TestPolicyRelationCoverage_Postgres(t *testing.T) {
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
	for _, data := range relationCorpus(120)[len(models):] {
		models = append(models, decodeRelModel(data))
	}

	var built, guarded, refusals, accepted, partitions, multi, twoSchemas int
	for _, m := range models {
		// What only a hand-written catalog can hold is left out: an old
		// catalog and a view whose reads are unknown.
		m.age, m.optOut = ageCurrent, 0
		for i := range m.rels {
			m.rels[i].unknown = false
		}
		rows := buildModel(t, ctx, conn, m)
		built++
		if s := m.shape(); s.partition || s.multipleInheritance || s.twoSchemas {
			if s.partition {
				partitions++
			}
			if s.multipleInheritance {
				multi++
			}
			if s.twoSchemas {
				twoSchemas++
			}
		}

		// The engine judges the model: rows.
		src := m.rowSources()
		deps, _ := m.viewDeps()
		holdsRow := func(i int) bool { return !m.rels[i].view && m.rels[i].kind != relPartitioned }
		for i, r := range m.rels {
			var want uint16
			sources := src[i]
			if r.view {
				sources = 0
				for d := range len(m.rels) {
					if deps[i]&(1<<d) != 0 {
						sources |= src[d]
					}
				}
			}
			for j := range len(m.rels) {
				if sources&(1<<j) != 0 && holdsRow(j) {
					want |= 1 << j
				}
			}
			if rows[i] != want {
				t.Fatalf("PostgreSQL returns rows %016b from relation %d, the model says %016b\n%s", rows[i], i, want, m)
			}
		}

		// The engine's catalog judges the snapshot.
		cat, err := postgres.NewOracle(conn).Snapshot(ctx)
		if err != nil {
			t.Fatalf("snapshot: %v\n%s", err, m)
		}
		if got, want := factsOf(cat), m.facts(); !reflect.DeepEqual(got, want) {
			t.Fatalf("the snapshot's closures differ from the model's:\n got %+v\nwant %+v\n%s", got, want, m)
		}

		pols := m.policies()
		for r := range m.rels {
			q := m
			q.form, q.r = formSelect, r
			f := scanOne(t, q.source())
			res := Weave(postgres.Profile{}, postgres.Frontend{}, pols, f)
			if len(res.Diags) != 0 {
				t.Fatalf("the weaver refuses a plain read: %+v\n%s", res.Diags, q)
			}
			got, want := relationDiags(t, q, pols, res.Query, cat), q.wantReports()
			if !slices.Equal(got, want) {
				t.Fatalf("with the real snapshot, enforcement reports %q, the model wants %q\n%s", got, want, q)
			}
			// Without the model: rows alone.
			for _, p := range q.pols {
				// A policy that does not cover select has no say here.
				if q.designatedName(p, m.rels[r].name) || !q.covers(p, dialect.StmtSelect) {
					continue
				}
				var protected uint16
				for j, rel := range m.rels {
					if !rel.view && q.designatedName(p, rel.name) {
						protected |= rows[j]
					}
				}
				refused := slices.Contains(got, "SQLETCH134 "+p.name)
				switch {
				case rows[r]&protected != 0 && !refused:
					t.Fatalf("LEAK: relation %d returns rows %016b of tables policy %s designates, and reading it is accepted\n%s", r, rows[r]&protected, p.name, q)
				case rows[r]&protected != 0:
					guarded++
				case refused:
					// No row of this relation shows the reason. Three
					// are known. A name stands for the relations of
					// every schema that carry it, so the reason can lie
					// with a namesake. The relation is a view over a
					// relation the policy designates by name (a
					// designated view is scoped only where the query
					// names it). Or the common row source is a
					// partitioned table, which holds no row yet.
					// Anything else is a refusal without a cause.
					explained := false
					for c, cand := range m.rels {
						if cand.name != m.rels[r].name {
							continue
						}
						reach := src[c]
						for d := range len(m.rels) {
							if deps[c]&(1<<d) == 0 {
								continue
							}
							reach |= src[d]
							explained = explained || q.designatedName(p, m.rels[d].name)
						}
						for j, rel := range m.rels {
							if !rel.view && q.designatedName(p, rel.name) && (src[j]&reach != 0 || rows[c]&rows[j] != 0) {
								explained = true
							}
						}
					}
					if !explained {
						t.Fatalf("relation %d is refused for policy %s, and neither rows nor names give a reason\n%s", r, p.name, q)
					}
					refusals++
				default:
					accepted++
				}
			}
		}
	}
	t.Logf("models %d (partitions %d, multiple inheritance %d, two schemas %d); reads of designated rows refused %d, refused for another reason %d, accepted %d",
		built, partitions, multi, twoSchemas, guarded, refusals, accepted)
	for _, c := range []struct {
		name      string
		got, want int
	}{
		{"models built", built, 100},
		{"models with partitions", partitions, 10},
		{"models with multiple inheritance", multi, 5},
		{"models with a name in two schemas", twoSchemas, 10},
		{"reads that return designated rows", guarded, 50},
		{"accepted reads", accepted, 50},
	} {
		if c.got < c.want {
			t.Errorf("%s: %d, want at least %d", c.name, c.got, c.want)
		}
	}
}

// buildModel replaces the schemas public and alt with the model and
// returns, per relation, the ids a read of it returns (bit i = table i's
// row).
func buildModel(t *testing.T, ctx context.Context, conn *pgx.Conn, m relModel) []uint16 {
	t.Helper()
	stmts := []string{
		"DROP SCHEMA IF EXISTS public CASCADE", "DROP SCHEMA IF EXISTS alt CASCADE",
		"CREATE SCHEMA public", "CREATE SCHEMA alt",
	}
	for _, s := range append(stmts, m.ddl()...) {
		if _, err := conn.Exec(ctx, s); err != nil {
			t.Fatalf("%s: %v\nmodel:\n%s", s, err, m)
		}
	}
	rows := make([]uint16, len(m.rels))
	for i := range m.rels {
		n := m.relName(i)
		res, err := conn.Query(ctx, `SELECT id FROM `+n.Schema+`."`+n.Name+`"`)
		if err != nil {
			t.Fatalf("read relation %d: %v\n%s", i, err, m)
		}
		for res.Next() {
			var id int64
			if err := res.Scan(&id); err != nil {
				t.Fatal(err)
			}
			if id >= 0 {
				rows[i] |= 1 << id
			}
		}
		if err := res.Err(); err != nil {
			t.Fatalf("read relation %d: %v\n%s", i, err, m)
		}
	}
	return rows
}
