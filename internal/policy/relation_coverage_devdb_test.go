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

	"github.com/moznion/go-sqletch/internal/cache"
	"github.com/moznion/go-sqletch/internal/devdb"
	"github.com/moznion/go-sqletch/internal/diagnostics"
	"github.com/moznion/go-sqletch/internal/dialect"
	"github.com/moznion/go-sqletch/internal/dialect/mysql"
	"github.com/moznion/go-sqletch/internal/dialect/postgres"
	"github.com/moznion/go-sqletch/internal/template"
)

// ddl writes the model as PostgreSQL DDL plus one row per table that can
// hold one: table i holds the row with id i.
func (m relModel) ddl() []string {
	if m.mysql {
		return m.mysqlDDL()
	}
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

// mixedRow is added to a row's id for its tenant_id on MySQL: read as an id,
// it shows that the relation gave the column another name.
const mixedRow = 100

// mysqlDDL is ddl for MySQL. Members exist before the MERGE table that
// lists them, and only MyISAM tables can be members.
func (m relModel) mysqlDDL() []string {
	ref := func(i int) string { return "`" + m.rels[i].name + "`" }
	cols := func(i int) string { return " (" + strings.Join(m.columns(i), " BIGINT, ") + " BIGINT) ENGINE=" }
	var tables, merges, views []string
	for i, r := range m.rels {
		switch {
		case r.view && len(r.reads) == 0:
			views = append(views, "CREATE VIEW "+ref(i)+" AS SELECT -1 AS id, 0 AS tenant_id")
		case r.view:
			var arms []string
			for _, d := range r.reads {
				arms = append(arms, "SELECT id, tenant_id FROM "+ref(d))
			}
			views = append(views, "CREATE VIEW "+ref(i)+" AS "+strings.Join(arms, " UNION ALL "))
		case r.kind == relMerge:
			stmt := "CREATE TABLE " + ref(i) + cols(i) + "MERGE"
			if members := m.members(i); len(members) > 0 {
				stmt += " UNION=(" + strings.Join(members, ", ") + ")"
			}
			merges = append(merges, stmt)
		default:
			tables = append(tables, "CREATE TABLE "+ref(i)+cols(i)+"MyISAM",
				fmt.Sprintf("INSERT INTO %s (id, tenant_id) VALUES (%d, %d)", ref(i), i, mixedRow+i))
		}
	}
	return slices.Concat(tables, merges, views)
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

	c := replayModels(t, engineModels(false, 160), func(m relModel) ([]uint16, []bool) { return buildModel(t, ctx, conn, m), nil },
		func() (*cache.Catalog, error) { return postgres.NewOracle(conn).Snapshot(ctx) })
	c.require(t, []countFloor{
		{"models built", c.built, 100},
		{"models with partitions", c.partitions, 10},
		{"models with multiple inheritance", c.multi, 5},
		{"models with a name in two schemas", c.twoSchemas, 10},
		{"reads that return designated rows", c.guarded, 50},
		{"accepted reads", c.accepted, 50},
	})
}

// TestPolicyRelationCoverage_MySQL is the same for MySQL, where MERGE
// tables return their members' rows. It also judges the answers of
// modelServer, from which the offline cases read their snapshot: both must
// give the model's closures. A container of its own, like the one above.
func TestPolicyRelationCoverage_MySQL(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()
	conn, cleanup, err := devdb.AcquireMySQL(ctx, devdb.Config{ServerVersion: "8.4"})
	if err != nil {
		t.Fatalf("start a MySQL container: %v", err)
	}
	defer cleanup()
	res, err := conn.Execute("SELECT DATABASE()")
	if err != nil {
		t.Fatal(err)
	}
	database, err := res.GetString(0, 0)
	if err != nil {
		t.Fatal(err)
	}
	database = strings.Clone(database) // GetString aliases pooled buffers
	res.Close()

	models := engineModels(true, 400)
	for i := range models {
		models[i].rels = slices.Clone(models[i].rels) // the fixed cases share one
		for j := range models[i].rels {
			models[i].rels[j].schema = database
		}
	}
	var created []string // of the model built before
	build := func(m relModel) ([]uint16, []bool) {
		stmts := created
		created = nil
		for _, r := range m.rels {
			kind := "TABLE"
			if r.view {
				kind = "VIEW"
			}
			created = append(created, "DROP "+kind+" `"+r.name+"`")
		}
		for _, s := range slices.Concat(stmts, m.ddl()) {
			if _, err := conn.Execute(s); err != nil {
				t.Fatalf("%s: %v\nmodel:\n%s", s, err, m)
			}
		}
		rows := make([]uint16, len(m.rels))
		mixed := make([]bool, len(m.rels))
		for i, r := range m.rels {
			res, err := conn.Execute("SELECT id FROM `" + r.name + "`")
			if err != nil {
				t.Fatalf("read relation %d: %v\n%s", i, err, m)
			}
			for k := range res.Values {
				id, err := res.GetInt(k, 0)
				if err != nil {
					t.Fatal(err)
				}
				if id >= mixedRow {
					mixed[i], id = true, id-mixedRow
				}
				if id >= 0 {
					rows[i] |= 1 << id
				}
			}
			res.Close()
		}
		return rows, mixed
	}
	c := replayModels(t, models, build, func() (*cache.Catalog, error) { return mysql.NewOracle(conn).Snapshot(ctx) })
	c.require(t, []countFloor{
		{"models built", c.built, 80},
		{"models with MERGE members", c.merge, 20},
		{"models with a shared member", c.sharedMember, 10},
		{"refused reads that mix columns", c.mixed, 5},
		{"reads that return designated rows", c.guarded, 30},
		{"accepted reads", c.accepted, 50},
	})
}

// engineModels are the fixed cases of one engine and, of n corpus inputs,
// those that decode to that engine.
func engineModels(mysql bool, n int) []relModel {
	var all, out []relModel
	for _, c := range fixedRelationCases() {
		all = append(all, c.m)
	}
	for _, data := range relationCorpus(n)[len(all):] {
		all = append(all, decodeRelModel(data))
	}
	for _, m := range all {
		if m.mysql == mysql {
			out = append(out, m)
		}
	}
	return out
}

type countFloor struct {
	name      string
	got, want int
}

// replayCounts is what a replay reached.
type replayCounts struct {
	built, guarded, refusals, accepted int
	partitions, multi, twoSchemas      int
	merge, sharedMember, mixed         int
}

func (c replayCounts) require(t *testing.T, floors []countFloor) {
	t.Helper()
	t.Logf("%+v", c)
	for _, f := range floors {
		if f.got < f.want {
			t.Errorf("%s: %d, want at least %d", f.name, f.got, f.want)
		}
	}
}

// replayModels builds each model on an engine and compares as
// TestPolicyRelationCoverage_Postgres describes. build returns, per
// relation, the ids a read of it returns (bit i = table i's row) and, on
// MySQL, whether a row came back with its columns under each other's names.
func replayModels(t *testing.T, models []relModel, build func(relModel) ([]uint16, []bool), snapshot func() (*cache.Catalog, error)) replayCounts {
	t.Helper()
	var n replayCounts
	for _, m := range models {
		// What only a hand-written catalog can hold is left out: an old
		// catalog and a view whose reads are unknown.
		m.age, m.optOut = ageCurrent, 0
		for i := range m.rels {
			m.rels[i].unknown = false
		}
		rows, mixed := build(m)
		n.built++
		s := m.shape()
		for _, c := range []struct {
			has   bool
			count *int
		}{{s.partition, &n.partitions}, {s.multipleInheritance, &n.multi}, {s.twoSchemas, &n.twoSchemas},
			{s.merge, &n.merge}, {s.sharedMember, &n.sharedMember}} {
			if c.has {
				*c.count++
			}
		}

		// The engine judges the model: rows.
		src := m.rowSources()
		deps, _ := m.viewDeps()
		holdsRow := func(i int) bool {
			return !m.rels[i].view && m.rels[i].kind != relPartitioned && m.rels[i].kind != relMerge
		}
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
				t.Fatalf("the engine returns rows %016b from relation %d, the model says %016b\n%s", rows[i], i, want, m)
			}
		}

		// The engine's catalog judges the snapshot.
		cat, err := snapshot()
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
			f := scanModel(t, q)
			res := Weave(m.profile(), m.frontend(), pols, f)
			if len(res.Diags) != 0 {
				t.Fatalf("the weaver refuses a plain read: %+v\n%s", res.Diags, q)
			}
			got, want := relationDiags(t, q, pols, res.Query, cat), q.wantReports()
			if !slices.Equal(got, want) {
				t.Fatalf("with the real snapshot, enforcement reports %q, the model wants %q\n%s", got, want, q)
			}
			// Without the model: rows alone.
			for _, p := range q.pols {
				refused := slices.Contains(got, "SQLETCH134 "+p.name)
				// A conjunct scopes the rows of a designated relation
				// unless the engine gives their columns other names.
				if mixed != nil && q.designatedName(p, m.rels[r].name) && q.covers(p, dialect.StmtSelect) {
					if refused != mixed[r] {
						t.Fatalf("LEAK or needless refusal: designated relation %d mixes columns: %v; refused for policy %s: %v\n%s", r, mixed[r], p.name, refused, q)
					}
					if refused {
						n.mixed++
					}
				}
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
				switch {
				case rows[r]&protected != 0 && !refused:
					t.Fatalf("LEAK: relation %d returns rows %016b of tables policy %s designates, and reading it is accepted\n%s", r, rows[r]&protected, p.name, q)
				case rows[r]&protected != 0:
					n.guarded++
				case refused:
					// No row of this relation shows the reason. Three
					// are known. A name stands for the relations of
					// every schema that carry it, so the reason can lie
					// with a namesake. The relation is a view over a
					// relation the policy designates by name (a
					// designated view is scoped only where the query
					// names it). Or the common row source is a
					// partitioned table, or a MERGE table
					// without members, which holds no row.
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
					n.refusals++
				default:
					n.accepted++
				}
			}
		}
	}
	return n
}

func scanModel(t *testing.T, m relModel) *template.QueryTemplate {
	t.Helper()
	f, diags := template.NewScanner(m.profile()).ScanFile("model.sql", []byte(m.source()))
	if diagnostics.HasErrors(diags) || len(f.Queries) != 1 {
		t.Fatalf("the model's template does not scan: %+v\n%s", diags, m)
	}
	return f.Queries[0]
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
