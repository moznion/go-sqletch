// Package devdb manages the development database the type oracle runs
// against: a user-supplied DSN, or an auto-managed disposable
// container. See docs/design/04-type-oracle.md §2.
package devdb

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/moznion/go-sqletch/internal/cache"
	"github.com/moznion/go-sqletch/internal/dialect/postgres"

	"github.com/jackc/pgx/v5"
	"github.com/testcontainers/testcontainers-go"
	tcpostgres "github.com/testcontainers/testcontainers-go/modules/postgres"
)

type Config struct {
	// DSN, when set, is used instead of starting a container. On
	// PostgreSQL it first passes the dev-database DSN policy
	// (postgres.DevConnConfig: allow-listed keys, one host, ambient
	// passwords only for loopback, SCRAM-only elsewhere).
	// The referenced database MUST be a disposable dev database:
	// whenever SchemaSQL holds a statement, sqletch resets the public
	// schema (DROP SCHEMA public CASCADE) before applying it, so
	// repeated runs are idempotent; and whatever the database contains
	// is described and recorded in the committed cache. Never point
	// this at a database you care about.
	//
	// Because the DSN comes from sqletch.yaml — repo-controlled, so a
	// cloned project could aim it at a database the developer cares
	// about — a user-supplied DSN is NOT used by default: Acquire
	// returns *DestructiveResetError unless AllowDestructive is set,
	// whether or not SchemaSQL holds a statement. A database sqletch
	// provisioned itself (empty DSN → a fresh container or temp file)
	// is disposable by construction and is never gated.
	DSN string
	// AllowDestructive clears the user-supplied-DSN guard above: the
	// caller (a person passing --allow-destructive on the command
	// line) states that the database at DSN is a disposable dev
	// database, so sqletch may connect to it, drop and recreate its
	// schema, and record what it holds. It is ignored when DSN is empty.
	AllowDestructive bool
	// ServerVersion is the pinned version prefix (e.g. "16" or
	// "16.4"); it selects the container image and is validated as a
	// dotted prefix of whatever we connect to (see versionPrefixMatch).
	ServerVersion string
	// SchemaSQL is executed in order after connecting (plain SQL —
	// schema files are read by the caller).
	SchemaSQL []string
	// Detected, when non-nil, receives what Acquire learned by
	// connecting — facts no caller can compute offline. It is filled
	// in before the schema is applied; on an error return its contents
	// are undefined. Callers that do not care leave it nil, and then
	// the extra round trip is skipped unless the version pin needs it.
	Detected *Detected
	// OnPowerfulAccount, when non-nil, is called at most once, before the
	// schema is reset, when the account of a user-supplied DSN has
	// rights beyond its database or its rights could not be read. why
	// completes "the account …". It never stops the run.
	OnPowerfulAccount func(why string)
}

// Detected is the connected server's own account of itself, reported
// back to callers that asked for it via Config.Detected.
type Detected struct {
	// ServerVersion is the raw string the engine reported, e.g.
	// "16.4 (Debian 16.4-1.pgdg120+1)", "8.0.36-log", "3.50.4".
	ServerVersion string
}

// wantVersion reports whether Acquire must ask the server for its
// version: to validate the pin, to answer Detected, or both.
func (c Config) wantVersion() bool { return c.ServerVersion != "" || c.Detected != nil }

// recordVersion hands the reported version to the caller's sink and
// validates the pin. A nil Detected means "not interested".
func (c Config) recordVersion(actual, server string) error {
	if c.Detected != nil {
		c.Detected.ServerVersion = actual
	}
	if c.ServerVersion == "" {
		return nil
	}
	if !versionPrefixMatch(c.ServerVersion, actual) {
		return &VersionMismatchError{Pinned: c.ServerVersion, Actual: actual, Server: server}
	}
	return nil
}

// VersionMismatchError signals that the connected server does not
// match the pinned server_version (SQLETCH200 at the CLI layer). Every
// dialect's Acquire returns it, so Server names the engine actually
// connected to — the message is not PostgreSQL-specific.
type VersionMismatchError struct {
	Pinned, Actual string
	Server         string // display name, e.g. "PostgreSQL", "MySQL", "SQLite"
}

func (e *VersionMismatchError) Error() string {
	server := e.Server
	if server != "" {
		server += " "
	}
	return fmt.Sprintf("connected server is %s%s but sqletch.yaml pins server_version %s", server, e.Actual, e.Pinned)
}

// DestructiveResetError signals that Acquire declined to use a
// user-supplied database because AllowDestructive
// (--allow-destructive) was not set — the clone-and-run guard
// (SQLETCH204 at the CLI layer). It is returned whether or not there is
// a schema to apply: with one the database would be reset, without one
// its own tables would be described and recorded. Like VersionMismatchError it is shared
// by all three dialects, so Server names the engine actually targeted;
// the disposable-reset contract is not PostgreSQL-specific. The DSN is
// deliberately NOT carried here: it may embed credentials, and the
// diagnostic points at database.dsn in the config rather than echoing
// the string back.
type DestructiveResetError struct {
	Server string // display name, e.g. "PostgreSQL", "MySQL", "SQLite"
}

func (e *DestructiveResetError) Error() string {
	server := e.Server
	if server != "" {
		server += " "
	}
	return fmt.Sprintf("refusing to use the %sdatabase at the configured dsn: sqletch drops its schema before applying the schema files and records what it holds in the cache, which is safe only for a disposable dev database", server)
}

// guardReset reports whether Acquire must refuse this config's
// database: the DSN is user-supplied (sqletch did not provision the
// database) and AllowDestructive was not passed. It is judged on every
// acquisition, independent of SchemaSQL. An empty DSN — a container or
// temp file sqletch created itself — is never refused.
func (c Config) guardReset() bool {
	return c.DSN != "" && !c.AllowDestructive
}

// AcquireDSN starts (or reuses) the dev database, verifies the version
// pin, applies the schema, and returns the DSN — for callers that need
// to hand the database to a subprocess. cleanup is never nil.
func AcquireDSN(ctx context.Context, cfg Config) (string, func(), error) {
	conn, cleanup, err := Acquire(ctx, cfg)
	if err != nil {
		return "", cleanup, err
	}
	dsn := conn.Config().ConnString()
	_ = conn.Close(ctx)
	return dsn, cleanup, nil
}

// Acquire connects to (or starts) the dev database, verifies the
// version pin, and applies the schema. The returned cleanup is never
// nil and terminates the container (when one was started) after
// closing the connection.
func Acquire(ctx context.Context, cfg Config) (*pgx.Conn, func(), error) {
	stopContainer := func() {}
	if cfg.guardReset() {
		// Before the DSN is parsed or dialed: nothing of it is used.
		return nil, func() {}, &DestructiveResetError{Server: "PostgreSQL"}
	}
	var connCfg *pgx.ConnConfig
	ambientDropped := false
	if cfg.DSN != "" {
		// A user-supplied DSN is repo-controlled: it goes through the
		// dev-database DSN policy (security audit F4) — restricted keys,
		// one host, ambient passwords only for loopback, SCRAM-only
		// elsewhere — BEFORE anything is dialed. A refusal is a
		// *postgres.DSNPolicyError (SQLETCH321 at the CLI layer).
		var err error
		connCfg, ambientDropped, err = postgres.DevConnConfig(cfg.DSN)
		if err != nil {
			var pe *postgres.DSNPolicyError
			if errors.As(err, &pe) {
				return nil, func() {}, err
			}
			return nil, func() {}, fmt.Errorf("parse database.dsn: %w", err)
		}
	} else {
		image := "postgres:16-alpine"
		if cfg.ServerVersion != "" {
			image = "postgres:" + cfg.ServerVersion + "-alpine"
		}
		// Loopback-only ports and a random password (container.go).
		password, err := containerPassword()
		if err != nil {
			return nil, func() {}, err
		}
		publish, err := LoopbackPublish(ctx, "5432/tcp")
		if err != nil {
			return nil, func() {}, fmt.Errorf("start dev database container: %w", err)
		}
		ctr, err := tcpostgres.Run(ctx, image,
			tcpostgres.WithDatabase("sqletch"),
			tcpostgres.WithUsername("sqletch"),
			tcpostgres.WithPassword(password),
			tcpostgres.BasicWaitStrategies(),
			publish,
		)
		if err != nil {
			// Run can fail after the container exists.
			_ = testcontainers.TerminateContainer(ctr)
			return nil, func() {}, fmt.Errorf("start dev database container: %w", err)
		}
		stopContainer = func() { _ = testcontainers.TerminateContainer(ctr) }
		// sqletch's own container DSN (it states its password) is not
		// repo-controlled and needs no policy. The DSN holds the
		// password: it is never put into an error.
		dsn, err := ctr.ConnectionString(ctx, "sslmode=disable")
		if err != nil {
			stopContainer()
			return nil, func() {}, fmt.Errorf("locate dev database container: %w", err)
		}
		connCfg, err = pgx.ParseConfig(dsn)
		if err != nil {
			stopContainer()
			return nil, func() {}, errors.New("parse the dev database container's connection string")
		}
	}

	conn, err := pgx.ConnectConfig(ctx, connCfg)
	if err != nil {
		stopContainer()
		if ambientDropped {
			// The password that would have authenticated a local server
			// was deliberately withheld; say so rather than leave a bare
			// authentication failure to puzzle over.
			return nil, func() {}, fmt.Errorf("connect to dev database: %w (note: sqletch did not use the password from PGPASSWORD/.pgpass/service file because database.dsn's host is not loopback — state the password in database.dsn or use a loopback host)", err)
		}
		return nil, func() {}, fmt.Errorf("connect to dev database: %w", err)
	}
	closeAll := func() {
		_ = conn.Close(context.Background())
		stopContainer()
	}

	if cfg.wantVersion() {
		var actual string
		if err := conn.QueryRow(ctx, "SHOW server_version").Scan(&actual); err != nil {
			closeAll()
			return nil, func() {}, err
		}
		if err := cfg.recordVersion(actual, "PostgreSQL"); err != nil {
			closeAll()
			return nil, func() {}, err
		}
	}

	// Before anything is reset or applied, and again below.
	if err := checkPostgresSession(ctx, conn); err != nil {
		closeAll()
		return nil, func() {}, err
	}

	cfg.reportAccount(func() (string, error) { return postgresRights(ctx, conn) })
	if hasSchema(cfg.SchemaSQL) {
		// Dev databases are disposable by contract (see Config.DSN):
		// reset so schema application is idempotent across runs.
		if _, err := conn.Exec(ctx,
			"DROP SCHEMA IF EXISTS public CASCADE; CREATE SCHEMA public"); err != nil {
			closeAll()
			return nil, func() {}, fmt.Errorf("reset dev database schema: %w", err)
		}
		for i, stmt := range cfg.SchemaSQL {
			if strings.TrimSpace(stmt) == "" {
				continue
			}
			if _, err := conn.Exec(ctx, stmt); err != nil {
				closeAll()
				return nil, func() {}, fmt.Errorf("apply schema input %d: %w", i, err)
			}
		}
		// The oracle describes on this session: a SET of a schema file
		// stays in effect.
		if err := checkPostgresSession(ctx, conn); err != nil {
			closeAll()
			return nil, func() {}, err
		}
	}
	return conn, closeAll, nil
}

func hasSchema(stmts []string) bool {
	for _, s := range stmts {
		if strings.TrimSpace(s) != "" {
			return true
		}
	}
	return false
}

// versionPrefixMatch reports whether the reported version satisfies the
// dotted-prefix pin, for every dialect. The pin ("16", "16.4",
// "8.0.19", "3.50") matches when it equals the reported version's
// leading dotted-numeric run or extends it by a further component:
// "16" accepts "16.4", "8.0.19" accepts "8.0.19" but rejects "8.0.11"
// and "8.4.0". A major-only compare would silently accept a patch that
// straddles a catalog-reproducibility boundary (the native MySQL
// catalog builder models >= 8.0.19 COLUMN_TYPE rendering), so the
// compare is dotted-prefix, matching SQLite's original semantics.
//
// The reported version is reduced to its leading dotted-numeric run
// first (cache.NumericVersionPrefix), so a base-image suffix
// ("16.4 (Debian …)", "8.0.36-log") is not read as a mismatch — the
// same normalization server-drift detection uses.
func versionPrefixMatch(pinned, actual string) bool {
	num := cache.NumericVersionPrefix(actual)
	return num == pinned || strings.HasPrefix(num, pinned+".")
}
