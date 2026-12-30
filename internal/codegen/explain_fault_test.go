package codegen

import (
	"os"
	"os/exec"
	"strings"
	"testing"

	"github.com/moznion/go-sqletch/internal/diagnostics"
	"github.com/moznion/go-sqletch/internal/dialect"
	"github.com/moznion/go-sqletch/internal/dialect/mysql"
	"github.com/moznion/go-sqletch/internal/dialect/postgres"
	"github.com/moznion/go-sqletch/internal/template"
	"github.com/moznion/go-sqletch/runtime"
)

// TestGenerate_ExplainRollbackFaults runs the generated Explain<Query>
// with Analyze against a fake pgx DBTX and a database/sql driver stub
// that fail where a server would not on demand (design 22 §6.2): the
// EXPLAIN, the rollback, both. All four scopes are covered: a pgx
// transaction of sqletch's own, a savepoint in a caller's pgx.Tx, a
// database/sql transaction of sqletch's own, a savepoint in a caller's
// *sql.Tx. A fifth scope is a caller's *sql.Tx begun under the call's
// own context, which database/sql ends when that context does.
func TestGenerate_ExplainRollbackFaults(t *testing.T) {
	const tmpl = "-- name: Ids :many\nSELECT t.id FROM t;\n"
	one := func(opts Options, tm dialect.TypeMap, profile dialect.LexerProfile, ref dialect.TypeRef) map[string][]byte {
		f, ds := template.NewScanner(profile).ScanFile("t.sql", []byte(tmpl))
		if len(ds) != 0 {
			t.Fatal(ds)
		}
		q := f.Queries[0]
		files, diags := Generate(opts, tm, []QueryInput{{
			Q: q, Frags: BuildFrags(profile, q),
			Columns:  []dialect.ColumnDesc{{Name: "id", Type: ref}},
			Nullable: []bool{false}, ParamTypes: map[string]dialect.TypeRef{},
		}})
		if diagnostics.HasErrors(diags) {
			t.Fatal(diags)
		}
		return files
	}
	big, ok := mysql.TypeMap{}.TypeByName("bigint")
	if !ok {
		t.Fatal("mysql bigint type")
	}
	pkgs := map[string]map[string][]byte{
		"pg":         one(Options{Package: "gen"}, postgres.TypeMap{}, postgres.Profile{}, dialect.TypeRef{OID: 20}),
		"my":         one(Options{Package: "gen", Style: runtime.StyleQuestion, Explain: runtime.ExplainMySQL}, mysql.TypeMap{}, mysql.Profile{}, big),
		"cmd/faults": {"main.go": []byte(explainFaultMain)},
	}
	dir := writeGeneratedModule(t, pkgs)
	cmd := exec.Command("go", "run", "./cmd/faults")
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GOFLAGS=-mod=readonly", "GOPROXY=off")
	out, err := cmd.CombinedOutput()
	if err != nil || !strings.Contains(string(out), "FAULTS-OK") {
		t.Fatalf("fault harness failed: %v\n%s", err, out)
	}
}

// explainFaultMain drives both generated packages. Every check goes
// through errors.Is: the test states what a caller can ask of the
// error, not how it is spelled.
const explainFaultMain = `package main

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	sqletchruntime "github.com/moznion/go-sqletch/runtime"

	mygen "sqletchgen/my"
	pggen "sqletchgen/pg"
)

var (
	errExplain  = errors.New("fault: explain")
	errRollback = errors.New("fault: rollback")
	failed      bool
)

func expect(ok bool, format string, args ...any) {
	if !ok {
		failed = true
		fmt.Printf("FAIL: "+format+"\n", args...)
	}
}

type ctxKey struct{}

// fault is what one call makes the fake database do.
type fault struct {
	explain  error // the EXPLAIN's error
	rollback error // the rollback's error
	// cancel, when set, is called by the EXPLAIN, which then fails with
	// the context's error: the call's context ends mid-statement.
	cancel context.CancelFunc
	// wait is how long the EXPLAIN stays in the driver after cancel:
	// time for database/sql to mark a transaction begun under the
	// cancelled context as done before the rollback is asked for.
	wait time.Duration
	// during, when set, is called by the EXPLAIN, which then stays in
	// the driver for wait and succeeds.
	during func()
	// cleanup is the context the rollback ran under (nil when the
	// driver interface carries none).
	cleanup context.Context
	sent    []string
}

func (f *fault) query(ctx context.Context) error {
	if f.cancel != nil {
		f.cancel()
		time.Sleep(f.wait)
		return ctx.Err()
	}
	if f.during != nil {
		f.during()
		time.Sleep(f.wait)
	}
	return f.explain
}

// --- pgx -----------------------------------------------------------

type pgRows struct {
	pgx.Rows
	n int
}

func (r *pgRows) Close()     {}
func (r *pgRows) Err() error { return nil }
func (r *pgRows) Next() bool { r.n++; return r.n == 1 }
func (r *pgRows) Scan(dest ...any) error {
	*dest[0].(*string) = "Seq Scan"
	return nil
}

// pgTx is a pgx.Tx: the caller's transaction (savepoint statements via
// Exec) or the one a pool's Begin returns (Rollback).
type pgTx struct {
	pgx.Tx
	f *fault
}

func (t *pgTx) Exec(ctx context.Context, q string, _ ...any) (pgconn.CommandTag, error) {
	t.f.sent = append(t.f.sent, strings.Fields(q)[0])
	if strings.HasPrefix(q, "ROLLBACK TO SAVEPOINT ") {
		t.f.cleanup = ctx
		return pgconn.CommandTag{}, t.f.rollback
	}
	return pgconn.CommandTag{}, nil
}

func (t *pgTx) Query(ctx context.Context, _ string, _ ...any) (pgx.Rows, error) {
	if err := t.f.query(ctx); err != nil {
		return nil, err
	}
	return &pgRows{}, nil
}

func (t *pgTx) Rollback(ctx context.Context) error {
	t.f.sent = append(t.f.sent, "ROLLBACK")
	t.f.cleanup = ctx
	return t.f.rollback
}

// pgPool has Begin but is no pgx.Tx.
type pgPool struct{ f *fault }

func (p pgPool) Exec(context.Context, string, ...any) (pgconn.CommandTag, error) {
	return pgconn.CommandTag{}, errors.New("unexpected Exec on the pool")
}
func (p pgPool) Query(context.Context, string, ...any) (pgx.Rows, error) {
	return nil, errors.New("ANALYZE ran outside a transaction")
}
func (p pgPool) QueryRow(context.Context, string, ...any) pgx.Row { return nil }
func (p pgPool) Begin(context.Context) (pgx.Tx, error)            { return &pgTx{f: p.f}, nil }

// --- database/sql --------------------------------------------------

type stubDriver struct{}

var current *fault

func (stubDriver) Open(string) (driver.Conn, error) { return stubConn{}, nil }

type stubConn struct{}

// IsValid and ResetSession make database/sql keep the connection when
// it rolls a transaction back because its context ended, as it does for
// go-sql-driver/mysql.
func (stubConn) IsValid() bool                      { return true }
func (stubConn) ResetSession(context.Context) error { return nil }

func (stubConn) Prepare(string) (driver.Stmt, error) { return nil, errors.New("no prepare") }
func (stubConn) Close() error                        { return nil }
func (stubConn) Begin() (driver.Tx, error)           { return stubTx{}, nil }
func (stubConn) BeginTx(context.Context, driver.TxOptions) (driver.Tx, error) {
	return stubTx{}, nil
}

func (stubConn) ExecContext(ctx context.Context, q string, _ []driver.NamedValue) (driver.Result, error) {
	current.sent = append(current.sent, strings.Fields(q)[0])
	if strings.HasPrefix(q, "ROLLBACK TO SAVEPOINT ") {
		current.cleanup = ctx
		return nil, current.rollback
	}
	return driver.RowsAffected(0), nil
}

func (stubConn) QueryContext(ctx context.Context, _ string, _ []driver.NamedValue) (driver.Rows, error) {
	if err := current.query(ctx); err != nil {
		return nil, err
	}
	return &stubRows{}, nil
}

type stubTx struct{}

// Commit is only ever the caller's: every scope checks what was sent.
func (stubTx) Commit() error {
	current.sent = append(current.sent, "COMMIT")
	return nil
}
func (stubTx) Rollback() error {
	current.sent = append(current.sent, "ROLLBACK")
	return current.rollback
}

type stubRows struct{ n int }

func (*stubRows) Columns() []string { return []string{"EXPLAIN"} }
func (*stubRows) Close() error      { return nil }
func (r *stubRows) Next(dest []driver.Value) error {
	if r.n++; r.n > 1 {
		return io.EOF
	}
	dest[0] = "-> Table scan"
	return nil
}

// --- the cases -----------------------------------------------------

type scope struct {
	name string
	// call runs ExplainIds with Analyze under ctx against f.
	call func(ctx context.Context, f *fault) (sqletchruntime.Plan, error)
	// own: the transaction is sqletch's, opened under the call's
	// context; else a savepoint in a caller's transaction.
	own bool
	// hasCleanupCtx: the driver interface hands the rollback a context.
	hasCleanupCtx bool
	// txEndsWithCall: the caller's transaction was begun under the
	// call's context, so database/sql ends it when that context does.
	txEndsWithCall bool
}

// idle waits until database/sql holds no connection: a rollback it
// runs on its own after a context ended has returned by then.
func idle(db *sql.DB) {
	for end := time.Now().Add(5 * time.Second); db.Stats().InUse != 0; time.Sleep(time.Millisecond) {
		if time.Now().After(end) {
			panic("a connection stayed in use")
		}
	}
}

func main() {
	sql.Register("explainfault", stubDriver{})
	db, err := sql.Open("explainfault", "")
	if err != nil {
		panic(err)
	}
	analyze := sqletchruntime.ExplainOptions{Analyze: true}
	scopes := []scope{
		{name: "pgx own transaction", own: true, hasCleanupCtx: true, call: func(ctx context.Context, f *fault) (sqletchruntime.Plan, error) {
			return pggen.New(pgPool{f}).ExplainIds(ctx, pggen.IdsParams{}, analyze)
		}},
		{name: "pgx.Tx savepoint", hasCleanupCtx: true, call: func(ctx context.Context, f *fault) (sqletchruntime.Plan, error) {
			return pggen.New(&pgTx{f: f}).ExplainIds(ctx, pggen.IdsParams{}, analyze)
		}},
		{name: "database/sql own transaction", own: true, call: func(ctx context.Context, f *fault) (sqletchruntime.Plan, error) {
			current = f
			defer idle(db)
			return mygen.New(db).ExplainIds(ctx, mygen.IdsParams{}, analyze)
		}},
		{name: "*sql.Tx savepoint", hasCleanupCtx: true, call: func(ctx context.Context, f *fault) (sqletchruntime.Plan, error) {
			current = f
			tx, err := db.BeginTx(context.Background(), nil)
			if err != nil {
				panic(err)
			}
			defer func() {
				current = &fault{}
				_ = tx.Rollback()
				idle(db)
			}()
			return mygen.New(tx).ExplainIds(ctx, mygen.IdsParams{}, analyze)
		}},
		{name: "*sql.Tx savepoint, transaction under the call's context", txEndsWithCall: true, call: func(ctx context.Context, f *fault) (sqletchruntime.Plan, error) {
			current = f
			tx, err := db.BeginTx(ctx, nil)
			if err != nil {
				panic(err)
			}
			defer func() {
				current = &fault{}
				_ = tx.Rollback()
				idle(db)
			}()
			return mygen.New(tx).ExplainIds(ctx, mygen.IdsParams{}, analyze)
		}},
	}
	zero := sqletchruntime.Plan{}
	for _, s := range scopes {
		// (a) the EXPLAIN fails and the rollback fails: both visible.
		f := &fault{explain: errExplain, rollback: errRollback}
		plan, err := s.call(context.Background(), f)
		expect(errors.Is(err, errExplain) && errors.Is(err, errRollback) && errors.Is(err, sqletchruntime.ErrExplainRollback),
			"%s (a): err = %v, want the explain error, the rollback error and ErrExplainRollback", s.name, err)
		expect(plan == zero, "%s (a): plan = %+v, want none", s.name, plan)

		// (b) the EXPLAIN succeeds and the rollback fails: no plan.
		f = &fault{rollback: errRollback}
		plan, err = s.call(context.Background(), f)
		expect(errors.Is(err, errRollback) && errors.Is(err, sqletchruntime.ErrExplainRollback),
			"%s (b): err = %v, want the rollback error and ErrExplainRollback", s.name, err)
		expect(plan == zero, "%s (b): plan = %+v, want none", s.name, plan)

		// (c) the call's context ends mid-statement: the rollback still
		// runs, under a context that is not cancelled, keeps the
		// caller's values and ends at the cleanup deadline.
		ctx, cancel := context.WithCancel(context.WithValue(context.Background(), ctxKey{}, s.name))
		f = &fault{cancel: cancel}
		before := time.Now()
		_, err = s.call(ctx, f)
		expect(errors.Is(err, context.Canceled) && !errors.Is(err, sqletchruntime.ErrExplainRollback),
			"%s (c): err = %v, want only the cancellation (the rollback succeeded)", s.name, err)
		if s.hasCleanupCtx {
			c := f.cleanup
			expect(c != nil, "%s (c): no rollback was sent after a cancelled call (sent %v)", s.name, f.sent)
			if c != nil {
				// c.Err() is read after the call: the cleanup context is
				// released by then, so only the deadline is judged.
				dl, ok := c.Deadline()
				d := dl.Sub(before)
				expect(ok && d > 0 && d <= sqletchruntime.ExplainRollbackTimeout+time.Second,
					"%s (c): cleanup deadline %v away (set: %v), want ExplainRollbackTimeout", s.name, d, ok)
				expect(c.Value(ctxKey{}) == s.name, "%s (c): the cleanup context lost the caller's values", s.name)
			}
		}

		// (e) the call's context ends mid-statement, the statement
		// returns only after database/sql had time to act on that, and
		// the rollback fails. sqletch's own transaction is not ended
		// behind the generated code: its one rollback is sqletch's, and
		// its failure is reported.
		ctx, cancel = context.WithCancel(context.Background())
		if s.txEndsWithCall {
			// The caller's context ended the caller's transaction, and
			// database/sql drops the error of the rollback it then
			// runs: the savepoint statements get sql.ErrTxDone, which
			// is reported.
			f = &fault{cancel: cancel, wait: 200 * time.Millisecond}
			plan, err = s.call(ctx, f)
			expect(errors.Is(err, context.Canceled) && errors.Is(err, sql.ErrTxDone) && errors.Is(err, sqletchruntime.ErrExplainRollback),
				"%s (e): err = %v, want the cancellation, sql.ErrTxDone and ErrExplainRollback", s.name, err)
		} else {
			f = &fault{cancel: cancel, wait: 200 * time.Millisecond, rollback: errRollback}
			plan, err = s.call(ctx, f)
			expect(errors.Is(err, context.Canceled) && errors.Is(err, errRollback) && errors.Is(err, sqletchruntime.ErrExplainRollback),
				"%s (e): err = %v, want the cancellation, the rollback error and ErrExplainRollback", s.name, err)
			if s.own {
				expect(strings.Join(f.sent, " ") == "ROLLBACK", "%s (e): sent %v, want one ROLLBACK", s.name, f.sent)
			}
		}
		expect(plan == zero, "%s (e): plan = %+v, want none", s.name, plan)

		// (d) the rollback succeeds: errors are what they were.
		f = &fault{explain: errExplain}
		_, err = s.call(context.Background(), f)
		expect(err == errExplain, "%s (d): err = %#v, want the explain error unchanged", s.name, err)
		f = &fault{}
		plan, err = s.call(context.Background(), f)
		expect(err == nil && plan.Analyzed && plan.Output != "", "%s (d): plan = %+v, err = %v", s.name, plan, err)
		want := "ROLLBACK"
		if !s.own {
			want = "SAVEPOINT ROLLBACK RELEASE"
		}
		expect(strings.Join(f.sent, " ") == want, "%s (d): sent %v, want %s", s.name, f.sent, want)
	}

	// (f) another goroutine commits the caller's *sql.Tx while the
	// EXPLAIN runs. The savepoint statements then get sql.ErrTxDone,
	// which does not say that anything was rolled back: the call
	// reports it through ErrExplainRollback and returns no plan.
	f := &fault{wait: 200 * time.Millisecond}
	current = f
	tx, err := db.BeginTx(context.Background(), nil)
	if err != nil {
		panic(err)
	}
	committed := make(chan error, 1)
	f.during = func() { go func() { committed <- tx.Commit() }() }
	plan, err := mygen.New(tx).ExplainIds(context.Background(), mygen.IdsParams{}, analyze)
	expect(errors.Is(err, sql.ErrTxDone) && errors.Is(err, sqletchruntime.ErrExplainRollback),
		"caller's *sql.Tx committed meanwhile: err = %v, want sql.ErrTxDone and ErrExplainRollback", err)
	expect(plan == zero, "caller's *sql.Tx committed meanwhile: plan = %+v, want none", plan)
	expect(<-committed == nil && strings.Join(f.sent, " ") == "SAVEPOINT COMMIT",
		"caller's *sql.Tx committed meanwhile: sent %v, want SAVEPOINT COMMIT", f.sent)
	idle(db)
	if failed {
		os.Exit(1)
	}
	fmt.Println("FAULTS-OK")
}
`
