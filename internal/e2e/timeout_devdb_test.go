//go:build devdb

package e2e_test

// Query timeouts (design 23) against real engines: the generated
// method's context deadline must actually stop a slow statement on
// every dialect's driver and surface as THAT DRIVER's documented expiry
// error (design 23 §5 — generated code passes driver errors through
// unchanged, so the table there is pinned here); the
// config-level default must apply to queries without a directive;
// `@timeout none` must opt out of it; a caller's shorter deadline must
// still win; and a generous deadline must not cut off row iteration.
//
// Each suite runs the real CLI pipeline (cold generate against the dev
// database), compiles the generated package into a throwaway module,
// and runs it against the same database.

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/moznion/go-sqletch/internal/cli"
	"github.com/moznion/go-sqletch/internal/devdb"
)

// timeoutDialect is everything dialect-specific about a timeout suite.
type timeoutDialect struct {
	name          string
	serverVersion string
	acquire       func(t *testing.T, ctx context.Context, dir string) (dsn string, cleanup func())
	// runDSN maps the config DSN to what the harness main opens.
	runDSN   func(dsn string) string
	schema   string
	queries  map[string]string // file stem -> template
	requires []string          // module paths copied from the parent go.mod
	// open is the main's import block additions plus an `open` func
	// returning the generated Queries and a raw exec function.
	imports []string
	open    string
	// expiry, when set, is Go source for `func deadline(error) bool` and
	// `func canceled(error) bool` replacing the defaults
	// (errors.Is context.DeadlineExceeded / context.Canceled) — the
	// driver's documented error for an expired / cancelled context.
	expiry string
	// extra, when set, is Go source for `func extra(ctx, dsn)`: further
	// driver-specific checks run at the end of main.
	extra string
	// explainAnalyze: the dialect has EXPLAIN ANALYZE, so the generated
	// ExplainSlow with opts.Analyze really runs the slow statement and
	// must expire under Slow's deadline (design 22 §6.1). Without it the
	// call is refused with ErrExplainUnsupported before any DB work.
	explainAnalyze bool
	// unit is the "amount" that makes the slow statement take a short
	// while (it is doubled until a run exceeds the default timeout);
	// huge makes it outlast every deadline in the suite.
	amountType, unit, huge string
}

// timeoutDefault is query_timeout.default in every suite. SlowNone
// must outlast it to prove the opt-out.
const timeoutDefault = 400 * time.Millisecond

func TestQueryTimeoutPostgres(t *testing.T) {
	sleep := "SELECT 1 AS one FROM (SELECT pg_sleep(:amount)) AS s;\n"
	runTimeoutSuite(t, timeoutDialect{
		name:          "postgres",
		serverVersion: "16",
		acquire: func(t *testing.T, ctx context.Context, _ string) (string, func()) {
			dsn, cleanup, err := devdb.AcquireDSN(ctx, devdb.Config{
				DSN:              os.Getenv("SQLETCH_TEST_DSN"),
				AllowDestructive: true,
				ServerVersion:    "16",
			})
			if err != nil {
				t.Fatalf("acquire: %v", err)
			}
			return dsn, cleanup
		},
		runDSN:   func(dsn string) string { return dsn },
		schema:   "CREATE TABLE items (id bigint PRIMARY KEY, label text NOT NULL);\n",
		queries:  timeoutQueries("", sleep, "UPDATE items SET label = label WHERE id > 0;\n"),
		requires: []string{"github.com/jackc/pgx/v5"},
		imports: []string{`"github.com/jackc/pgx/v5/pgxpool"`, `"github.com/jackc/pgx/v5"`,
			`"github.com/jackc/pgx/v5/pgconn"`, `"github.com/jackc/pgx/v5/pgconn/ctxwatch"`},
		extra:          pgCancelRequestCheck,
		explainAnalyze: true,
		// A pool, as in production: pgx closes a single connection whose
		// query was interrupted by its context, and the pool replaces it.
		open: `
func open(ctx context.Context, dsn string) (*gen.Queries, func(string) error) {
	pool, err := pgxpool.New(ctx, dsn)
	die(err)
	return gen.New(pool), func(s string) error { _, err := pool.Exec(ctx, s); return err }
}
`,
		amountType: "float64", unit: "0.1", huge: "30",
	})
}

func TestQueryTimeoutMySQL(t *testing.T) {
	sleep := "SELECT SLEEP(:amount) AS slept;\n"
	runTimeoutSuite(t, timeoutDialect{
		name:          "mysql",
		serverVersion: "8.4",
		acquire: func(t *testing.T, ctx context.Context, _ string) (string, func()) {
			dsn, cleanup, err := devdb.AcquireMySQLDSN(ctx, devdb.Config{
				DSN:              os.Getenv("SQLETCH_TEST_MYSQL_DSN"),
				AllowDestructive: true,
				ServerVersion:    "8.4",
			})
			if err != nil {
				t.Fatalf("acquire: %v", err)
			}
			return dsn, cleanup
		},
		runDSN:         func(dsn string) string { return dsn },
		schema:         "CREATE TABLE items (id BIGINT PRIMARY KEY, label VARCHAR(64) NOT NULL);\n",
		queries:        timeoutQueries("-- @param amount: double\n", sleep, "UPDATE items SET label = label WHERE id > 0;\n"),
		requires:       []string{"github.com/go-sql-driver/mysql"},
		imports:        []string{`"database/sql"`, `_ "github.com/go-sql-driver/mysql"`},
		open:           sqlOpen("mysql", "dsn"),
		extra:          mysqlRollbackLostCheck,
		explainAnalyze: true,
		amountType:     "float64", unit: "0.1", huge: "30",
	})
}

// SQLite has no sleep function: the slow statement is a recursive CTE
// counting to :amount, interrupted by the driver on context expiry.
func TestQueryTimeoutSQLite(t *testing.T) {
	count := "-- @column total: integer\n" +
		"WITH RECURSIVE c(x) AS (SELECT 1 UNION ALL SELECT x + 1 FROM c WHERE x < :amount)\n" +
		"SELECT count(*) AS total FROM c;\n"
	runTimeoutSuite(t, timeoutDialect{
		name:          "sqlite",
		serverVersion: "3",
		acquire: func(_ *testing.T, _ context.Context, dir string) (string, func()) {
			return filepath.Join(dir, "dev.sqlite3"), func() {}
		},
		runDSN:   func(dsn string) string { return "file:" + dsn },
		schema:   "CREATE TABLE items (id INTEGER PRIMARY KEY, label TEXT NOT NULL);\n",
		queries:  timeoutQueries("-- @param amount: integer\n", count, "UPDATE items SET label = label WHERE id > 0;\n"),
		requires: []string{"github.com/ncruces/go-sqlite3"},
		imports: []string{`"database/sql"`, `"github.com/ncruces/go-sqlite3"`,
			`_ "github.com/ncruces/go-sqlite3/driver"`},
		open: sqlOpen("sqlite3", "dsn"),
		// ncruces/go-sqlite3 stops the statement on context expiry via
		// sqlite3_interrupt and reports SQLITE_INTERRUPT WITHOUT the
		// context's error (design 23 §5). Pinned both ways, so a driver
		// upgrade that starts wrapping the context error is noticed.
		expiry: `
func deadline(err error) bool {
	return errors.Is(err, sqlite3.INTERRUPT) && !errors.Is(err, context.DeadlineExceeded)
}

func canceled(err error) bool {
	return errors.Is(err, sqlite3.INTERRUPT) && !errors.Is(err, context.Canceled)
}
`,
		amountType: "int64", unit: "100000", huge: "1000000000000",
	})
}

// pgCancelRequestCheck pins pgx's opt-in CancelRequestContextWatcherHandler
// (design 23 §5): on expiry the server cancels the statement (SQLSTATE
// 57014, a *PgError — NOT context.DeadlineExceeded) and the single
// connection survives, so the next generated call on it succeeds.
const pgCancelRequestCheck = `
func extra(ctx context.Context, dsn string) {
	cfg, err := pgx.ParseConfig(dsn)
	die(err)
	cfg.BuildContextWatcherHandler = func(pc *pgconn.PgConn) ctxwatch.Handler {
		return &pgconn.CancelRequestContextWatcherHandler{Conn: pc, DeadlineDelay: time.Second}
	}
	conn, err := pgx.ConnectConfig(ctx, cfg)
	die(err)
	defer conn.Close(ctx)
	q := gen.New(conn)
	for i := 0; i < 3; i++ {
		_, err := q.Slow(ctx, gen.SlowParams{Amount: 30})
		var pgErr *pgconn.PgError
		expect(errors.As(err, &pgErr) && pgErr.Code == "57014",
			"cancel-request handler: want *PgError 57014, got %T %v", err, err)
		expect(!errors.Is(err, context.DeadlineExceeded),
			"cancel-request handler: 57014 now wraps DeadlineExceeded (driver changed; update design 23 §5): %v", err)
		expect(!conn.IsClosed(), "cancel-request handler: connection closed after timeout %d", i)
	}
	rows, err := q.Fast(ctx, gen.FastParams{})
	die(err)
	expect(len(rows) == 3, "cancel-request handler: next call on the surviving conn got %d rows", len(rows))

	// Design 22 §6.2. The connection survives the expiry, so the
	// rollback after an ANALYZE succeeds and nothing but the server's
	// error is reported.
	analyze := sqletchruntime.ExplainOptions{Analyze: true}
	_, err = q.ExplainSlow(ctx, gen.SlowParams{Amount: 30}, analyze)
	var pgErr *pgconn.PgError
	expect(errors.As(err, &pgErr) && pgErr.Code == "57014" && !errors.Is(err, sqletchruntime.ErrExplainRollback),
		"cancel-request handler, ANALYZE: want only *PgError 57014, got %T %v", err, err)
	expect(!conn.IsClosed(), "cancel-request handler: connection closed after an expired ANALYZE")

	// pgx's default handler closes the connection on expiry: the
	// rollback cannot be sent. That is reported beside the expiry, for
	// a transaction of sqletch's own and for a savepoint in a caller's.
	own, err := pgx.Connect(ctx, dsn)
	die(err)
	defer own.Close(ctx)
	_, err = gen.New(own).ExplainSlow(ctx, gen.SlowParams{Amount: 30}, analyze)
	expect(deadline(err) && errors.Is(err, sqletchruntime.ErrExplainRollback),
		"default handler, ANALYZE: want the expiry and ErrExplainRollback, got %T %v", err, err)
	callers, err := pgx.Connect(ctx, dsn)
	die(err)
	defer callers.Close(ctx)
	tx, err := callers.Begin(ctx)
	die(err)
	took, err := timed(func() error {
		_, err := gen.New(tx).ExplainSlow(ctx, gen.SlowParams{Amount: 30}, analyze)
		return err
	})
	expect(deadline(err) && errors.Is(err, sqletchruntime.ErrExplainRollback),
		"default handler, ANALYZE in a caller's tx: want the expiry and ErrExplainRollback, got %T %v", err, err)
	expect(took < 5*time.Second, "ANALYZE in a caller's tx: took %v under a 200ms deadline", took)
	expect(tx.Commit(ctx) != nil, "the caller's transaction is gone with its connection")
}
`

// mysqlRollbackLostCheck pins design 22 §6.2 on go-sql-driver/mysql,
// which closes the connection when the context expires: the ROLLBACK TO
// SAVEPOINT in a caller's transaction cannot be sent, and the caller
// learns that beside the expiry.
const mysqlRollbackLostCheck = `
func extra(ctx context.Context, dsn string) {
	db, err := sql.Open("mysql", dsn)
	die(err)
	defer db.Close()
	tx, err := db.BeginTx(ctx, nil)
	die(err)
	took, err := timed(func() error {
		_, err := gen.New(tx).ExplainSlow(ctx, gen.SlowParams{Amount: 30}, sqletchruntime.ExplainOptions{Analyze: true})
		return err
	})
	expect(deadline(err) && errors.Is(err, sqletchruntime.ErrExplainRollback),
		"ANALYZE in a caller's tx: want the expiry and ErrExplainRollback, got %T %v", err, err)
	expect(took < 5*time.Second, "ANALYZE in a caller's tx: took %v under a 200ms deadline", took)
	expect(tx.Commit() != nil, "the caller's transaction is gone with its connection")
}
`

func sqlOpen(driver, dsnExpr string) string {
	return `
func open(ctx context.Context, dsn string) (*gen.Queries, func(string) error) {
	db, err := sql.Open("` + driver + `", ` + dsnExpr + `)
	die(err)
	return gen.New(db), func(s string) error { _, err := db.ExecContext(ctx, s); return err }
}
`
}

// timeoutQueries builds the shared query set over one dialect's slow
// statement (which binds :amount) and a no-op UPDATE.
func timeoutQueries(paramHint, slow, update string) map[string]string {
	return map[string]string{
		"slow":         "-- name: Slow :one\n-- @timeout 200ms\n" + paramHint + slow,
		"slow_default": "-- name: SlowDefault :one\n" + paramHint + slow,
		"slow_none":    "-- name: SlowNone :one\n-- @timeout none\n" + paramHint + slow,
		"slow_long":    "-- name: SlowLong :one\n-- @timeout 1m\n" + paramHint + slow,
		"fast":         "-- name: Fast :many\n-- @timeout 5s\nSELECT id, label FROM items ORDER BY id;\n",
		"touch":        "-- name: Touch :execrows\n-- @timeout 5s\n" + update,
	}
}

func runTimeoutSuite(t *testing.T, d timeoutDialect) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()

	dir := t.TempDir()
	dsn, cleanup := d.acquire(t, ctx, dir)
	defer cleanup()

	writeFile(t, dir, "db/schema.sql", d.schema)
	for stem, q := range d.queries {
		writeFile(t, dir, "queries/"+stem+".sql", q)
	}
	writeFile(t, dir, "sqletch.yaml", `version: 1
dialect: `+d.name+`
server_version: "`+d.serverVersion+`"
database:
  dsn: `+dsn+`
schema:
  files: [db/schema.sql]
targets:
  - queries: [queries/*.sql]
    output:
      package: gen
      path: gen
query_timeout:
  default: `+timeoutDefault.String()+`
`)
	var out, errW bytes.Buffer
	if code := cli.Generate(ctx, filepath.Join(dir, "sqletch.yaml"), false,
		cli.RunOptions{AllowDestructive: true}, &out, &errW); code != cli.ExitOK {
		t.Fatalf("generate: exit %d\n%s%s", code, out.String(), errW.String())
	}
	// The emitted deadlines are part of the contract: pin them.
	for file, want := range map[string]string{
		"gen/slow.sql.gen.go":         "context.WithTimeout(ctx, 200*time.Millisecond)",
		"gen/slow_default.sql.gen.go": "context.WithTimeout(ctx, 400*time.Millisecond)",
		"gen/slow_long.sql.gen.go":    "context.WithTimeout(ctx, 1*time.Minute)",
		"gen/fast.sql.gen.go":         "context.WithTimeout(ctx, 5*time.Second)",
	} {
		if src := readFile(t, dir, file); !strings.Contains(src, want) {
			t.Errorf("%s lacks %q:\n%s", file, want, src)
		}
	}
	if src := readFile(t, dir, "gen/slow_none.sql.gen.go"); strings.Contains(src, "WithTimeout") {
		t.Errorf("@timeout none still emitted a deadline:\n%s", src)
	}

	repoRoot, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}
	parentMod, err := os.ReadFile(filepath.Join(repoRoot, "go.mod"))
	if err != nil {
		t.Fatal(err)
	}
	var req strings.Builder
	for _, mod := range append([]string{"github.com/moznion/go-optional"}, d.requires...) {
		m := regexp.MustCompile(regexp.QuoteMeta(mod) + ` (v[0-9A-Za-z.\-+]+)`).FindStringSubmatch(string(parentMod))
		if m == nil {
			t.Fatalf("%s version not found in parent go.mod", mod)
		}
		req.WriteString("\t" + mod + " " + m[1] + "\n")
	}
	writeFile(t, dir, "go.mod", "module sqletchgen\n\ngo 1.24\n\nrequire (\n"+req.String()+
		"\tgithub.com/moznion/go-sqletch v0.0.0\n)\n\n"+
		"replace github.com/moznion/go-sqletch => "+repoRoot+"\n")
	parentSum, err := os.ReadFile(filepath.Join(repoRoot, "go.sum"))
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, dir, "go.sum", string(parentSum))

	main := timeoutMain
	main = strings.Replace(main, "//IMPORTS", "\t"+strings.Join(d.imports, "\n\t"), 1)
	expiry := d.expiry
	if expiry == "" {
		expiry = "\nfunc deadline(err error) bool { return errors.Is(err, context.DeadlineExceeded) }\n" +
			"\nfunc canceled(err error) bool { return errors.Is(err, context.Canceled) }\n"
	}
	extra := d.extra
	if extra == "" {
		extra = "\nfunc extra(context.Context, string) {}\n"
	}
	main = strings.Replace(main, "//OPEN", d.open+expiry+extra, 1)
	explain := explainUnsupported
	if d.explainAnalyze {
		explain = explainAnalyzeDeadline
	}
	main = strings.Replace(main, "\t//EXPLAIN\n", explain, 1)
	main = strings.NewReplacer("AMOUNT_T", d.amountType, "UNIT", d.unit, "HUGE", d.huge,
		"DEFAULT_MS", timeoutDefault.String()).Replace(main)
	writeFile(t, dir, "main.go", main)

	run := func(args ...string) string {
		c := exec.CommandContext(ctx, "go", args...)
		c.Dir = dir
		c.Env = append(os.Environ(), "GOFLAGS=-mod=mod", "SQLETCH_TIMEOUT_DSN="+d.runDSN(dsn))
		b, err := c.CombinedOutput()
		if err != nil {
			t.Fatalf("go %s failed: %v\n%s", strings.Join(args, " "), err, b)
		}
		return string(b)
	}
	run("mod", "tidy")
	if got := run("run", "."); !strings.Contains(got, "TIMEOUT-OK") {
		t.Fatalf("harness did not report success:\n%s", got)
	}
}

// explainAnalyzeDeadline: an ANALYZE executes the statement, so
// ExplainSlow must expire under Slow's 200ms deadline with the driver's
// documented error (design 22 §6.1) — not run the 30s statement to the
// end. Explain reports no exec event, so the observer count is unchanged.
const explainAnalyzeDeadline = `	// 3c. EXPLAIN ANALYZE is bound by the query's deadline.
	took, err = timed(func() error {
		_, err := q.ExplainSlow(ctx, gen.SlowParams{Amount: huge}, sqletchruntime.ExplainOptions{Analyze: true})
		return err
	})
	expect(deadline(err), "ExplainSlow analyze: unexpected error %T %v", err, err)
	expect(took < 5*time.Second, "ExplainSlow analyze: took %v under a 200ms deadline", took)
`

// explainUnsupported: no EXPLAIN ANALYZE (SQLite) — refused up front.
const explainUnsupported = `	// 3c. No EXPLAIN ANALYZE on this dialect: refused before any DB work.
	_, err = q.ExplainSlow(ctx, gen.SlowParams{Amount: huge}, sqletchruntime.ExplainOptions{Analyze: true})
	expect(errors.Is(err, sqletchruntime.ErrExplainUnsupported), "ExplainSlow analyze: unexpected error %T %v", err, err)
`

const timeoutMain = `package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"time"

	sqletchruntime "github.com/moznion/go-sqletch/runtime"

	gen "sqletchgen/gen"
//IMPORTS
)

func die(err error) {
	if err != nil {
		fmt.Fprintln(os.Stderr, "FATAL:", err)
		os.Exit(1)
	}
}

func expect(cond bool, format string, args ...any) {
	if !cond {
		fmt.Fprintf(os.Stderr, "EXPECT FAILED: "+format+"\n", args...)
		os.Exit(1)
	}
}
//OPEN
// obs records exec events that carried an error: a deadline is an
// execution failure and must be observed like any other (design 18),
// with the same driver error the caller gets.
type obs struct{ execErrs []error }

func (o *obs) ObserveCompose(string, sqletchruntime.ShapeKey, bool) {}
func (o *obs) ObserveExec(_ context.Context, _, _ string, _ time.Duration, _ int64, err error) {
	if err != nil {
		o.execErrs = append(o.execErrs, err)
	}
}
func (o *obs) ObserveReject(context.Context, string, error) {}

type amountT = AMOUNT_T

func timed(f func() error) (time.Duration, error) {
	start := time.Now()
	err := f()
	return time.Since(start), err
}

func main() {
	ctx := context.Background()
	q, execRaw := open(ctx, os.Getenv("SQLETCH_TIMEOUT_DSN"))
	die(execRaw("DELETE FROM items"))
	die(execRaw("INSERT INTO items (id, label) VALUES (1, 'a'), (2, 'β'), (3, '')"))
	ob := &obs{}
	q.SetObserver(ob)
	defaultTimeout, err := time.ParseDuration("DEFAULT_MS")
	die(err)
	const huge amountT = HUGE

	// 1. The directive's deadline stops a statement that would outlast it.
	took, err := timed(func() error { _, err := q.Slow(ctx, gen.SlowParams{Amount: huge}); return err })
	expect(deadline(err), "Slow: unexpected error %T %v", err, err)
	expect(took < 5*time.Second, "Slow: took %v under a 200ms deadline", took)

	// 2. No directive: the config default applies.
	took, err = timed(func() error { _, err := q.SlowDefault(ctx, gen.SlowDefaultParams{Amount: huge}); return err })
	expect(deadline(err), "SlowDefault: unexpected error %T %v", err, err)
	expect(took < 5*time.Second, "SlowDefault: took %v under the default deadline", took)

	// 3. A caller's shorter deadline wins over a generous directive.
	short, cancel := context.WithTimeout(ctx, 200*time.Millisecond)
	took, err = timed(func() error { _, err := q.SlowLong(short, gen.SlowLongParams{Amount: huge}); return err })
	cancel()
	expect(deadline(err), "SlowLong: unexpected error %T %v", err, err)
	expect(took < 5*time.Second, "SlowLong: took %v under the caller's 200ms deadline", took)

	// 3b. A caller cancelling mid-statement: the driver's cancel error.
	cctx, ccancel := context.WithCancel(ctx)
	timer := time.AfterFunc(200*time.Millisecond, ccancel)
	took, err = timed(func() error { _, err := q.SlowNone(cctx, gen.SlowNoneParams{Amount: huge}); return err })
	timer.Stop()
	ccancel()
	expect(canceled(err), "SlowNone cancelled: unexpected error %T %v", err, err)
	expect(took < 5*time.Second, "SlowNone cancelled: took %v after a 200ms cancel", took)

	//EXPLAIN

	// 4. @timeout none opts out of the default: grow the work until one
	// successful run outlasts the default by a margin.
	amount := amountT(UNIT)
	var longest time.Duration
	for i := 0; i < 24 && longest < defaultTimeout+defaultTimeout/2; i++ {
		took, err := timed(func() error { _, err := q.SlowNone(ctx, gen.SlowNoneParams{Amount: amount}); return err })
		die(err)
		longest = took
		amount *= 2
	}
	expect(longest >= defaultTimeout+defaultTimeout/2,
		"SlowNone never outlasted the %v default (longest %v)", defaultTimeout, longest)

	// 5. A generous deadline must not cut off row iteration or scanning.
	rows, err := q.Fast(ctx, gen.FastParams{})
	die(err)
	expect(len(rows) == 3, "Fast: got %d rows", len(rows))
	n, err := q.Touch(ctx, gen.TouchParams{})
	die(err)
	expect(n >= 0, "Touch: rows affected %d", n)

	// Three deadline failures and one cancel, each observed as an exec
	// error carrying the same driver error.
	expect(len(ob.execErrs) == 4, "observer saw %d exec errors, want 4: %v", len(ob.execErrs), ob.execErrs)
	for i, e := range ob.execErrs[:3] {
		expect(deadline(e), "observed error %d: %T %v", i, e, e)
	}
	expect(canceled(ob.execErrs[3]), "observed cancel: %T %v", ob.execErrs[3], ob.execErrs[3])

	extra(ctx, os.Getenv("SQLETCH_TIMEOUT_DSN"))
	fmt.Println("TIMEOUT-OK")
}
`
