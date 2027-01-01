package devdb

import (
	"context"
	"errors"
	"strings"

	gomysqlclient "github.com/go-mysql-org/go-mysql/client"
	"github.com/jackc/pgx/v5"
)

// The schema files run with every right of the DSN's account, and with
// some rights they reach beyond the one database that --allow-destructive
// speaks of. Such an account is reported, never refused: a disposable
// server, in CI for example, commonly has no other (design 04 §2.1).

// reportAccount tells Config.OnPowerfulAccount, before the reset, what
// rights reads from the server. An account of a container that sqletch
// started, and a run that applies no schema, are no one's concern.
func (c Config) reportAccount(rights func() (string, error)) {
	if c.OnPowerfulAccount == nil || c.DSN == "" || !hasSchema(c.SchemaSQL) {
		return
	}
	found, err := rights()
	if err != nil {
		// The server's text is not passed on: the run goes on, and the
		// one line says all that matters.
		c.OnPowerfulAccount("has rights that could not be read")
	} else if found != "" {
		c.OnPowerfulAccount(found)
	}
}

// pgPowerfulRoles are the predefined roles whose members run programs or
// read and write files as the server's OS user.
var pgPowerfulRoles = []string{"pg_execute_server_program", "pg_read_server_files", "pg_write_server_files"}

// postgresRights describes what makes the session's account powerful, ""
// for an ordinary one. It asks about session_user: the schema files can
// RESET ROLE, and MEMBER counts a role that only SET ROLE activates, as
// it does the superuser attribute, which no member inherits.
func postgresRights(ctx context.Context, conn *pgx.Conn) (string, error) {
	var super, superRole bool
	var roles []string
	err := conn.QueryRow(ctx, `
SELECT (SELECT rolsuper FROM pg_catalog.pg_roles WHERE rolname = session_user),
       EXISTS (SELECT FROM pg_catalog.pg_roles WHERE rolsuper AND pg_catalog.pg_has_role(session_user, oid, 'MEMBER')),
       ARRAY(SELECT rolname::pg_catalog.text FROM pg_catalog.pg_roles
             WHERE rolname = ANY($1::pg_catalog.text[]) AND pg_catalog.pg_has_role(session_user, oid, 'MEMBER')
             ORDER BY rolname)`, pgPowerfulRoles).Scan(&super, &superRole, &roles)
	switch {
	case err != nil:
		return "", err
	case super:
		return "is a superuser", nil
	case superRole:
		return "is a member of a superuser role", nil
	case len(roles) > 0:
		return "is a member of " + strings.Join(roles, ", "), nil
	}
	return "", nil
}

// mysqlRights is postgresRights for MySQL: a global privilege, or any
// right on another database than the session's. Rights of a granted role
// count although it may be inactive, because the schema files can SET
// ROLE.
func mysqlRights(conn *gomysqlclient.Conn) (string, error) {
	db, err := mysqlStrings(conn, "SELECT COALESCE(DATABASE(), '')")
	if err != nil {
		return "", err
	}
	// Without FOR, the server lists the mandatory roles too.
	rows, err := mysqlStrings(conn, "SHOW GRANTS")
	if err != nil {
		return "", err
	}
	g, err := readMySQLGrants(rows, db[0])
	if err != nil {
		return "", err
	}
	if len(g.roles) > 0 {
		// The names are the server's own quoted spelling.
		rows, err = mysqlStrings(conn, "SHOW GRANTS FOR CURRENT_USER() USING "+strings.Join(g.roles, ", "))
		if err != nil {
			return "", err
		}
		if g, err = readMySQLGrants(rows, db[0]); err != nil {
			return "", err
		}
	}
	switch {
	case g.global:
		return "has global privileges", nil
	case g.other:
		return "has rights on other databases", nil
	}
	return "", nil
}

// mysqlStrings returns the first column of a result.
func mysqlStrings(conn *gomysqlclient.Conn, query string) ([]string, error) {
	r, err := conn.Execute(query)
	if err != nil {
		return nil, err
	}
	defer r.Close()
	out := make([]string, 0, r.RowNumber())
	for i := range r.RowNumber() {
		s, err := r.GetString(i, 0)
		if err != nil {
			return nil, err
		}
		out = append(out, strings.Clone(s)) // GetString aliases pooled buffers
	}
	if len(out) == 0 {
		return nil, errors.New("the server returned no row")
	}
	return out, nil
}

type mysqlGrants struct {
	global bool     // a privilege on *.*
	other  bool     // a privilege on another database
	roles  []string // granted roles, as the server quotes them
}

// readMySQLGrants reads the rows of SHOW GRANTS. A row of an unknown
// form is an error: it may state any right.
func readMySQLGrants(rows []string, db string) (mysqlGrants, error) {
	var g mysqlGrants
	for _, row := range rows {
		rest, ok := strings.CutPrefix(row, "GRANT ")
		if !ok {
			if strings.HasPrefix(row, "REVOKE ") {
				continue // a partial revoke only narrows a global grant
			}
			return g, errors.New("unknown form of a grant")
		}
		rest, _, ok = cutUnquoted(rest, " TO ")
		if !ok {
			return g, errors.New("unknown form of a grant")
		}
		privileges, object, ok := cutUnquoted(rest, " ON ")
		switch {
		case !ok:
			g.roles = append(g.roles, rest)
			continue
		case privileges == "USAGE" || privileges == "PROXY":
			continue // no right at all, and one that only a login uses
		case object == "*.*":
			g.global = true
			continue
		}
		// `db`.*, `db`.`table`, PROCEDURE `db`.`name`
		i := strings.IndexByte(object, '`')
		name, level, ok := cutUnquoted(object[max(i, 0):], ".")
		if i < 0 || !ok || len(name) < 2 {
			return g, errors.New("unknown form of a grant")
		}
		name = strings.ReplaceAll(name[1:len(name)-1], "``", "`")
		if level == "*" {
			// A pattern. An unescaped % matches other databases; an
			// unescaped _ is nearly always a name written plainly.
			name = strings.ReplaceAll(name, `\_`, "_")
			if strings.Contains(strings.ReplaceAll(name, `\%`, ""), "%") {
				g.other = true
			}
			name = strings.ReplaceAll(name, `\%`, "%")
		}
		if name != db {
			g.other = true
		}
	}
	return g, nil
}

// cutUnquoted is strings.Cut at the first sep outside backquotes.
func cutUnquoted(s, sep string) (before, after string, found bool) {
	quoted := false
	for i := range len(s) {
		if s[i] == '`' {
			quoted = !quoted // a doubled one toggles twice
		} else if !quoted && strings.HasPrefix(s[i:], sep) {
			return s[:i], s[i+len(sep):], true
		}
	}
	return s, "", false
}
