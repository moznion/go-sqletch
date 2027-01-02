package devdb

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"strings"

	gomysqlclient "github.com/go-mysql-org/go-mysql/client"
	sqldriver "github.com/go-sql-driver/mysql"
	"github.com/testcontainers/testcontainers-go"
	tcmysql "github.com/testcontainers/testcontainers-go/modules/mysql"

	"github.com/moznion/go-sqletch/internal/dialect"
	mysqldialect "github.com/moznion/go-sqletch/internal/dialect/mysql"
	"github.com/moznion/go-sqletch/runtime"
)

// AcquireMySQLDSN is AcquireMySQL for callers that need to hand the
// database to a subprocess; it returns the go-sql-driver DSN.
func AcquireMySQLDSN(ctx context.Context, cfg Config) (string, func(), error) {
	conn, dsn, cleanup, err := acquireMySQL(ctx, cfg)
	if err != nil {
		return "", cleanup, err
	}
	_ = conn.Close()
	return dsn, cleanup, nil
}

// AcquireMySQL connects to (or starts) the MySQL dev database, verifies
// the version pin, and applies the schema. DSNs use the go-sql-driver
// format (user:pass@tcp(host:port)/dbname). The database is disposable
// by contract: when SchemaSQL is non-empty, every table and view in the
// target database is dropped before the schema is applied.
func AcquireMySQL(ctx context.Context, cfg Config) (*gomysqlclient.Conn, func(), error) {
	conn, _, cleanup, err := acquireMySQL(ctx, cfg)
	return conn, cleanup, err
}

// errMySQLDSN is the whole report of a DSN that does not parse.
var errMySQLDSN = errors.New("database.dsn is not a MySQL DSN that sqletch can read (its text is not repeated here, because it can hold a password): the form is user:password@tcp(host:port)/dbname?param=value, and tls takes true, false, skip-verify or preferred")

func acquireMySQL(ctx context.Context, cfg Config) (*gomysqlclient.Conn, string, func(), error) {
	if cfg.guardReset() {
		// Before the DSN is parsed or dialed: nothing of it is used.
		return nil, "", func() {}, &DestructiveResetError{Server: "MySQL"}
	}
	stopContainer := func() {}
	dsn := cfg.DSN
	if dsn == "" {
		image := "mysql:8.4"
		if cfg.ServerVersion != "" {
			image = "mysql:" + cfg.ServerVersion
		}
		// Loopback-only ports and a random password (container.go). The
		// image gives root the same password. The module also exposes
		// 33060, the X protocol port; nothing here speaks it, so only
		// 3306 is published.
		password, err := containerPassword()
		if err != nil {
			return nil, "", func() {}, err
		}
		publish, err := LoopbackPublish(ctx, "3306/tcp")
		if err != nil {
			return nil, "", func() {}, fmt.Errorf("start MySQL dev database container: %w", err)
		}
		ctr, err := tcmysql.Run(ctx, image,
			tcmysql.WithDatabase("sqletch"),
			tcmysql.WithUsername("sqletch"),
			tcmysql.WithPassword(password),
			exposeOnly("3306/tcp"),
			publish,
		)
		if err != nil {
			// Run can fail after the container exists.
			_ = testcontainers.TerminateContainer(ctr)
			return nil, "", func() {}, fmt.Errorf("start MySQL dev database container: %w", err)
		}
		stopContainer = func() { _ = testcontainers.TerminateContainer(ctr) }
		// The DSN holds the password: it is never put into an error.
		dsn, err = ctr.ConnectionString(ctx)
		if err != nil {
			stopContainer()
			return nil, "", func() {}, fmt.Errorf("locate MySQL dev database container: %w", err)
		}
	}

	parsed, err := sqldriver.ParseDSN(dsn)
	if err != nil {
		stopContainer()
		// The driver's error quotes what it could not read, and in a
		// malformed DSN that can be the password.
		return nil, "", func() {}, errMySQLDSN
	}
	conn, err := dialMySQL(ctx, parsed)
	if err != nil {
		stopContainer()
		return nil, "", func() {}, fmt.Errorf("connect to MySQL dev database: %w", err)
	}
	closeAll := func() {
		_ = conn.Close()
		stopContainer()
	}

	// Before anything is reset, applied or described: a session that
	// parses statements differently verifies other statements.
	database, err := checkMySQLSession(conn)
	if err != nil {
		closeAll()
		return nil, "", func() {}, err
	}

	if cfg.wantVersion() {
		r, err := conn.Execute("SELECT VERSION()")
		if err != nil {
			closeAll()
			return nil, "", func() {}, err
		}
		actual, _ := r.GetString(0, 0)
		actual = strings.Clone(actual) // GetString aliases pooled buffers
		r.Close()
		if err := cfg.recordVersion(actual, "MySQL"); err != nil {
			closeAll()
			return nil, "", func() {}, err
		}
	}

	cfg.reportAccount(func() (string, error) { return mysqlRights(conn) })
	if hasSchema(cfg.SchemaSQL) {
		if err := resetMySQL(conn); err != nil {
			closeAll()
			return nil, "", func() {}, fmt.Errorf("reset dev database schema: %w", err)
		}
		for i, input := range cfg.SchemaSQL {
			for _, stmt := range splitStatements(input) {
				if _, err := conn.Execute(stmt); err != nil {
					closeAll()
					return nil, "", func() {}, fmt.Errorf("apply schema input %d: %w", i, err)
				}
			}
		}
		// The schema statements ran on this session, and it is the one
		// the oracle describes on: a SET they issued counts as well.
		now, err := checkMySQLSession(conn)
		if err == nil && now != database {
			err = &SessionError{Server: "MySQL", Setting: SessionDatabase, Value: now, Want: database,
				Why: "the schema and the queries would be read in another database than the one of database.dsn"}
		}
		if err != nil {
			closeAll()
			return nil, "", func() {}, err
		}
	}
	return conn, dsn, closeAll, nil
}

// exposeOnly replaces the container ports a testcontainers module asks
// to publish. It is passed after the module's own options, which are
// applied first.
func exposeOnly(ports ...string) testcontainers.ContainerCustomizer {
	return testcontainers.CustomizeRequestOption(func(req *testcontainers.GenericContainerRequest) error {
		req.ExposedPorts = ports
		return nil
	})
}

// SQLModeError signals that the MySQL dev database session runs with a
// sql_mode under which the server parses a statement differently from
// the way sqletch reads it (runtime.MySQLParseModes; SQLETCH206 at the
// CLI layer). Describing and planning there would verify other
// statements than the ones the templates spell.
type SQLModeError struct {
	Modes []string // the listed modes found, in the list's order
}

func (e *SQLModeError) Error() string {
	return fmt.Sprintf("the MySQL dev database session runs with sql_mode %s: sqletch reads every statement under the default sql_mode, and with this mode the server parses a statement differently, so its answers would describe another statement than the template's",
		strings.Join(e.Modes, ", "))
}

// checkMySQLSQLMode refuses a session that has a parse-changing
// sql_mode. The connection takes no session variables from the DSN, so
// the mode is the server's global default until a schema statement
// changes it; checkMySQLSession asks before and after the schema.
func checkMySQLSQLMode(conn *gomysqlclient.Conn) error {
	r, err := conn.Execute(runtime.MySQLSQLModeQuery)
	if err != nil {
		return fmt.Errorf("read the dev database sql_mode: %w", err)
	}
	mode, err := r.GetString(0, 0)
	mode = strings.Clone(mode) // GetString aliases pooled buffers
	r.Close()
	if err != nil {
		return fmt.Errorf("read the dev database sql_mode: %w", err)
	}
	if found := runtime.MySQLParseModesIn(mode); len(found) > 0 {
		return &SQLModeError{Modes: found}
	}
	return nil
}

// splitStatements splits schema SQL on top-level semicolons using the
// MySQL lexer profile, so strings and comments never split (the wire
// protocol executes one statement per command).
func splitStatements(input string) []string {
	src := []byte(input)
	profile := mysqldialect.Profile{}
	var out []string
	pos, start := 0, 0
	for {
		if mysqldialect.TiDBCommentAt(src, pos) {
			// Refused in a template, but the server that runs the schema
			// skips it like any other comment.
			if end := bytes.Index(src[pos:], []byte("*/")); end >= 0 {
				pos += end + len("*/")
				continue
			}
		}
		tok, err := profile.NextToken(src, pos)
		if err != nil || tok.Kind == dialect.KindEOF {
			break
		}
		if tok.Kind == dialect.KindSemicolon {
			if s := strings.TrimSpace(string(src[start:tok.Start])); s != "" {
				out = append(out, s)
			}
			start = tok.End
		}
		pos = tok.End
	}
	if s := strings.TrimSpace(string(src[start:])); s != "" {
		out = append(out, s)
	}
	return out
}

// resetMySQL drops every table and view in the current database (the
// MySQL analog of the PostgreSQL schema reset). Views go first: a view
// left behind makes the schema's own CREATE VIEW fail on the next run.
func resetMySQL(conn *gomysqlclient.Conn) error {
	res, err := conn.Execute(
		"SELECT table_name, table_type FROM information_schema.tables WHERE table_schema = DATABASE() AND table_type IN ('BASE TABLE', 'VIEW')")
	if err != nil {
		return err
	}
	var tables, views []string
	for i := range res.Values {
		name, err1 := res.GetString(i, 0)
		kind, err2 := res.GetString(i, 1)
		if err := errors.Join(err1, err2); err != nil {
			res.Close()
			return err
		}
		quoted := "`" + strings.ReplaceAll(name, "`", "``") + "`"
		if kind == "VIEW" {
			views = append(views, quoted)
		} else {
			tables = append(tables, quoted)
		}
	}
	res.Close()
	if len(views) > 0 {
		if _, err := conn.Execute("DROP VIEW IF EXISTS " + strings.Join(views, ", ")); err != nil {
			return err
		}
	}
	if len(tables) == 0 {
		return nil
	}
	if _, err := conn.Execute("SET FOREIGN_KEY_CHECKS = 0"); err != nil {
		return err
	}
	if _, err := conn.Execute("DROP TABLE IF EXISTS " + strings.Join(tables, ", ")); err != nil {
		return err
	}
	_, err = conn.Execute("SET FOREIGN_KEY_CHECKS = 1")
	return err
}
