package cli

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	sqlite3 "github.com/ncruces/go-sqlite3"

	"github.com/moznion/go-sqletch/internal/config"
	"github.com/moznion/go-sqletch/internal/diagnostics"
)

// seedSQLiteFile creates a SQLite database at path holding a `keep`
// table — data the disposable reset would drop, so a refused reset can
// be verified to leave it intact.
func seedSQLiteFile(t *testing.T, path string) {
	t.Helper()
	conn, err := sqlite3.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()
	if err := conn.Exec("CREATE TABLE keep (id INTEGER PRIMARY KEY)"); err != nil {
		t.Fatal(err)
	}
}

func sqliteFileHasTable(t *testing.T, path, name string) bool {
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

func TestSQLiteDSNPath(t *testing.T) {
	cfg := config.Config{Dir: "/proj"}
	cfg.Database.DSN = ""
	for _, tc := range []struct{ dsn, want, why string }{
		{"", "", "empty means a private temp file"},
		{"dev.sqlite3", "/proj/dev.sqlite3", "relative paths resolve against the config dir"},
		{"db/dev.sqlite3", "/proj/db/dev.sqlite3", "nested relative path"},
		{"/tmp/abs.sqlite3", "/tmp/abs.sqlite3", "absolute paths pass through"},
		{":memory:", ":memory:", "not a file path"},
		// A `file:` URI names a real on-disk file (M2 fix): a relative path
		// component is re-rooted against the config dir and the URI rebuilt,
		// with query params preserved; absolute/in-memory forms pass through.
		{"file:dev.sqlite3?mode=rw", "file:///proj/dev.sqlite3?mode=rw", "relative file: URI re-roots to the config dir, query preserved"},
		{"file:db/dev.sqlite3", "file:///proj/db/dev.sqlite3", "nested relative file: URI re-roots to the config dir"},
		{"file:dev.db?mode=rwc&_pragma=busy_timeout(1000)", "file:///proj/dev.db?mode=rwc&_pragma=busy_timeout(1000)", "query params preserved verbatim"},
		{"file:/abs/dev.db", "file:/abs/dev.db", "absolute file: path passes through"},
		{"file:///abs/dev.db", "file:///abs/dev.db", "absolute file: path (triple slash) passes through"},
		{"file::memory:?cache=shared", "file::memory:?cache=shared", "in-memory file: URI passes through"},
		{"file:", "file:", "empty file: path is an in-memory database"},
	} {
		cfg.Database.DSN = tc.dsn
		if got, err := sqliteDSNPath(cfg); err != nil || got != tc.want {
			t.Errorf("sqliteDSNPath(%q) = %q, %v, want %q (%s)", tc.dsn, got, err, tc.want, tc.why)
		}
	}
}

// A config loaded by a relative path has a relative Dir ("." for the
// default `--config sqletch.yaml`). The rebuilt `file:` URI must still
// carry the absolute path of the file next to the config: a relative
// one would be read as an authority.
func TestSQLiteDSNPath_RelativeConfigDir(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)
	wd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ cfgDir, dsn, want string }{
		{".", "file:dev.db", "file://" + filepath.ToSlash(filepath.Join(wd, "dev.db"))},
		{".", "file:db/dev.db?mode=rwc", "file://" + filepath.ToSlash(filepath.Join(wd, "db", "dev.db")) + "?mode=rwc"},
		{"sub", "file:dev.db", "file://" + filepath.ToSlash(filepath.Join(wd, "sub", "dev.db"))},
		{".", "file:localhost/abs/x.db", "file://" + filepath.ToSlash(filepath.Join(wd, "localhost", "abs", "x.db"))},
		// A plain path stays a plain path: joined to "." it would lose its
		// "./" and start with `file:`, which the engine reads as a URI.
		{".", "dev.sqlite3", filepath.Join(wd, "dev.sqlite3")},
		{".", "./file:..%2Fvictim.db", filepath.Join(wd, "file:..%2Fvictim.db")},
		{".", "./file:/abs/x.db", filepath.Join(wd, "file:", "abs", "x.db")},
		{".", "x/../file:dev.db", filepath.Join(wd, "file:dev.db")},
		{".", "./:memory:", filepath.Join(wd, ":memory:")},
		{"sub", "dev.sqlite3", filepath.Join(wd, "sub", "dev.sqlite3")},
	} {
		cfg := config.Config{Dir: tc.cfgDir}
		cfg.Database.DSN = tc.dsn
		if got, err := sqliteDSNPath(cfg); err != nil || got != tc.want {
			t.Errorf("Dir %q: sqliteDSNPath(%q) = %q, %v, want %q", tc.cfgDir, tc.dsn, got, err, tc.want)
		}
	}
}

// A `file:` URI the shared classifier cannot prove safe is refused by
// config.Load (SQLETCH306); the resolver never hands one to the engine.
func TestSQLiteDSNPath_UnsafeIsNeverOpened(t *testing.T) {
	cfg := config.Config{Dir: "/proj"}
	for _, dsn := range []string{"file://darkstar/x.db", "file:dev%00/x.db", "file:%zz"} {
		cfg.Database.DSN = dsn
		if got, err := sqliteDSNPath(cfg); err == nil {
			t.Errorf("sqliteDSNPath(%q) = %q, want an error", dsn, got)
		}
	}
}

// writeSQLiteProject lays out a minimal SQLite project in dir and
// returns its config path. dsn goes into database.dsn verbatim.
func writeSQLiteProject(t *testing.T, dir, serverVersion, dsn string) string {
	t.Helper()
	mustWrite := func(rel, content string) {
		p := filepath.Join(dir, rel)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	mustWrite("db/schema.sql", "CREATE TABLE users (id INTEGER PRIMARY KEY, status TEXT NOT NULL);\n")
	mustWrite("queries/q.sql", `-- name: ListUsers :many
-- @param status: text
SELECT u.id FROM users AS u WHERE u.status = :status;
`)
	mustWrite("sqletch.yaml", `version: 1
dialect: sqlite
server_version: "`+serverVersion+`"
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
	return filepath.Join(dir, "sqletch.yaml")
}

// A relative database.dsn must resolve against the config directory,
// like every other path in sqletch.yaml — not against the process's
// working directory, which depends on where the user invoked sqletch.
func TestRun_SQLiteRelativeDSNIsConfigRelative(t *testing.T) {
	dir := t.TempDir()
	cfgPath := writeSQLiteProject(t, dir, "3", "dev.sqlite3")

	cfg, diags := config.Load(cfgPath)
	if diagnostics.HasErrors(diags) {
		t.Fatalf("config: %v", diags)
	}
	// A user-supplied dsn resets the schema, so the run must opt in.
	res, err := Run(context.Background(), cfg, ModeGenerate, RunOptions{AllowDestructive: true})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if diagnostics.HasErrors(res.Diags) {
		t.Fatalf("unexpected diagnostics: %v", res.Diags)
	}
	if _, err := os.Stat(filepath.Join(dir, "dev.sqlite3")); err != nil {
		t.Errorf("dev database was not created next to sqletch.yaml: %v", err)
	}
	if _, err := os.Stat("dev.sqlite3"); err == nil {
		_ = os.Remove("dev.sqlite3")
		t.Errorf("dev database was created in the process working directory")
	}
}

// A cold run against a user-supplied database.dsn must NOT wipe it
// without --allow-destructive (H1): the reset is refused with SQLETCH204
// against the config file, and any pre-existing data survives.
func TestRun_UserDSNRefusedWithoutAllowDestructive(t *testing.T) {
	dir := t.TempDir()
	cfgPath := writeSQLiteProject(t, dir, "3", "dev.sqlite3")

	// Seed the "dev" database with a table a reset would drop.
	dbPath := filepath.Join(dir, "dev.sqlite3")
	seedSQLiteFile(t, dbPath)

	cfg, diags := config.Load(cfgPath)
	if diagnostics.HasErrors(diags) {
		t.Fatalf("config: %v", diags)
	}
	res, err := Run(context.Background(), cfg, ModeCheck, RunOptions{})
	if err != nil {
		t.Fatalf("a refused reset must be a diagnostic, not an environment error: %v", err)
	}
	d := findCode(res.Diags, diagnostics.CodeDestructiveReset)
	if d == nil {
		t.Fatalf("want %s, got %v", diagnostics.CodeDestructiveReset, res.Diags)
	}
	if d.Span.File != cfgPath {
		t.Errorf("span file = %q, want the config file %q", d.Span.File, cfgPath)
	}
	if !strings.Contains(d.Hint, "--allow-destructive") {
		t.Errorf("hint must point at the opt-in flag: %q", d.Hint)
	}
	if !sqliteFileHasTable(t, dbPath, "keep") {
		t.Error("pre-existing data was destroyed despite the refusal")
	}
}

// A `_pragma` in the DSN is repository-controlled SQL: without
// --allow-destructive it must not run on the user's database either.
// The driver would run it while opening, before the guard.
func TestRun_UserDSNPragmaRefusedWithoutAllowDestructive(t *testing.T) {
	dir := t.TempDir()
	cfgPath := writeSQLiteProject(t, dir, "3", `"file:dev.sqlite3?_pragma=user_version(1337)"`)
	dbPath := filepath.Join(dir, "dev.sqlite3")
	seedSQLiteFile(t, dbPath)

	cfg, diags := config.Load(cfgPath)
	if diagnostics.HasErrors(diags) {
		t.Fatalf("config: %v", diags)
	}
	res, err := Run(context.Background(), cfg, ModeCheck, RunOptions{})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if findCode(res.Diags, diagnostics.CodeDestructiveReset) == nil {
		t.Fatalf("want %s, got %v", diagnostics.CodeDestructiveReset, res.Diags)
	}
	conn, err := sqlite3.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()
	stmt, _, err := conn.Prepare("PRAGMA user_version")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = stmt.Close() }()
	if !stmt.Step() || stmt.ColumnInt(0) != 0 {
		t.Errorf("the refused run wrote to the database: user_version = %d", stmt.ColumnInt(0))
	}
}

// The same run with AllowDestructive proceeds: no SQLETCH204. (generate,
// because a check of a project without generated files is SQLETCH323.)
func TestRun_UserDSNAllowedWithAllowDestructive(t *testing.T) {
	dir := t.TempDir()
	cfgPath := writeSQLiteProject(t, dir, "3", "dev.sqlite3")

	cfg, diags := config.Load(cfgPath)
	if diagnostics.HasErrors(diags) {
		t.Fatalf("config: %v", diags)
	}
	res, err := Run(context.Background(), cfg, ModeGenerate, RunOptions{AllowDestructive: true})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if d := findCode(res.Diags, diagnostics.CodeDestructiveReset); d != nil {
		t.Fatalf("--allow-destructive must clear the guard, got %v", d)
	}
	if diagnostics.HasErrors(res.Diags) {
		t.Fatalf("unexpected diagnostics: %v", res.Diags)
	}
}

// A server_version pin that does not match the engine is a user
// mistake, so it must be a coded diagnostic (SQLETCH200) rather than an
// environment error with no code, no span and no JSON representation.
func TestRun_VersionPinMismatchIsDiagnostic(t *testing.T) {
	dir := t.TempDir()
	cfgPath := writeSQLiteProject(t, dir, "1.0", "dev.sqlite3")

	cfg, diags := config.Load(cfgPath)
	if diagnostics.HasErrors(diags) {
		t.Fatalf("config: %v", diags)
	}
	// AllowDestructive: the reset guard refuses a named database file
	// before the engine is opened, and with it before the version is read.
	res, err := Run(context.Background(), cfg, ModeCheck, RunOptions{AllowDestructive: true})
	if err != nil {
		t.Fatalf("a version pin mismatch must not be an environment error: %v", err)
	}
	d := findCode(res.Diags, diagnostics.CodeServerVersionMismatch)
	if d == nil {
		t.Fatalf("want %s, got %v", diagnostics.CodeServerVersionMismatch, res.Diags)
	}
	if !strings.Contains(d.Message, "SQLite") {
		t.Errorf("message must name the connected server: %q", d.Message)
	}
	if d.Span.File != cfgPath {
		t.Errorf("span file = %q, want the config file %q", d.Span.File, cfgPath)
	}
}

// writePGProject is writeSQLiteProject for PostgreSQL: a cold project
// (no committed cache) whose single query forces the oracle — and so the
// database.dsn — to be acquired.
func writePGProject(t *testing.T, dir, dsn string) string {
	t.Helper()
	mustWrite := func(rel, content string) {
		p := filepath.Join(dir, rel)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	mustWrite("db/schema.sql", "CREATE TABLE users (id bigint PRIMARY KEY);\n")
	mustWrite("queries/q.sql", "-- name: ListUsers :many\nSELECT u.id FROM users AS u LIMIT 10;\n")
	mustWrite("sqletch.yaml", `version: 1
dialect: postgres
server_version: "16"
database:
  dsn: "`+dsn+`"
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
	return filepath.Join(dir, "sqletch.yaml")
}

// Security audit F4: a repo-controlled PostgreSQL database.dsn that
// names a file-reading key or several hosts is refused with SQLETCH321
// against the config file — before anything is read or dialed (the
// hosts below do not resolve, so a dial attempt would surface as an
// environment error instead of the diagnostic) — on both oracle
// acquisition paths of Run.
func TestRun_PostgresDSNPolicyIsDiagnostic(t *testing.T) {
	for _, dsn := range []string{
		"postgres://u@attacker.invalid/db?passfile=/etc/passwd",
		"postgres://u@attacker.invalid/db?service=prod",
		"host=attacker.invalid sslkey=/home/u/.ssh/id_rsa",
		"postgres://u@127.0.0.1,attacker.invalid/db",
	} {
		for _, mode := range []Mode{ModeCheck, ModeCheckExhaustive} {
			dir := t.TempDir()
			cfgPath := writePGProject(t, dir, dsn)
			cfg, diags := config.Load(cfgPath)
			if diagnostics.HasErrors(diags) {
				t.Fatalf("config: %v", diags)
			}
			res, err := Run(context.Background(), cfg, mode, RunOptions{AllowDestructive: true})
			if err != nil {
				t.Fatalf("%s: a DSN policy refusal must be a diagnostic, not an environment error: %v", dsn, err)
			}
			d := findCode(res.Diags, diagnostics.CodeDevDSNPolicy)
			if d == nil {
				t.Fatalf("%s: want %s, got %v", dsn, diagnostics.CodeDevDSNPolicy, res.Diags)
			}
			if d.Span.File != cfgPath {
				t.Errorf("%s: span file = %q, want the config file %q", dsn, d.Span.File, cfgPath)
			}
			if d.Hint == "" {
				t.Errorf("%s: SQLETCH321 must carry the compliant rewrite as a hint", dsn)
			}
		}
	}
}

// The shipped default is `--config sqletch.yaml`: the config is loaded
// with a relative path, so cfg.Dir is ".". A relative `file:` DSN must
// still open the file next to sqletch.yaml — the path config.Load
// checked — and not a path rebuilt from a relative directory, which
// SQLite reads as an authority and opens at the filesystem root. The
// engine is the judge: the test looks at which file it created.
func TestRun_SQLiteFileURIWithRelativeConfigPath(t *testing.T) {
	for _, tc := range []struct{ dsn, created string }{
		{"file:dev.db", "dev.db"},
		{"file:db/dev.db?mode=rwc", "db/dev.db"},
		{"file:./dev.db", "dev.db"},
		{"file:with%20space.db", "with space.db"},
	} {
		t.Run(tc.dsn, func(t *testing.T) {
			dir := t.TempDir()
			writeSQLiteProject(t, dir, "3", `"`+tc.dsn+`"`)
			t.Chdir(dir)

			cfg, diags := config.Load("sqletch.yaml")
			if diagnostics.HasErrors(diags) {
				t.Fatalf("config: %v", diags)
			}
			res, err := Run(context.Background(), cfg, ModeGenerate, RunOptions{AllowDestructive: true})
			if err != nil {
				t.Fatalf("Run: %v", err)
			}
			if diagnostics.HasErrors(res.Diags) {
				t.Fatalf("unexpected diagnostics: %v", res.Diags)
			}
			if !sqliteFileHasTable(t, filepath.Join(dir, tc.created), "users") {
				t.Errorf("the dev database was not created at %s next to sqletch.yaml", tc.created)
			}
		})
	}
}

// A plain path is no URI, but joined to the relative config directory "."
// it loses a leading "./": `./file:..%2Fvictim.db` would reach the engine
// as `file:..%2Fvictim.db`, which it reads as a URI, percent-decodes and
// opens in the parent of the project. config.Load checks the path as the
// in-project file named `file:..%2Fvictim.db`; the engine must open that
// one. The engine is the judge: the test looks at which file it created.
func TestRun_SQLitePlainPathNeverBecomesFileURI(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("a file name cannot hold a colon on Windows")
	}
	t.Run("percent-encoded parent", func(t *testing.T) {
		parent := t.TempDir()
		dir := filepath.Join(parent, "proj")
		writeSQLiteProject(t, dir, "3", `"./file:..%2Fvictim.db"`)
		t.Chdir(dir)
		runSQLiteGenerateRelative(t)
		if _, err := os.Stat(filepath.Join(parent, "victim.db")); err == nil {
			t.Fatalf("the engine created %s, outside the project", filepath.Join(parent, "victim.db"))
		}
		if !sqliteFileHasTable(t, filepath.Join(dir, "file:..%2Fvictim.db"), "users") {
			t.Error("the dev database was not created at the in-project path config.Load checked")
		}
	})
	t.Run("absolute path", func(t *testing.T) {
		dir, victim := t.TempDir(), t.TempDir()
		writeSQLiteProject(t, dir, "3", `"./file:`+filepath.ToSlash(victim)+`/esc.db"`)
		inProject := filepath.Join(dir, "file:"+victim)
		if err := os.MkdirAll(inProject, 0o755); err != nil {
			t.Fatal(err)
		}
		t.Chdir(dir)
		runSQLiteGenerateRelative(t)
		if _, err := os.Stat(filepath.Join(victim, "esc.db")); err == nil {
			t.Fatalf("the engine created %s, outside the project", filepath.Join(victim, "esc.db"))
		}
		if !sqliteFileHasTable(t, filepath.Join(inProject, "esc.db"), "users") {
			t.Error("the dev database was not created at the in-project path config.Load checked")
		}
	})
	// Not an escape, but the same loss: a file named `:memory:` is a file.
	t.Run("a file named :memory:", func(t *testing.T) {
		dir := t.TempDir()
		writeSQLiteProject(t, dir, "3", `"./:memory:"`)
		t.Chdir(dir)
		runSQLiteGenerateRelative(t)
		if !sqliteFileHasTable(t, filepath.Join(dir, ":memory:"), "users") {
			t.Error("the dev database was not created at the in-project path config.Load checked")
		}
	})
}

// runSQLiteGenerateRelative loads sqletch.yaml of the working directory by
// its relative path, as the default `--config sqletch.yaml` does, and runs
// generate. It fails the test only after the run, so that the caller can
// still report which file the engine created.
func runSQLiteGenerateRelative(t *testing.T) {
	t.Helper()
	cfg, diags := config.Load("sqletch.yaml")
	if diagnostics.HasErrors(diags) {
		t.Fatalf("config: %v", diags)
	}
	res, err := Run(context.Background(), cfg, ModeGenerate, RunOptions{AllowDestructive: true})
	if err != nil {
		t.Errorf("Run: %v", err)
	} else if diagnostics.HasErrors(res.Diags) {
		t.Errorf("unexpected diagnostics: %v", res.Diags)
	}
}

// `file:localhost/abs/x.db` is a RELATIVE path whose first segment is
// named "localhost": config.Load checks it as <project>/localhost/abs/x.db.
// The engine must open that same file, never /abs/x.db (which is what
// `file://localhost/abs/x.db` names).
func TestRun_SQLiteFileURILocalhostSegmentStaysInProject(t *testing.T) {
	for _, configPath := range []string{"relative", "absolute"} {
		t.Run(configPath+" config path", func(t *testing.T) {
			dir, victim := t.TempDir(), t.TempDir()
			writeSQLiteProject(t, dir, "3", `"file:localhost`+filepath.ToSlash(victim)+`/esc.db"`)
			inProject := filepath.Join(dir, "localhost", victim)
			if err := os.MkdirAll(inProject, 0o755); err != nil {
				t.Fatal(err)
			}
			path := filepath.Join(dir, "sqletch.yaml")
			if configPath == "relative" {
				t.Chdir(dir)
				path = "sqletch.yaml"
			}

			cfg, diags := config.Load(path)
			if diagnostics.HasErrors(diags) {
				t.Fatalf("config: %v", diags)
			}
			res, err := Run(context.Background(), cfg, ModeGenerate, RunOptions{AllowDestructive: true})
			if _, statErr := os.Stat(filepath.Join(victim, "esc.db")); statErr == nil {
				t.Fatalf("the engine created %s, outside the project", filepath.Join(victim, "esc.db"))
			}
			if err != nil {
				t.Fatalf("Run: %v", err)
			}
			if diagnostics.HasErrors(res.Diags) {
				t.Fatalf("unexpected diagnostics: %v", res.Diags)
			}
			if !sqliteFileHasTable(t, filepath.Join(inProject, "esc.db"), "users") {
				t.Error("the dev database was not created at the in-project path config.Load checked")
			}
		})
	}
}

// Schema files that hold no statement reset nothing, yet the run would
// describe queries against whatever the database at database.dsn
// contains and write its tables into the committed catalog. A
// user-supplied dsn is therefore refused with SQLETCH204 without
// --allow-destructive whether or not the schema holds a statement, on
// every path that acquires the database.
func TestRun_UserDSNRefusedWithEmptySchema(t *testing.T) {
	for _, schema := range []string{"", " \n\t\n"} {
		for _, mode := range []Mode{ModeGenerate, ModeCheck, ModeCheckExhaustive} {
			dir := t.TempDir()
			cfgPath := writeSQLiteProject(t, dir, "3", "dev.sqlite3")
			if err := os.WriteFile(filepath.Join(dir, "db", "schema.sql"), []byte(schema), 0o644); err != nil {
				t.Fatal(err)
			}
			// The query reads a table only the pre-existing database has.
			if err := os.WriteFile(filepath.Join(dir, "queries", "q.sql"),
				[]byte("-- name: ListKeep :many\nSELECT k.id FROM keep AS k LIMIT 10;\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			dbPath := filepath.Join(dir, "dev.sqlite3")
			seedSQLiteFile(t, dbPath)

			cfg, diags := config.Load(cfgPath)
			if diagnostics.HasErrors(diags) {
				t.Fatalf("config: %v", diags)
			}
			res, err := Run(context.Background(), cfg, mode, RunOptions{})
			if err != nil {
				t.Fatalf("mode %v: the refusal must be a diagnostic, not an environment error: %v", mode, err)
			}
			d := findCode(res.Diags, diagnostics.CodeDestructiveReset)
			if d == nil {
				t.Fatalf("mode %v, schema %q: want %s, got %v", mode, schema, diagnostics.CodeDestructiveReset, res.Diags)
			}
			if d.Span.File != cfgPath {
				t.Errorf("span file = %q, want the config file %q", d.Span.File, cfgPath)
			}
			if !strings.Contains(d.Hint, "--allow-destructive") {
				t.Errorf("hint must point at the opt-in flag: %q", d.Hint)
			}
			if _, err := os.Stat(filepath.Join(dir, ".sqletch", "cache", "catalog.json")); err == nil {
				t.Errorf("mode %v: the database's schema was written to the committed catalog despite the refusal", mode)
			}
			if !sqliteFileHasTable(t, dbPath, "keep") {
				t.Error("pre-existing data was destroyed despite the refusal")
			}
		}
	}
}

// explain --analyze acquires the database too: same refusal, same code.
func TestExplainAnalyze_UserDSNRefusedWithEmptySchema(t *testing.T) {
	dir := t.TempDir()
	cfgPath := writeSQLiteProject(t, dir, "3", "dev.sqlite3")
	if err := os.WriteFile(filepath.Join(dir, "db", "schema.sql"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "queries", "q.sql"),
		[]byte("-- name: ListKeep :many\nSELECT k.id FROM keep AS k LIMIT 10;\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	seedSQLiteFile(t, filepath.Join(dir, "dev.sqlite3"))

	var out, errW bytes.Buffer
	code := Explain(context.Background(), cfgPath, nil, ExplainOptions{Analyze: true}, &out, &errW)
	if code != ExitDiagnostics || !strings.Contains(errW.String(), string(diagnostics.CodeDestructiveReset)) {
		t.Fatalf("exit %d, want %d with %s\nstdout: %s\nstderr: %s",
			code, ExitDiagnostics, diagnostics.CodeDestructiveReset, out.String(), errW.String())
	}
	if strings.Contains(out.String(), "keep") {
		t.Errorf("a plan over the database's own table was printed despite the refusal:\n%s", out.String())
	}

	// With the opt-in the database is used as it is.
	out.Reset()
	errW.Reset()
	code = Explain(context.Background(), cfgPath, nil, ExplainOptions{Analyze: true, AllowDestructive: true}, &out, &errW)
	if code != ExitOK {
		t.Fatalf("explain --analyze --allow-destructive: exit %d\n%s%s", code, out.String(), errW.String())
	}
}
