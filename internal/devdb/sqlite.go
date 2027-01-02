package devdb

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"

	sqlite3 "github.com/ncruces/go-sqlite3"
	"github.com/ncruces/go-sqlite3/ext/fts5"

	"github.com/moznion/go-sqletch/internal/dialect/sqlite"
)

// SQLiteFileAccessError reports a schema statement refused because it
// names a database file (ATTACH, VACUUM INTO, …): the SQLite engine
// runs in-process over the host filesystem, so repo-controlled DDL
// could otherwise create or overwrite files outside the project
// (security audit F15; SQLETCH322 at the CLI layer). Nothing was
// written: the statement is denied before SQLite opens the file.
type SQLiteFileAccessError struct {
	Input  int    // index into Config.SchemaSQL
	Pos    int    // byte offset of the refused statement within that input
	Action string // "ATTACH", "DETACH", "VACUUM", "PRAGMA <name>"
	Target string // the named file, when SQLite saw it as a literal
	// Temp: the statement creates Target in the temp schema, which the
	// snapshot does not show (sqlite.FileAccessError).
	Temp bool
	// File is the schema file path; devdb only sees SQL text, so the
	// caller that read the files fills it in.
	File string
}

func (e *SQLiteFileAccessError) Error() string {
	return fmt.Sprintf("schema input %d at byte %d: %s", e.Input, e.Pos,
		(&sqlite.FileAccessError{Action: e.Action, Target: e.Target, Temp: e.Temp}).Error())
}

// AcquireSQLite opens (or creates) the SQLite dev database — fully
// in-process, nothing external. DSN is a database file path; empty
// means a fresh file in a private temp directory. The database is
// disposable by contract: when SchemaSQL is non-empty, every table and
// view is dropped before the schema is applied.
func AcquireSQLite(ctx context.Context, cfg Config) (*sqlite3.Conn, func(), error) {
	if err := ctx.Err(); err != nil {
		return nil, func() {}, err
	}
	// The user-supplied-DSN guard reads the configuration only, so it
	// refuses before the engine opens the path: opening a path that
	// does not exist creates the file. `:memory:` holds no persistent
	// data — there is nothing to destroy and nothing of the developer's
	// to describe — and an empty DSN is the self-provisioned temp file;
	// both are exempt.
	if cfg.DSN != ":memory:" && cfg.guardReset() {
		return nil, func() {}, &DestructiveResetError{Server: "SQLite"}
	}
	removeDir := func() {}
	path := cfg.DSN
	if path == "" {
		dir, err := os.MkdirTemp("", "sqletch-sqlite-*")
		if err != nil {
			return nil, func() {}, err
		}
		removeDir = func() { _ = os.RemoveAll(dir) }
		path = filepath.Join(dir, "dev.sqlite")
	}

	// The driver runs a DSN's `_pragma` parameters inside Open: before
	// the restriction below. They are taken
	// out of the URI here and run further down, once both are in place.
	path, pragmas, err := splitDSNPragmas(path)
	if err != nil {
		removeDir()
		return nil, func() {}, fmt.Errorf("open SQLite dev database: %w", err)
	}
	conn, err := sqlite3.Open(path)
	if err != nil {
		removeDir()
		return nil, func() {}, fmt.Errorf("open SQLite dev database: %w", err)
	}
	closeAll := func() {
		_ = conn.Close()
		removeDir()
	}
	if err := fts5.Register(conn); err != nil {
		closeAll()
		return nil, func() {}, fmt.Errorf("register SQLite FTS5 extension: %w", err)
	}
	// Restrict BEFORE any repo-controlled SQL runs; the restriction
	// stays on the returned connection, which becomes the oracle's.
	guard, err := sqlite.Restrict(conn)
	if err != nil {
		closeAll()
		return nil, func() {}, err
	}

	if cfg.wantVersion() {
		actual, err := querySQLiteVersion(conn)
		if err != nil {
			closeAll()
			return nil, func() {}, err
		}
		if err := cfg.recordVersion(actual, "SQLite"); err != nil {
			closeAll()
			return nil, func() {}, err
		}
	}

	// A DSN pragma can write to the database (user_version,
	// journal_mode, …), so it runs only past the guard above.
	for _, p := range pragmas {
		if err := execDSNPragma(conn, guard, p); err != nil {
			closeAll()
			return nil, func() {}, fmt.Errorf("database.dsn _pragma=%s: %w", p, err)
		}
	}

	if hasSchema(cfg.SchemaSQL) {
		if err := resetSQLite(conn); err != nil {
			closeAll()
			return nil, func() {}, fmt.Errorf("reset dev database schema: %w", err)
		}
		for i, stmt := range cfg.SchemaSQL {
			if strings.TrimSpace(stmt) == "" {
				continue
			}
			if err := guard.Exec(stmt); err != nil {
				closeAll()
				if fae, ok := errors.AsType[*sqlite.FileAccessError](err); ok {
					return nil, func() {}, &SQLiteFileAccessError{Input: i, Pos: fae.Pos, Action: fae.Action, Target: fae.Target, Temp: fae.Temp}
				}
				return nil, func() {}, fmt.Errorf("apply schema input %d: %w", i, err)
			}
		}
	}
	return conn, closeAll, nil
}

// splitDSNPragmas takes the `_pragma` parameters out of a `file:` URI
// and returns them in order with the URI that is left. It reads the
// query the way the driver does (url.Parse, url.ParseQuery), so what it
// finds is what the driver would have run; a query the driver cannot
// parse is an error. A DSN without a `_pragma` is returned unchanged.
func splitDSNPragmas(dsn string) (string, []string, error) {
	if !strings.HasPrefix(dsn, "file:") {
		return dsn, nil, nil
	}
	u, err := url.Parse(dsn)
	if err != nil {
		return "", nil, err
	}
	q, err := url.ParseQuery(u.RawQuery)
	if err != nil {
		return "", nil, err
	}
	pragmas := q["_pragma"]
	if len(pragmas) == 0 {
		return dsn, nil, nil
	}
	// The other parameters keep their spelling.
	var rest []string
	for pair := range strings.SplitSeq(u.RawQuery, "&") {
		key, _, _ := strings.Cut(pair, "=")
		if k, err := url.QueryUnescape(key); err == nil && k == "_pragma" {
			continue
		}
		rest = append(rest, pair)
	}
	u.RawQuery = strings.Join(rest, "&")
	u.ForceQuery = false
	return u.String(), pragmas, nil
}

// execDSNPragma runs one `_pragma` value as exactly one PRAGMA
// statement on the restricted connection.
func execDSNPragma(conn *sqlite3.Conn, guard *sqlite.Guard, pragma string) error {
	stmt, tail, err := conn.Prepare("PRAGMA " + pragma)
	if err != nil {
		return guard.Refusal(err)
	}
	if stmt == nil {
		return errors.New("not a statement")
	}
	if strings.Trim(tail, " \t\r\n;") != "" {
		_ = stmt.Close()
		return errors.New("more than one statement")
	}
	for stmt.Step() {
	}
	err = stmt.Err()
	if cerr := stmt.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return guard.Refusal(err)
	}
	return nil
}

func querySQLiteVersion(conn *sqlite3.Conn) (string, error) {
	stmt, _, err := conn.Prepare("SELECT sqlite_version()")
	if err != nil {
		return "", err
	}
	defer func() { _ = stmt.Close() }()
	if !stmt.Step() {
		return "", fmt.Errorf("sqlite_version returned no row: %w", stmt.Err())
	}
	return stmt.ColumnText(0), nil
}

// resetSQLite drops every table and view in the main database.
func resetSQLite(conn *sqlite3.Conn) error {
	stmt, _, err := conn.Prepare(
		// The underscore is escaped: bare, it matches any character and
		// a table or view named sqliteX would survive the reset.
		`SELECT type, name FROM sqlite_master WHERE type IN ('table', 'view') AND name NOT LIKE 'sqlite\_%' ESCAPE '\'`)
	if err != nil {
		return err
	}
	type obj struct{ typ, name string }
	var objs []obj
	for stmt.Step() {
		objs = append(objs, obj{stmt.ColumnText(0), stmt.ColumnText(1)})
	}
	if err := stmt.Err(); err != nil {
		_ = stmt.Close()
		return err
	}
	if err := stmt.Close(); err != nil {
		return err
	}
	if len(objs) == 0 {
		return nil
	}
	if err := conn.Exec("PRAGMA foreign_keys = OFF"); err != nil {
		return err
	}
	for _, o := range objs {
		kind := "TABLE"
		if o.typ == "view" {
			kind = "VIEW"
		}
		quoted := `"` + strings.ReplaceAll(o.name, `"`, `""`) + `"`
		if err := conn.Exec("DROP " + kind + " IF EXISTS " + quoted); err != nil {
			return err
		}
	}
	return conn.Exec("PRAGMA foreign_keys = ON")
}
