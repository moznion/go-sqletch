package runtime

import (
	"errors"
	"fmt"
	"strings"
)

// MySQLSQLModeQuery is the statement the generated CheckSQLMode method
// sends: the sql_mode of the one session it runs on.
const MySQLSQLModeQuery = "SELECT @@SESSION.sql_mode"

// ErrMySQLSQLMode reports a MySQL session whose sql_mode holds a mode
// under which the server parses a statement differently from the way
// sqletch read it when it verified the query (see
// [MySQLParseModes]).
var ErrMySQLSQLMode = errors.New("sqletch: MySQL session sql_mode changes how the server parses the generated statements")

// mysqlParseModes is the closed list behind [MySQLParseModes]. Each
// entry is pinned by an executed example against a real server
// (TestMySQLSQLModeChangesMeaning).
var mysqlParseModes = [...]string{
	"ANSI_QUOTES",          // "..." is an identifier, not a string
	"NO_BACKSLASH_ESCAPES", // a backslash no longer escapes: a string ends elsewhere
	"PIPES_AS_CONCAT",      // || is string concatenation, not OR
	"HIGH_NOT_PRECEDENCE",  // NOT binds like !, above comparison and BETWEEN
	"IGNORE_SPACE",         // name (…) with a space is the built-in function, not a stored one
	"REAL_AS_FLOAT",        // the type name REAL is FLOAT, not DOUBLE
}

// MySQLParseModes returns the MySQL sql_mode values that change how the
// server tokenizes or parses a statement. sqletch verifies every
// statement under the default sql_mode, which has none of them; a
// session with one executes a statement sqletch did not verify, and a
// cross-query policy conjunct can stop restricting it. The combination
// mode ANSI is not listed: the server reports it together with its
// members, four of which are.
func MySQLParseModes() []string {
	return append([]string(nil), mysqlParseModes[:]...)
}

// CheckMySQLSQLMode scans one row holding a session's sql_mode (the
// result of [MySQLSQLModeQuery]; a *sql.Row satisfies row) and returns
// an error wrapping [ErrMySQLSQLMode] that names every mode of
// [MySQLParseModes] the session has. A scan error is returned
// unchanged. Part of the generated-code contract: the generated
// CheckSQLMode method of a MySQL package calls it.
//
// The answer covers the one session the row came from, at the moment
// it was read.
func CheckMySQLSQLMode(row interface{ Scan(dest ...any) error }) error {
	var mode string
	if err := row.Scan(&mode); err != nil {
		return err
	}
	if found := MySQLParseModesIn(mode); len(found) > 0 {
		return fmt.Errorf("%w: %s", ErrMySQLSQLMode, strings.Join(found, ", "))
	}
	return nil
}

// MySQLParseModesIn returns the modes of [MySQLParseModes] that a
// sql_mode value holds, in that list's order. The server reports the
// value as upper-case mode names separated by commas, and that is the
// only spelling matched.
func MySQLParseModesIn(mode string) []string {
	var found []string
	for _, listed := range mysqlParseModes {
		for _, m := range strings.Split(mode, ",") {
			if m == listed {
				found = append(found, listed)
				break
			}
		}
	}
	return found
}
