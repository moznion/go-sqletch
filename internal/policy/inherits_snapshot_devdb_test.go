//go:build devdb

package policy

import (
	"context"
	"reflect"
	"testing"
	"time"

	"github.com/moznion/go-sqletch/internal/cache"
	"github.com/moznion/go-sqletch/internal/devdb"
	"github.com/moznion/go-sqletch/internal/dialect/postgres"
)

// pg_inherits holds the edges between a partitioned index and the indexes
// of its partitions too. An index returns no rows, so the snapshot's
// inheritance record holds the edges between tables only: ordinary
// tables, partitioned tables and foreign tables.
//
// It runs in a container of its own: a foreign table needs an extension
// and a server, which are objects of the whole database.
func TestPolicyRelationCoverage_PostgresSnapshotLeavesIndexEdgesOut(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	conn, cleanup, err := devdb.Acquire(ctx, devdb.Config{})
	if err != nil {
		t.Fatalf("start a PostgreSQL container: %v", err)
	}
	defer cleanup()
	exec := func(stmts ...string) {
		t.Helper()
		for _, s := range stmts {
			if _, err := conn.Exec(ctx, s); err != nil {
				t.Fatalf("%s: %v", s, err)
			}
		}
	}
	snapshot := func() *cache.Catalog {
		t.Helper()
		cat, err := postgres.NewOracle(conn).Snapshot(ctx)
		if err != nil {
			t.Fatalf("snapshot: %v", err)
		}
		return cat
	}
	pub := func(name string) cache.RelName { return cache.RelName{Schema: "public", Name: name} }

	exec(
		"DROP SCHEMA IF EXISTS public CASCADE", "CREATE SCHEMA public",
		// A partitioned table with an index: each partition gets an index
		// that inherits from the parent's.
		"CREATE TABLE events (id bigint, tenant_id bigint) PARTITION BY LIST (id)",
		"CREATE INDEX events_tenant ON events (tenant_id)",
		"CREATE TABLE events_1 PARTITION OF events FOR VALUES IN (1)",
		// Ordinary and multiple inheritance.
		"CREATE TABLE logs (id bigint, tenant_id bigint)",
		"CREATE TABLE notes (id bigint, tenant_id bigint)",
		"CREATE TABLE logs_old () INHERITS (logs)",
		"CREATE TABLE logs_notes () INHERITS (logs, notes)",
		// A foreign table as a child.
		"CREATE EXTENSION IF NOT EXISTS postgres_fdw",
		"CREATE SERVER elsewhere FOREIGN DATA WRAPPER postgres_fdw",
		"CREATE FOREIGN TABLE logs_remote () INHERITS (logs) SERVER elsewhere",
	)
	// The engine does hold index edges for this schema: without them the
	// test would show nothing.
	var indexEdges int
	if err := conn.QueryRow(ctx, `SELECT count(*) FROM pg_inherits i JOIN pg_class c ON c.oid = i.inhrelid WHERE c.relkind IN ('i', 'I')`).Scan(&indexEdges); err != nil {
		t.Fatal(err)
	}
	if indexEdges == 0 {
		t.Fatal("pg_inherits holds no index edge for this schema")
	}

	cat := snapshot()
	want := []cache.Inherit{
		{Child: pub("events_1"), Parents: []cache.RelName{pub("events")}},
		{Child: pub("logs_notes"), Parents: []cache.RelName{pub("logs"), pub("notes")}},
		{Child: pub("logs_old"), Parents: []cache.RelName{pub("logs")}},
		{Child: pub("logs_remote"), Parents: []cache.RelName{pub("logs")}},
	}
	if !reflect.DeepEqual(cat.Inherits, want) {
		t.Errorf("the snapshot records\n%+v\nwant the edges between tables only\n%+v", cat.Inherits, want)
	}
	if cat.Inheritance != cache.InheritanceVersion {
		t.Errorf("Inheritance = %d, want %d", cat.Inheritance, cache.InheritanceVersion)
	}

	// No edge at all: the record still says that it was taken.
	exec("DROP SCHEMA public CASCADE", "CREATE SCHEMA public",
		"CREATE TABLE events (id bigint, tenant_id bigint) PARTITION BY LIST (id)",
		"CREATE INDEX events_tenant ON events (tenant_id)")
	cat = snapshot()
	if len(cat.Inherits) != 0 || cat.Inheritance != cache.InheritanceVersion {
		t.Errorf("without a child: Inherits = %+v, Inheritance = %d; want none and %d", cat.Inherits, cat.Inheritance, cache.InheritanceVersion)
	}
}
