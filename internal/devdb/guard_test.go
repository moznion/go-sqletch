package devdb

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"net"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"

	sqlite3 "github.com/ncruces/go-sqlite3"
)

// The destructive-reset guard (H1) is fully exercisable in-process via
// the SQLite backend — no Docker, no container — so the whole
// connect → refuse-or-reset path runs in a plain `go test`.

func TestGuardReset(t *testing.T) {
	for _, tc := range []struct {
		name             string
		dsn              string
		allowDestructive bool
		want             bool
	}{
		{"self-provisioned resets", "", false, false},
		{"self-provisioned resets even with flag", "", true, false},
		{"user dsn refused by default", "/tmp/dev.sqlite", false, true},
		{"user dsn allowed by flag", "/tmp/dev.sqlite", true, false},
	} {
		got := Config{DSN: tc.dsn, AllowDestructive: tc.allowDestructive}.guardReset()
		if got != tc.want {
			t.Errorf("%s: guardReset() = %v, want %v", tc.name, got, tc.want)
		}
	}
}

// seedSQLite creates a file database holding a `keep` table with one row
// — data a reset would destroy — and returns its path.
func seedSQLite(t *testing.T, path string) {
	t.Helper()
	conn, err := sqlite3.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()
	if err := conn.Exec("CREATE TABLE keep (id INTEGER PRIMARY KEY); INSERT INTO keep (id) VALUES (1)"); err != nil {
		t.Fatal(err)
	}
}

func sqliteHasTable(t *testing.T, path, name string) bool {
	t.Helper()
	conn, err := sqlite3.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()
	stmt, _, err := conn.Prepare("SELECT 1 FROM sqlite_master WHERE type = 'table' AND name = ?")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = stmt.Close() }()
	if err := stmt.BindText(1, name); err != nil {
		t.Fatal(err)
	}
	return stmt.Step()
}

// A user-supplied DSN must NOT be wiped without --allow-destructive: the
// clone-and-run guard. The refusal is *DestructiveResetError and the
// pre-existing data survives untouched.
func TestAcquireSQLite_UserDSNRefusedByDefault(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "dev.sqlite")
	seedSQLite(t, path)

	_, cleanup, err := AcquireSQLite(context.Background(), Config{
		DSN:       path,
		SchemaSQL: []string{"CREATE TABLE users (id INTEGER PRIMARY KEY)"},
	})
	cleanup()

	var dre *DestructiveResetError
	if !errors.As(err, &dre) {
		t.Fatalf("want *DestructiveResetError, got %v", err)
	}
	if dre.Server != "SQLite" {
		t.Errorf("Server = %q, want SQLite", dre.Server)
	}
	if !sqliteHasTable(t, path, "keep") {
		t.Error("pre-existing data was destroyed despite the refusal")
	}
	if sqliteHasTable(t, path, "users") {
		t.Error("schema was applied despite the refusal")
	}
}

// With the explicit opt-in the reset proceeds: the pre-existing table is
// dropped and the configured schema is applied.
func TestAcquireSQLite_UserDSNAllowedByFlag(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "dev.sqlite")
	seedSQLite(t, path)

	_, cleanup, err := AcquireSQLite(context.Background(), Config{
		DSN:              path,
		SchemaSQL:        []string{"CREATE TABLE users (id INTEGER PRIMARY KEY)"},
		AllowDestructive: true,
	})
	defer cleanup()
	if err != nil {
		t.Fatalf("AcquireSQLite with --allow-destructive: %v", err)
	}
	if sqliteHasTable(t, path, "keep") {
		t.Error("reset did not drop the pre-existing table")
	}
	if !sqliteHasTable(t, path, "users") {
		t.Error("schema was not applied")
	}
}

// A self-provisioned database (empty DSN → a fresh temp file) always
// resets: sqletch created it, so there is nothing of the user's to lose.
func TestAcquireSQLite_SelfProvisionedResets(t *testing.T) {
	conn, cleanup, err := AcquireSQLite(context.Background(), Config{
		SchemaSQL: []string{"CREATE TABLE users (id INTEGER PRIMARY KEY)"},
	})
	defer cleanup()
	if err != nil {
		t.Fatalf("self-provisioned AcquireSQLite: %v", err)
	}
	if conn == nil {
		t.Fatal("nil connection")
	}
}

// `:memory:` holds no persistent data, so it is exempt from the guard —
// gating it would break a common in-memory dev workflow for no safety
// gain.
func TestAcquireSQLite_MemoryExemptFromGuard(t *testing.T) {
	conn, cleanup, err := AcquireSQLite(context.Background(), Config{
		DSN:       ":memory:",
		SchemaSQL: []string{"CREATE TABLE users (id INTEGER PRIMARY KEY)"},
	})
	defer cleanup()
	if err != nil {
		t.Fatalf(":memory: must not be gated: %v", err)
	}
	if conn == nil {
		t.Fatal("nil connection")
	}
}

// The guard does not depend on the schema: schema files that hold no
// statement reset nothing, but the run would still describe queries
// against whatever the database contains and record its tables in the
// committed catalog. A user-supplied DSN is refused all the same.
func TestAcquireSQLite_UserDSNRefusedWithoutSchema(t *testing.T) {
	for name, schema := range map[string][]string{
		"no input":         nil,
		"empty input":      {""},
		"whitespace input": {" \n\t", ""},
	} {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "dev.sqlite")
			seedSQLite(t, path)

			conn, cleanup, err := AcquireSQLite(context.Background(), Config{DSN: path, SchemaSQL: schema})
			cleanup()

			var dre *DestructiveResetError
			if !errors.As(err, &dre) {
				t.Fatalf("want *DestructiveResetError, got %v (conn %v)", err, conn)
			}
			if dre.Server != "SQLite" {
				t.Errorf("Server = %q, want SQLite", dre.Server)
			}
			if !sqliteHasTable(t, path, "keep") {
				t.Error("pre-existing data was destroyed despite the refusal")
			}
		})
	}
}

// With the opt-in and no statement to apply, the database is used as it
// is: nothing is reset.
func TestAcquireSQLite_UserDSNWithoutSchemaAllowedByFlag(t *testing.T) {
	path := filepath.Join(t.TempDir(), "dev.sqlite")
	seedSQLite(t, path)

	conn, cleanup, err := AcquireSQLite(context.Background(), Config{DSN: path, AllowDestructive: true})
	defer cleanup()
	if err != nil || conn == nil {
		t.Fatalf("AcquireSQLite with --allow-destructive: %v", err)
	}
	if !sqliteHasTable(t, path, "keep") {
		t.Error("a run without schema statements must not reset the database")
	}
}

func TestAcquireSQLite_MemoryExemptWithoutSchema(t *testing.T) {
	conn, cleanup, err := AcquireSQLite(context.Background(), Config{DSN: ":memory:"})
	defer cleanup()
	if err != nil || conn == nil {
		t.Fatalf(":memory: must not be gated: %v", err)
	}
}

// dialCounter listens on loopback and counts the connections it is
// offered: the server's own account of whether sqletch dialed.
func dialCounter(t *testing.T) (addr *net.TCPAddr, dials *atomic.Int32) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	dials = new(atomic.Int32)
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			dials.Add(1)
			_ = c.Close()
		}
	}()
	return ln.Addr().(*net.TCPAddr), dials
}

// On the server dialects the refusal comes before the dial: without the
// opt-in nothing of a user-supplied DSN is used, so no ambient password
// is offered to the server it names. With and without schema statements.
func TestAcquire_UserDSNRefusedBeforeDial(t *testing.T) {
	for name, schema := range map[string][]string{
		"schema":    {"CREATE TABLE users (id int)"},
		"no schema": {""},
	} {
		t.Run("PostgreSQL/"+name, func(t *testing.T) {
			addr, dials := dialCounter(t)
			dsn := fmt.Sprintf("postgres://dev@127.0.0.1:%d/app?sslmode=disable&connect_timeout=2", addr.Port)
			_, cleanup, err := Acquire(context.Background(), Config{DSN: dsn, SchemaSQL: schema})
			cleanup()
			var dre *DestructiveResetError
			if !errors.As(err, &dre) || dre.Server != "PostgreSQL" {
				t.Fatalf("want *DestructiveResetError for PostgreSQL, got %v", err)
			}
			if n := dials.Load(); n != 0 {
				t.Errorf("the refused DSN was dialed %d time(s)", n)
			}
		})
		t.Run("MySQL/"+name, func(t *testing.T) {
			addr, dials := dialCounter(t)
			dsn := fmt.Sprintf("dev:pw@tcp(127.0.0.1:%d)/app", addr.Port)
			_, cleanup, err := AcquireMySQL(context.Background(), Config{DSN: dsn, SchemaSQL: schema})
			cleanup()
			var dre *DestructiveResetError
			if !errors.As(err, &dre) || dre.Server != "MySQL" {
				t.Fatalf("want *DestructiveResetError for MySQL, got %v", err)
			}
			if n := dials.Load(); n != 0 {
				t.Errorf("the refused DSN was dialed %d time(s)", n)
			}
		})
	}
}

// The guard decides from the configuration alone, so it must refuse
// before the engine opens the path: opening creates the file.
func TestAcquireSQLite_RefusalCreatesNoFile(t *testing.T) {
	for _, schema := range [][]string{{"CREATE TABLE users (id INTEGER PRIMARY KEY)"}, nil} {
		path := filepath.Join(t.TempDir(), "absent.sqlite")
		conn, cleanup, err := AcquireSQLite(context.Background(), Config{DSN: path, SchemaSQL: schema})
		cleanup()
		if conn != nil {
			t.Fatalf("schema %v: got a connection despite the refusal", schema)
		}
		var dre *DestructiveResetError
		if !errors.As(err, &dre) {
			t.Fatalf("schema %v: want *DestructiveResetError, got %v", schema, err)
		}
		if _, statErr := os.Stat(path); !errors.Is(statErr, fs.ErrNotExist) {
			t.Errorf("schema %v: the refused acquisition left a file behind (stat: %v)", schema, statErr)
		}
	}
}
