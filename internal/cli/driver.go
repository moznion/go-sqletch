package cli

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"

	"github.com/moznion/go-sqletch/internal/cache"
	"github.com/moznion/go-sqletch/internal/config"
	"github.com/moznion/go-sqletch/internal/devdb"
	"github.com/moznion/go-sqletch/internal/dialect"
	"github.com/moznion/go-sqletch/internal/dialect/mysql"
	"github.com/moznion/go-sqletch/internal/dialect/postgres"
	"github.com/moznion/go-sqletch/internal/dialect/sqlite"
	"github.com/moznion/go-sqletch/runtime"
)

// driver bundles the per-dialect components the pipeline dispatches
// over. Everything else in the pipeline is dialect-agnostic.
type driver struct {
	profile  dialect.LexerProfile
	frontend dialect.Frontend
	typemap  dialect.TypeMap
	// typeByName resolves `-- @param` annotations.
	typeByName func(string) (dialect.TypeRef, bool)
	// writableName is typeByName's inverse, used to spell the compliant
	// rewrite when an annotation disagrees with the oracle
	// (SQLETCH213). Only Tier 1 can disagree, so Tier 2 leaves it nil.
	writableName func(uint32) (string, bool)
	style        runtime.Style
	// explain is the EXPLAIN vocabulary of the generated Explain<Query>
	// methods (design 22); MySQL and SQLite share a placeholder style,
	// so it cannot be derived from style.
	explain runtime.ExplainDialect
	// expandIn: @in is arity-expanded (a shape dimension) rather than a
	// single array bind.
	expandIn bool
	// annotationsRequired: the oracle cannot type parameters; every
	// parameter needs a `-- @param` annotation (Tier 2).
	annotationsRequired bool
	// nullType, when set, tells the type the oracle gives to a NULL
	// literal. A column of it scans into every nullable field.
	nullType func(oid uint32) bool
	// columnHintsRequired: the oracle cannot type expression result
	// columns (SQLite decltype); they need `-- @column` annotations.
	columnHintsRequired bool
	// staleEntry, when set, rejects a committed oracle entry the
	// dialect's current Describe could not have written, so it is
	// re-described like a miss (design 26 D4). Every cache read goes
	// through loadOracleEntry, which applies it. The catalog is the
	// committed one, nil when there is none (every entry is then
	// re-described).
	staleEntry func(*cache.Catalog, *cache.OracleEntry) bool
	// epochNeutral, when set, says a reset of the dev database gives
	// its objects new identities (PostgreSQL OIDs): it returns a copy of
	// a catalog, and a function copying an entry described against that
	// catalog, with those identities replaced by values two epochs
	// share. The committed-cache verification of check --exhaustive
	// compares through it (design 04 §4.1); nothing else may, since the
	// rewritten values resolve in no catalog.
	epochNeutral func(*cache.Catalog) (*cache.Catalog, func(*cache.OracleEntry) *cache.OracleEntry)
	// acquire constructs the oracle backend. Schema inputs arrive as
	// files (path + content): server backends execute the contents,
	// the native backend parses them and needs the paths for
	// SQLETCH215 spans. allowDestructive threads --allow-destructive to
	// devdb's user-supplied-DSN reset guard (H1). det, when non-nil,
	// receives what connecting revealed about the server (SQLETCH203
	// drift detection); a backend that contacts no server leaves it
	// untouched.
	// onPowerful is devdb.Config.OnPowerfulAccount; SQLite and the native
	// oracle have no account and never call it.
	acquire func(ctx context.Context, cfg config.Config, schema []cache.SchemaFile, allowDestructive bool, det *devdb.Detected, onPowerful func(why string)) (dialect.Oracle, func(), error)
}

func schemaSQLOf(schema []cache.SchemaFile) []string {
	out := make([]string, 0, len(schema))
	for _, f := range schema {
		out = append(out, string(f.Content))
	}
	return out
}

// sqliteDSNPath resolves `database.dsn` for SQLite, where the DSN is a
// database FILE PATH rather than a URL. Relative paths resolve against
// the config directory like every other path in sqletch.yaml
// (config.Config.Dir's invariant) — otherwise the dev database would
// follow the caller's working directory, so `--config ../x/sqletch.yaml`
// and a `//go:generate` one level down would silently use different
// files. A `file:` URI names a real on-disk file too (ncruces opens with
// OPEN_URI|OPEN_CREATE): a RELATIVE path component is re-rooted against the
// config dir the same way and the URI rebuilt (query params preserved),
// while an absolute component, an in-memory database, and `:memory:` pass
// through untouched. The rebuilt URI always carries an ABSOLUTE path:
// cfg.Dir is relative when the config was loaded by a relative path (the
// default `--config sqletch.yaml` gives "."), and a `file:` URI built from
// a relative path reads as an authority (`file://dev.db`,
// `file://localhost/abs/x.db`), which SQLite opens at the filesystem
// root — not the path config.Load checked. An unsafe `file:` URI is
// refused at config load (SQLETCH306) and never opened here; the
// classification is config.ParseSQLiteFileURI on both sides.
func sqliteDSNPath(cfg config.Config) (string, error) {
	dsn := cfg.Database.DSN
	if dsn == "" || dsn == ":memory:" {
		return dsn, nil
	}
	if strings.HasPrefix(dsn, "file:") {
		u := config.ParseSQLiteFileURI(dsn)
		switch {
		case !u.Safe:
			return "", fmt.Errorf("database.dsn %q cannot be proven to stay inside the project directory", dsn)
		case u.InMemory || u.Abs:
			return dsn, nil
		}
		abs, err := filepath.Abs(cfg.Abs(u.Path))
		if err != nil {
			return "", fmt.Errorf("resolve database.dsn against the config directory: %w", err)
		}
		return config.SQLiteFileURIString(abs, u.Query), nil
	}
	// A plain path is handed over absolute for the same reason: joined to a
	// relative cfg.Dir, `./file:..%2Fx.db` loses its "./" and starts with
	// `file:`, which the engine reads as a URI (and `./:memory:` becomes
	// the in-memory database). An absolute path starts with neither.
	abs, err := filepath.Abs(cfg.Abs(dsn))
	if err != nil {
		return "", fmt.Errorf("resolve database.dsn against the config directory: %w", err)
	}
	return abs, nil
}

// planTexter is the optional oracle capability behind explain
// --analyze; both shipped oracles implement it.
type planTexter interface {
	PlanText(ctx context.Context, sql string) (string, error)
}

func driverFor(cfg config.Config) driver {
	if cfg.Dialect == "sqlite" {
		return driver{
			profile:             sqlite.Profile{},
			frontend:            sqlite.Frontend{},
			typemap:             sqlite.TypeMap{},
			typeByName:          sqlite.TypeMap{}.TypeByName,
			style:               runtime.StyleQuestion,
			explain:             runtime.ExplainSQLite,
			expandIn:            true,
			annotationsRequired: true,
			columnHintsRequired: true,
			acquire: func(ctx context.Context, cfg config.Config, schema []cache.SchemaFile, allowDestructive bool, det *devdb.Detected, onPowerful func(why string)) (dialect.Oracle, func(), error) {
				dsn, err := sqliteDSNPath(cfg)
				if err != nil {
					return nil, func() {}, err
				}
				conn, cleanup, err := devdb.AcquireSQLite(ctx, devdb.Config{
					DSN:              dsn,
					ServerVersion:    cfg.ServerVersion,
					SchemaSQL:        schemaSQLOf(schema),
					AllowDestructive: allowDestructive,
					Detected:         det,
				})
				if fae, ok := errors.AsType[*devdb.SQLiteFileAccessError](err); ok && fae.Input < len(schema) {
					fae.File = schema[fae.Input].Path // SQLETCH322's span
				}
				if err != nil {
					return nil, cleanup, err
				}
				return sqlite.NewOracle(conn), cleanup, nil
			},
		}
	}
	if cfg.Dialect == "mysql" {
		return driver{
			profile:             mysql.Profile{},
			frontend:            mysql.Frontend{},
			typemap:             mysql.TypeMap{},
			typeByName:          mysql.TypeMap{}.TypeByName,
			style:               runtime.StyleQuestion,
			explain:             runtime.ExplainMySQL,
			expandIn:            true,
			annotationsRequired: true,
			nullType:            mysql.IsNullType,
			staleEntry:          mysql.StaleEntry,
			acquire: func(ctx context.Context, cfg config.Config, schema []cache.SchemaFile, allowDestructive bool, det *devdb.Detected, onPowerful func(why string)) (dialect.Oracle, func(), error) {
				if cfg.NativeOracle() {
					// No server is ever contacted: det stays empty and
					// this run has nothing to compare (design 04 §3.1).
					o, err := mysql.NewNativeOracle(schema, cfg.ServerVersion)
					return o, func() {}, err
				}
				conn, cleanup, err := devdb.AcquireMySQL(ctx, devdb.Config{
					DSN:               cfg.Database.DSN,
					ServerVersion:     cfg.ServerVersion,
					SchemaSQL:         schemaSQLOf(schema),
					AllowDestructive:  allowDestructive,
					Detected:          det,
					OnPowerfulAccount: onPowerful,
				})
				if err != nil {
					return nil, cleanup, err
				}
				return mysql.NewOracle(conn), cleanup, nil
			},
		}
	}
	return driver{
		profile:      postgres.Profile{},
		frontend:     postgres.Frontend{},
		typemap:      postgres.TypeMap{},
		typeByName:   postgres.TypeMap{}.TypeByName,
		writableName: postgres.TypeMap{}.WritableName,
		style:        runtime.StyleDollar,
		explain:      runtime.ExplainPostgres,
		staleEntry:   func(_ *cache.Catalog, e *cache.OracleEntry) bool { return postgres.StaleEntry(e) },
		epochNeutral: postgres.EpochNeutral,
		acquire: func(ctx context.Context, cfg config.Config, schema []cache.SchemaFile, allowDestructive bool, det *devdb.Detected, onPowerful func(why string)) (dialect.Oracle, func(), error) {
			conn, cleanup, err := devdb.Acquire(ctx, devdb.Config{
				DSN:               cfg.Database.DSN,
				ServerVersion:     cfg.ServerVersion,
				SchemaSQL:         schemaSQLOf(schema),
				AllowDestructive:  allowDestructive,
				Detected:          det,
				OnPowerfulAccount: onPowerful,
			})
			if err != nil {
				return nil, cleanup, err
			}
			return postgres.NewOracle(conn), cleanup, nil
		},
	}
}

// loadOracleEntry is the one committed-cache read of an oracle entry
// for pipeline.Run and the OfflineChecker: the store's key comparison,
// then the dialect's staleness rule.
func loadOracleEntry(drv driver, store *cache.Store, cat *cache.Catalog, ref cache.OracleRef, fp, renderedSQL string) (*cache.OracleEntry, bool) {
	e, ok := store.LoadOracle(ref, fp, renderedSQL)
	if !ok || (drv.staleEntry != nil && drv.staleEntry(cat, e)) {
		return nil, false
	}
	return e, true
}
