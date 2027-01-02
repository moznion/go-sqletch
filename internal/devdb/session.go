package devdb

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"strings"

	gomysqlclient "github.com/go-mysql-org/go-mysql/client"
	"github.com/jackc/pgx/v5"
)

// SessionError signals that the dev database session has left the state
// in which its answers are about the project's statements and schema: a
// setting makes the server read the bytes of a statement as another
// statement, or another database is selected (SQLETCH208 at the CLI
// layer). The schema files run on the session that the oracle then
// describes on, so a SET or USE in one of them stays in effect.
// A MySQL sql_mode is a *SQLModeError.
type SessionError struct {
	Server  string // "PostgreSQL" or "MySQL"
	Setting string // as the server spells it: a setting, or SessionDatabase
	Value   string
	Want    string
	Why     string // what the value does
}

// SessionDatabase is the Setting of a session on another database.
const SessionDatabase = "DATABASE()"

func (e *SessionError) Error() string {
	return fmt.Sprintf("the %s dev database session has %s = %q, and sqletch needs %q: %s",
		e.Server, e.Setting, e.Value, e.Want, e.Why)
}

// postgresSession lists the settings under which PostgreSQL reads a
// statement differently. A setting that acts after the parse, or that only
// turns a statement into an error, is not one; nor is search_path, which
// resolves names and which a pg_dump file sets.
var postgresSession = []struct{ setting, want, why string }{
	{"standard_conforming_strings", "on", "a backslash then escapes the next character of a string, so the string can end at another quote than in the template"},
	{"transform_null_equals", "off", "x = NULL is then read as x IS NULL"},
	{"client_encoding", "UTF8", "sqletch sends UTF-8, and the server then reads the bytes as other characters"},
}

// checkPostgresSession is asked before the reset, because a database or a
// role can have its own defaults, and after the schema files.
func checkPostgresSession(ctx context.Context, conn *pgx.Conn) error {
	read := func(setting string) (v string, err error) {
		// Qualified: a schema file can have put its own functions first.
		// Not from pgx's statement cache: DISCARD ALL or DEALLOCATE ALL in
		// a schema file removes what the first check prepared.
		if err = conn.QueryRow(ctx, "SELECT pg_catalog.current_setting($1)", pgx.QueryExecModeExec, setting).Scan(&v); err != nil {
			err = fmt.Errorf("read the dev database session's %s: %w", setting, err)
		}
		return v, err
	}
	for _, s := range postgresSession {
		v, err := read(s.setting)
		if err != nil {
			return err
		}
		if v == s.want {
			continue
		}
		if s.setting == "client_encoding" {
			// The server's own encoding is where a session starts. Every
			// server encoding keeps ASCII bytes ASCII, so the tokens of a
			// statement are the same.
			own, err := read("server_encoding")
			if err != nil {
				return err
			}
			if v == own {
				continue
			}
		}
		return &SessionError{Server: "PostgreSQL", Setting: s.setting, Value: v, Want: s.want, Why: s.why}
	}
	return nil
}

// mysqlUnsafeCharsets lists the character sets in which a backslash can be
// the second byte of a character, so that it escapes nothing. In every
// other one that a client can use, ASCII bytes are ASCII and a statement
// has the same tokens; TestMySQLClientCharsets asks the server.
var mysqlUnsafeCharsets = []string{"big5", "cp932", "gb18030", "gbk", "sjis"}

// checkMySQLSession refuses a parse-changing sql_mode and a client
// character set of that list, and returns the selected database.
// It leaves the session in utf8mb4, as the connection started it: sqletch
// writes statements and reads answers in UTF-8, and a SET NAMES of a schema
// file is about that file's bytes. The three character sets are set
// together; the results' alone would return the name `é`, sent in a latin1
// session, as `Ã©`. acquireMySQL compares the database with
// the one before the schema files: the snapshot and every description
// read DATABASE().
func checkMySQLSession(conn *gomysqlclient.Conn) (database string, err error) {
	// First the answers of this check.
	if _, err := conn.Execute("SET character_set_results = utf8mb4"); err != nil {
		return "", fmt.Errorf("prepare the dev database session: %w", err)
	}
	if err := checkMySQLSQLMode(conn); err != nil {
		return "", err
	}
	r, err := conn.Execute("SELECT DATABASE(), @@SESSION.character_set_client")
	if err != nil {
		return "", fmt.Errorf("read the dev database session: %w", err)
	}
	defer r.Close()
	database, err1 := r.GetString(0, 0)
	charset, err2 := r.GetString(0, 1)
	if err := cmp.Or(err1, err2); err != nil {
		return "", fmt.Errorf("read the dev database session: %w", err)
	}
	// GetString aliases pooled buffers.
	database, charset = strings.Clone(database), strings.Clone(charset)
	if slices.Contains(mysqlUnsafeCharsets, charset) {
		return "", &SessionError{Server: "MySQL", Setting: "character_set_client", Value: charset, Want: "utf8mb4",
			Why: "a backslash is then the second byte of some characters, so a string can end at another quote than sqletch reads"}
	}
	if _, err := conn.Execute("SET NAMES utf8mb4"); err != nil {
		return "", fmt.Errorf("prepare the dev database session: %w", err)
	}
	return database, nil
}
