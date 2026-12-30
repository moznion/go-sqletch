//go:build devdb

package e2e_test

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	sqldriver "github.com/go-sql-driver/mysql"

	"github.com/moznion/go-sqletch/internal/cli"
	"github.com/moznion/go-sqletch/internal/devdb"
	"github.com/moznion/go-sqletch/internal/diagnostics"
	sqletchruntime "github.com/moznion/go-sqletch/runtime"
)

// mysql84Modes classifies every sql_mode of MySQL 8.4 (the manual's
// "Full List of SQL Modes"): true = it changes how the server parses a
// statement, so runtime.MySQLParseModes lists it. ANSI and TRADITIONAL
// are combinations and are judged by what the server reports for them.
var mysql84Modes = map[string]bool{
	"ALLOW_INVALID_DATES":        false,
	"ANSI_QUOTES":                true,
	"ERROR_FOR_DIVISION_BY_ZERO": false,
	"HIGH_NOT_PRECEDENCE":        true,
	"IGNORE_SPACE":               true,
	"NO_AUTO_VALUE_ON_ZERO":      false,
	"NO_BACKSLASH_ESCAPES":       true,
	"NO_DIR_IN_CREATE":           false,
	"NO_ENGINE_SUBSTITUTION":     false,
	"NO_UNSIGNED_SUBTRACTION":    false,
	"NO_ZERO_DATE":               false,
	"NO_ZERO_IN_DATE":            false,
	"ONLY_FULL_GROUP_BY":         false,
	"PAD_CHAR_TO_FULL_LENGTH":    false,
	"PIPES_AS_CONCAT":            true,
	"REAL_AS_FLOAT":              true,
	"STRICT_ALL_TABLES":          false,
	"STRICT_TRANS_TABLES":        false,
	"TIME_TRUNCATE_FRACTIONAL":   false,
}

// sqlModeEvidence holds, per listed mode, one statement the server
// answers differently with the mode than without it. The statements are
// plain text, as a generated query sends them: tenant 1 owns row 1,
// tenant 2 rows 2 and 3.
var sqlModeEvidence = []struct {
	mode    string
	stmt    string
	base    [][]string // default sql_mode: the statement sqletch verified
	changed [][]string // the same bytes with the mode
}{
	{
		// "body" is a string by default and the column with ANSI_QUOTES.
		mode:    "ANSI_QUOTES",
		stmt:    `SELECT "body" AS v FROM notes WHERE tenant_id = 1`,
		base:    [][]string{{"body"}},
		changed: [][]string{{"mine"}},
	},
	{
		// By default \' is an escaped quote and the string runs to the
		// last quote. With the mode the string ends at \', so OR 1=1
		// joins the statement, beside the tenant conjunct: every
		// tenant's rows come back.
		mode:    "NO_BACKSLASH_ESCAPES",
		stmt:    `SELECT id FROM notes WHERE tenant_id = 1 AND body = 'a\' OR 1=1 -- ' ORDER BY id`,
		base:    nil,
		changed: [][]string{{"1"}, {"2"}, {"3"}},
	},
	{
		// (tenant_id OR 0) is 1; tenant_id concatenated with 0 is '20'.
		mode:    "PIPES_AS_CONCAT",
		stmt:    `SELECT tenant_id || 0 AS v FROM notes WHERE id = 2`,
		base:    [][]string{{"1"}},
		changed: [][]string{{"20"}},
	},
	{
		// NOT (id BETWEEN 2 AND 3) keeps row 1; (NOT id) BETWEEN 2 AND 3
		// keeps nothing.
		mode:    "HIGH_NOT_PRECEDENCE",
		stmt:    `SELECT id FROM notes WHERE NOT id BETWEEN 2 AND 3 ORDER BY id`,
		base:    [][]string{{"1"}},
		changed: nil,
	},
	{
		// The schema has a stored function named count. With a space
		// before the parenthesis the default mode calls it, once per
		// row; IGNORE_SPACE reads the built-in aggregate.
		mode:    "IGNORE_SPACE",
		stmt:    `SELECT count (id) AS v FROM notes ORDER BY 1`,
		base:    [][]string{{"101"}, {"102"}, {"103"}},
		changed: [][]string{{"3"}},
	},
	{
		// The parser reads the type name REAL as DOUBLE by default and
		// as FLOAT with the mode: another column type, another value.
		mode:    "REAL_AS_FLOAT",
		stmt:    `SELECT CAST(0.1234567890123 AS REAL) AS v`,
		base:    [][]string{{"0.1234567890123"}},
		changed: [][]string{{"0.123457"}},
	},
}

// TestMySQLSQLModeChangesMeaning is the evidence for
// runtime.MySQLParseModes and the test of the check against a real
// MySQL 8.4: the default session passes; each listed mode is refused
// with runtime.ErrMySQLSQLMode and really changes what a statement
// means; every other mode passes; and a dev database whose sessions
// start with a listed mode is refused at generate time (SQLETCH206).
//
// It always starts its own container: it needs root (a stored function,
// SET GLOBAL), and changing a shared server's global sql_mode would
// break the tests running beside it.
func TestMySQLSQLModeChangesMeaning(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Minute)
	defer cancel()

	dsn, cleanup, err := devdb.AcquireMySQLDSN(ctx, devdb.Config{ServerVersion: "8.4"})
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()

	// The container's root password is the user's (testcontainers).
	parsed, err := sqldriver.ParseDSN(dsn)
	if err != nil {
		t.Fatal(err)
	}
	parsed.User = "root"
	db, err := sql.Open("mysql", parsed.FormatDSN())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()

	for _, stmt := range []string{
		"CREATE TABLE notes (id INT PRIMARY KEY, tenant_id INT NOT NULL, body VARCHAR(40) NOT NULL)",
		"INSERT INTO notes VALUES (1, 1, 'mine'), (2, 2, 'theirs'), (3, 2, 'theirs too')",
		"CREATE FUNCTION `count` (x INT) RETURNS INT DETERMINISTIC RETURN x + 100",
	} {
		if _, err := db.ExecContext(ctx, stmt); err != nil {
			t.Fatalf("%s: %v", stmt, err)
		}
	}

	// session returns a connection of its own in the server's default
	// sql_mode, with extra modes added.
	session := func(t *testing.T, add ...string) *sql.Conn {
		t.Helper()
		conn, err := db.Conn(ctx)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			// Never hand a changed session back to the pool.
			_ = conn.Raw(func(any) error { return errors.New("discard") })
			_ = conn.Close()
		})
		if _, err := conn.ExecContext(ctx, "SET SESSION sql_mode = DEFAULT"); err != nil {
			t.Fatal(err)
		}
		for _, m := range add {
			if _, err := conn.ExecContext(ctx, "SET SESSION sql_mode = CONCAT(@@SESSION.sql_mode, ',', ?)", m); err != nil {
				t.Fatalf("add %s: %v", m, err)
			}
		}
		return conn
	}
	check := func(conn *sql.Conn) error {
		return sqletchruntime.CheckMySQLSQLMode(conn.QueryRowContext(ctx, sqletchruntime.MySQLSQLModeQuery))
	}
	rowsOf := func(t *testing.T, conn *sql.Conn, stmt string) [][]string {
		t.Helper()
		rows, err := conn.QueryContext(ctx, stmt)
		if err != nil {
			t.Fatalf("%s: %v", stmt, err)
		}
		defer func() { _ = rows.Close() }()
		var out [][]string
		for rows.Next() {
			var v string
			if err := rows.Scan(&v); err != nil {
				t.Fatal(err)
			}
			out = append(out, []string{v})
		}
		if err := rows.Err(); err != nil {
			t.Fatal(err)
		}
		return out
	}

	t.Run("default session passes", func(t *testing.T) {
		conn := session(t)
		var mode string
		if err := conn.QueryRowContext(ctx, sqletchruntime.MySQLSQLModeQuery).Scan(&mode); err != nil {
			t.Fatal(err)
		}
		if want := "ONLY_FULL_GROUP_BY,STRICT_TRANS_TABLES,NO_ZERO_IN_DATE,NO_ZERO_DATE,ERROR_FOR_DIVISION_BY_ZERO,NO_ENGINE_SUBSTITUTION"; mode != want {
			t.Errorf("default sql_mode = %q, want %q", mode, want)
		}
		if err := check(conn); err != nil {
			t.Errorf("default session refused: %v", err)
		}
	})

	t.Run("the list is the parse-changing modes of 8.4", func(t *testing.T) {
		var want []string
		for m, listed := range mysql84Modes {
			if listed {
				want = append(want, m)
			}
		}
		slices.Sort(want)
		got := sqletchruntime.MySQLParseModes()
		slices.Sort(got)
		if !slices.Equal(got, want) {
			t.Errorf("MySQLParseModes() = %v, want %v", got, want)
		}
		var evidenced []string
		for _, e := range sqlModeEvidence {
			evidenced = append(evidenced, e.mode)
		}
		slices.Sort(evidenced)
		if !slices.Equal(evidenced, want) {
			t.Errorf("evidence covers %v, want one example per listed mode %v", evidenced, want)
		}
	})

	for _, e := range sqlModeEvidence {
		t.Run(e.mode, func(t *testing.T) {
			base := session(t)
			if got := rowsOf(t, base, e.stmt); !reflect.DeepEqual(got, e.base) {
				t.Errorf("default sql_mode: %s = %v, want %v", e.stmt, got, e.base)
			}
			conn := session(t, e.mode)
			if got := rowsOf(t, conn, e.stmt); !reflect.DeepEqual(got, e.changed) {
				t.Errorf("with %s: %s = %v, want %v", e.mode, e.stmt, got, e.changed)
			}
			err := check(conn)
			if !errors.Is(err, sqletchruntime.ErrMySQLSQLMode) {
				t.Fatalf("session with %s: err = %v, want ErrMySQLSQLMode", e.mode, err)
			}
			if !strings.HasSuffix(err.Error(), ": "+e.mode) {
				t.Errorf("refusal %q must name %s and nothing else", err, e.mode)
			}
			// The mode alone, without the default modes beside it.
			only := session(t)
			if _, err := only.ExecContext(ctx, "SET SESSION sql_mode = ?", e.mode); err != nil {
				t.Fatal(err)
			}
			if err := check(only); !errors.Is(err, sqletchruntime.ErrMySQLSQLMode) {
				t.Errorf("session with only %s: err = %v, want ErrMySQLSQLMode", e.mode, err)
			}
		})
	}

	t.Run("unlisted modes pass", func(t *testing.T) {
		for m, listed := range mysql84Modes {
			if listed {
				continue
			}
			conn := session(t, m)
			var mode string
			if err := conn.QueryRowContext(ctx, sqletchruntime.MySQLSQLModeQuery).Scan(&mode); err != nil {
				t.Fatal(err)
			}
			if !slices.Contains(strings.Split(mode, ","), m) {
				t.Errorf("server did not take %s: %q", m, mode)
			}
			if err := check(conn); err != nil {
				t.Errorf("session with %s refused: %v", m, err)
			}
		}
		empty := session(t)
		if _, err := empty.ExecContext(ctx, "SET SESSION sql_mode = ''"); err != nil {
			t.Fatal(err)
		}
		if err := check(empty); err != nil {
			t.Errorf("empty sql_mode refused: %v", err)
		}
	})

	t.Run("combination modes are reported as their members", func(t *testing.T) {
		ansi := session(t)
		if _, err := ansi.ExecContext(ctx, "SET SESSION sql_mode = 'ANSI'"); err != nil {
			t.Fatal(err)
		}
		err := check(ansi)
		if !errors.Is(err, sqletchruntime.ErrMySQLSQLMode) {
			t.Fatalf("ANSI: err = %v, want ErrMySQLSQLMode", err)
		}
		if !strings.HasSuffix(err.Error(), ": ANSI_QUOTES, PIPES_AS_CONCAT, IGNORE_SPACE, REAL_AS_FLOAT") {
			t.Errorf("ANSI refusal %q must name its four listed members", err)
		}
		trad := session(t)
		if _, err := trad.ExecContext(ctx, "SET SESSION sql_mode = 'TRADITIONAL'"); err != nil {
			t.Fatal(err)
		}
		if err := check(trad); err != nil {
			t.Errorf("TRADITIONAL has no listed member, refused: %v", err)
		}
	})

	// The manual's rule for a pool: sql_mode in the go-sql-driver DSN is
	// set on every new connection, so one check stands for all of them.
	t.Run("sql_mode in the DSN reaches every pooled connection", func(t *testing.T) {
		open := func(mode string) *sql.DB {
			cfg := parsed.Clone()
			cfg.Params = map[string]string{"sql_mode": "'" + mode + "'"}
			pool, err := sql.Open("mysql", cfg.FormatDSN())
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = pool.Close() })
			return pool
		}
		good := open("STRICT_TRANS_TABLES,NO_ENGINE_SUBSTITUTION")
		bad := open("STRICT_TRANS_TABLES,PIPES_AS_CONCAT")
		for _, c := range []struct {
			pool *sql.DB
			want error
		}{{good, nil}, {bad, sqletchruntime.ErrMySQLSQLMode}} {
			var conns []*sql.Conn
			for range 3 { // three distinct connections, held open
				conn, err := c.pool.Conn(ctx)
				if err != nil {
					t.Fatal(err)
				}
				conns = append(conns, conn)
				if err := check(conn); !errors.Is(err, c.want) {
					t.Errorf("err = %v, want %v", err, c.want)
				}
			}
			for _, conn := range conns {
				_ = conn.Close()
			}
		}
	})

	// Last: it changes the server's global sql_mode.
	t.Run("generate time refuses a dev database session with a listed mode", func(t *testing.T) {
		dir := t.TempDir()
		writeFile(t, dir, "db/schema.sql", "CREATE TABLE users (id BIGINT PRIMARY KEY, email VARCHAR(64) NOT NULL);\n")
		writeFile(t, dir, "queries/q.sql", "-- name: GetUser :one\n-- @param id: bigint\nSELECT u.id, u.email FROM users AS u WHERE u.id = :id;\n")
		writeFile(t, dir, "sqletch.yaml", `version: 1
dialect: mysql
server_version: "8.4"
database:
  dsn: `+dsn+`
schema:
  files: [db/schema.sql]
targets:
  - queries: [queries/*.sql]
    output:
      package: gen
      path: gen
cache:
  path: .sqletch/cache
`)
		configPath := filepath.Join(dir, "sqletch.yaml")
		opts := cli.RunOptions{AllowDestructive: true}

		if _, err := db.ExecContext(ctx, "SET GLOBAL sql_mode = CONCAT(@@GLOBAL.sql_mode, ',ANSI_QUOTES,PIPES_AS_CONCAT')"); err != nil {
			t.Fatal(err)
		}
		var out, errW bytes.Buffer
		code := cli.Check(ctx, configPath, false, false, opts, &out, &errW)
		if code != cli.ExitDiagnostics {
			t.Fatalf("check against a dev database with ANSI_QUOTES: exit %d, want %d\n%s%s",
				code, cli.ExitDiagnostics, out.String(), errW.String())
		}
		if !strings.Contains(errW.String(), string(diagnostics.CodeDevSQLMode)) ||
			!strings.Contains(errW.String(), "ANSI_QUOTES, PIPES_AS_CONCAT") {
			t.Errorf("want %s naming both modes in output:\n%s", diagnostics.CodeDevSQLMode, errW.String())
		}
		// Refused before the reset: the tables of this test are still there.
		var n int
		if err := db.QueryRowContext(ctx, "SELECT COUNT(*) FROM notes").Scan(&n); err != nil || n != 3 {
			t.Errorf("the refusal must come before the schema reset: n=%d err=%v", n, err)
		}

		if _, err := db.ExecContext(ctx, "SET GLOBAL sql_mode = DEFAULT"); err != nil {
			t.Fatal(err)
		}
		out.Reset()
		errW.Reset()
		if code := cli.Generate(ctx, configPath, false, opts, &out, &errW); code != cli.ExitOK {
			t.Fatalf("generate against the default sql_mode: exit %d\n%s%s", code, out.String(), errW.String())
		}

		// The schema files run on the connection that then describes the
		// queries: a mode a schema statement sets is refused as well,
		// before anything is described under it.
		writeFile(t, dir, "db/schema.sql", "SET SESSION sql_mode = CONCAT(@@SESSION.sql_mode, ',PIPES_AS_CONCAT');\n"+
			"CREATE TABLE users (id BIGINT PRIMARY KEY, email VARCHAR(64) NOT NULL);\n")
		writeFile(t, dir, "queries/q.sql", "-- name: GetUser :one\n-- @param id: bigint\nSELECT u.id, u.email || u.email AS twice FROM users AS u WHERE u.id = :id;\n")
		out.Reset()
		errW.Reset()
		code = cli.Generate(ctx, configPath, false, opts, &out, &errW)
		if code != cli.ExitDiagnostics {
			t.Fatalf("generate with a schema file that sets PIPES_AS_CONCAT: exit %d, want %d\n%s%s",
				code, cli.ExitDiagnostics, out.String(), errW.String())
		}
		if !strings.Contains(errW.String(), string(diagnostics.CodeDevSQLMode)) ||
			!strings.Contains(errW.String(), "PIPES_AS_CONCAT") {
			t.Errorf("want %s naming PIPES_AS_CONCAT in output:\n%s", diagnostics.CodeDevSQLMode, errW.String())
		}
	})
}
