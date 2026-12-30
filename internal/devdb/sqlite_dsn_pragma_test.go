package devdb

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"

	sqlite3 "github.com/ncruces/go-sqlite3"

	"github.com/moznion/go-sqletch/internal/dialect/sqlite"
)

// seedUserDB makes a database file that stands for a developer's own
// data: one table with a row, and user_version 7.
func seedUserDB(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "user.sqlite")
	conn, err := sqlite3.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := conn.Exec("CREATE TABLE keep (id INTEGER PRIMARY KEY); INSERT INTO keep VALUES (1); PRAGMA user_version = 7"); err != nil {
		t.Fatal(err)
	}
	if err := conn.Close(); err != nil {
		t.Fatal(err)
	}
	return path
}

func userVersion(t *testing.T, path string) int {
	t.Helper()
	conn, err := sqlite3.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()
	stmt, _, err := conn.Prepare("PRAGMA user_version")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = stmt.Close() }()
	if !stmt.Step() {
		t.Fatalf("no row: %v", stmt.Err())
	}
	return stmt.ColumnInt(0)
}

// A `_pragma` in the DSN is repo-controlled SQL. It must not reach a
// user-supplied database that the reset guard protects: ncruces runs it
// inside Open, before any check of ours, so the DSN's pragmas are taken
// out of the URI and run only once the guard has passed.
func TestAcquireSQLite_DSNPragmaWaitsForTheResetGuard(t *testing.T) {
	for _, tc := range []struct {
		name   string
		schema []string
	}{
		{"with a schema", []string{"CREATE TABLE t (id INTEGER PRIMARY KEY);"}},
		{"with an empty schema", []string{"  -- nothing\n"}},
		{"with no schema", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := seedUserDB(t)
			_, cleanup, err := AcquireSQLite(context.Background(), Config{
				DSN:       "file:" + path + "?mode=rwc&_pragma=user_version(1337)",
				SchemaSQL: tc.schema,
			})
			cleanup()
			if _, ok := errors.AsType[*DestructiveResetError](err); !ok {
				t.Fatalf("err %v, want *DestructiveResetError", err)
			}
			if got := userVersion(t, path); got != 7 {
				t.Fatalf("the refused run changed user_version to %d", got)
			}
		})
	}
}

// With --allow-destructive the pragmas run, in the DSN's order, before
// the schema is applied, and the other URI parameters keep working.
func TestAcquireSQLite_DSNPragmaRunsWhenAllowed(t *testing.T) {
	path := seedUserDB(t)
	conn, cleanup, err := AcquireSQLite(context.Background(), Config{
		DSN:              "file:" + path + "?_pragma=user_version(1)&mode=rw&_pragma=user_version%282%29",
		SchemaSQL:        []string{"CREATE TABLE t (id INTEGER PRIMARY KEY);"},
		AllowDestructive: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	_ = conn
	cleanup()
	if got := userVersion(t, path); got != 2 {
		t.Fatalf("user_version %d, want 2 (the second _pragma)", got)
	}

	// mode=ro is still honored: the URI's other parameters are kept.
	_, cleanup, err = AcquireSQLite(context.Background(), Config{
		DSN:              "file:" + path + "?mode=ro&_pragma=user_version(3)",
		AllowDestructive: true,
	})
	cleanup()
	if err == nil || !strings.Contains(err.Error(), "_pragma") {
		t.Fatalf("a writing pragma on a read-only database: err %v, want a _pragma error", err)
	}
	if got := userVersion(t, path); got != 2 {
		t.Fatalf("user_version %d after a read-only open", got)
	}
}

// A database sqletch provisions itself has no DSN, so nothing changes
// there; an in-memory DSN holds nothing a pragma could damage.
func TestAcquireSQLite_DSNPragmaInMemory(t *testing.T) {
	conn, cleanup, err := AcquireSQLite(context.Background(), Config{
		DSN:       ":memory:",
		SchemaSQL: []string{"CREATE TABLE t (id INTEGER PRIMARY KEY);"},
	})
	defer cleanup()
	if err != nil || conn == nil {
		t.Fatal(err)
	}
}

// The pragmas run on the restricted connection, so the directory
// pragmas the schema may not use are refused in the DSN too; and one
// _pragma is one statement.
func TestAcquireSQLite_DSNPragmaIsRestricted(t *testing.T) {
	dir := t.TempDir()
	for _, tc := range []struct {
		name, pragma string
		fileAccess   bool
	}{
		{"directory pragma", "temp_store_directory('" + dir + "')", true},
		{"second statement", "user_version(1)%3B%20DROP%20TABLE%20keep", false},
		{"not a pragma", "user_version 1", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := seedUserDB(t)
			_, cleanup, err := AcquireSQLite(context.Background(), Config{
				DSN:              "file:" + path + "?_pragma=" + tc.pragma,
				AllowDestructive: true,
			})
			cleanup()
			if err == nil || !strings.Contains(err.Error(), "_pragma") {
				t.Fatalf("err %v, want a _pragma error", err)
			}
			if _, ok := errors.AsType[*sqlite.FileAccessError](err); ok != tc.fileAccess {
				t.Fatalf("file-access refusal = %t, want %t (%v)", ok, tc.fileAccess, err)
			}
			conn, err := sqlite3.Open(path)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = conn.Close() }()
			if err := conn.Exec("SELECT id FROM keep"); err != nil {
				t.Fatalf("the user's table is gone: %v", err)
			}
		})
	}
}

func TestSplitDSNPragmas(t *testing.T) {
	for _, tc := range []struct {
		dsn, want string
		pragmas   []string
		wantErr   bool
	}{
		{"dev.sqlite", "dev.sqlite", nil, false},
		{":memory:", ":memory:", nil, false},
		// Untouched byte for byte when it carries no _pragma.
		{"file:a%20b.db?mode=rwc&x=%41", "file:a%20b.db?mode=rwc&x=%41", nil, false},
		{"file:dev.db?mode=rwc&_pragma=busy_timeout(1000)", "file:dev.db?mode=rwc", []string{"busy_timeout(1000)"}, false},
		{"file:dev.db?_pragma=a&_pragma=b%3D1&cache=shared", "file:dev.db?cache=shared", []string{"a", "b=1"}, false},
		{"file:///abs/dev.db?_pragma=a", "file:///abs/dev.db", []string{"a"}, false},
		// The key is compared after decoding, as the driver does.
		{"file:dev.db?%5Fpragma=a", "file:dev.db", []string{"a"}, false},
		{"file:dev.db?_pragma=a#frag", "file:dev.db#frag", []string{"a"}, false},
		// What the driver cannot parse is refused, never passed on.
		{"file:dev.db?_pragma=a;b", "", nil, true},
		{"file:dev.db?_pragma=%zz", "", nil, true},
	} {
		got, pragmas, err := splitDSNPragmas(tc.dsn)
		if (err != nil) != tc.wantErr {
			t.Errorf("%q: err %v, wantErr %t", tc.dsn, err, tc.wantErr)
			continue
		}
		if err != nil {
			continue
		}
		if got != tc.want || strings.Join(pragmas, "|") != strings.Join(tc.pragmas, "|") {
			t.Errorf("%q: got %q %q, want %q %q", tc.dsn, got, pragmas, tc.want, tc.pragmas)
		}
	}
}
