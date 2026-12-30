package runtime

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"
)

// shortenExplainRollbackTimeout makes the cleanup deadline short for one
// test. Only tests of this package can change it.
func shortenExplainRollbackTimeout(t *testing.T, d time.Duration) {
	t.Helper()
	prev := explainRollbackTimeout
	explainRollbackTimeout = d
	t.Cleanup(func() { explainRollbackTimeout = prev })
}

func TestExplainRollback_SuccessKeepsTheError(t *testing.T) {
	ok := func(context.Context) error { return nil }
	if err := ExplainRollback(context.Background(), nil, ok); err != nil {
		t.Errorf("err = %v, want nil", err)
	}
	first := errors.New("explain failed")
	// The very same value: a driver error is returned unchanged.
	if err := ExplainRollback(context.Background(), first, ok); err != first {
		t.Errorf("err = %v, want the explain error itself", err)
	}
}

func TestExplainRollback_FailureIsAlwaysReported(t *testing.T) {
	rollbackErr := errors.New("rollback failed")
	fail := func(context.Context) error { return rollbackErr }

	err := ExplainRollback(context.Background(), nil, fail)
	if !errors.Is(err, ErrExplainRollback) || !errors.Is(err, rollbackErr) {
		t.Errorf("explain succeeded: err = %v, want ErrExplainRollback and the rollback error", err)
	}

	first := &typedErr{"explain failed"}
	err = ExplainRollback(context.Background(), first, fail)
	if !errors.Is(err, first) || !errors.Is(err, ErrExplainRollback) || !errors.Is(err, rollbackErr) {
		t.Errorf("explain failed: err = %v, want the explain error, ErrExplainRollback and the rollback error", err)
	}
	var te *typedErr
	if !errors.As(err, &te) || te != first {
		t.Errorf("errors.As must still reach the explain error: %v", err)
	}
}

type typedErr struct{ msg string }

func (e *typedErr) Error() string { return e.msg }

// A cancelled call still rolls back, and the cleanup has a deadline of
// its own: the caller's values stay, its cancellation does not.
func TestExplainRollback_CleanupContext(t *testing.T) {
	type key struct{}
	ctx, cancel := context.WithCancel(context.WithValue(context.Background(), key{}, "v"))
	cancel()
	before := time.Now()
	var got context.Context
	if err := ExplainRollback(ctx, ctx.Err(), func(c context.Context) error { got = c; return c.Err() }); !errors.Is(err, context.Canceled) || errors.Is(err, ErrExplainRollback) {
		t.Errorf("err = %v, want only the caller's cancellation", err)
	}
	if got.Value(key{}) != "v" {
		t.Error("the cleanup context must keep the caller's values")
	}
	dl, ok := got.Deadline()
	if !ok {
		t.Fatal("the cleanup context has no deadline")
	}
	if d := dl.Sub(before); d <= 0 || d > ExplainRollbackTimeout+time.Second {
		t.Errorf("cleanup deadline is %v away, want ExplainRollbackTimeout (%v)", d, ExplainRollbackTimeout)
	}
}

// A rollback that takes the context is waited for: when the call
// returns, nothing is using the caller's transaction any more. A
// cleanup deadline that such a rollback honors is a failed rollback,
// not an abandoned one.
func TestExplainRollback_ContextRollbackHasReturnedAtTheDeadline(t *testing.T) {
	shortenExplainRollbackTimeout(t, 50*time.Millisecond)
	first := errors.New("explain failed")
	for _, explainErr := range []error{nil, first} {
		var returned atomic.Bool
		start := time.Now()
		err := ExplainRollback(context.Background(), explainErr, func(c context.Context) error {
			defer returned.Store(true)
			<-c.Done()
			return c.Err()
		})
		if took := time.Since(start); took > 5*time.Second {
			t.Errorf("returned after %v, want the 50ms cleanup deadline", took)
		}
		if !returned.Load() {
			t.Error("ExplainRollback returned while the rollback was still running")
		}
		if !errors.Is(err, ErrExplainRollback) || !errors.Is(err, context.DeadlineExceeded) || errors.Is(err, ErrExplainRollbackAbandoned) {
			t.Errorf("err = %v, want ErrExplainRollback and context.DeadlineExceeded, not ErrExplainRollbackAbandoned", err)
		}
		if explainErr != nil && !errors.Is(err, explainErr) {
			t.Errorf("err = %v lost the explain error", err)
		}
	}
}

// database/sql's Tx.Rollback takes no context. Returning at the
// deadline does not mean the rollback has finished: it is still running
// when the call returns, which ErrExplainRollbackAbandoned says, and it
// finishes later on its own.
func TestExplainDetachedRollback_AbandonedRollbackIsStillRunning(t *testing.T) {
	shortenExplainRollbackTimeout(t, 50*time.Millisecond)
	first := errors.New("explain failed")
	for _, explainErr := range []error{nil, first} {
		release, finished := make(chan struct{}), make(chan struct{})
		var running atomic.Bool
		start := time.Now()
		err := ExplainRollback(context.Background(), explainErr, func(c context.Context) error {
			return ExplainDetachedRollback(c, func() error {
				running.Store(true)
				defer close(finished)
				defer running.Store(false)
				<-release
				return nil
			})
		})
		if took := time.Since(start); took > 5*time.Second {
			t.Errorf("returned after %v, want the 50ms cleanup deadline", took)
		}
		if !errors.Is(err, ErrExplainRollback) || !errors.Is(err, ErrExplainRollbackAbandoned) || !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("err = %v, want ErrExplainRollback, ErrExplainRollbackAbandoned and context.DeadlineExceeded", err)
		}
		if explainErr != nil && !errors.Is(err, explainErr) {
			t.Errorf("err = %v lost the explain error", err)
		}
		if !running.Load() {
			t.Error("the abandoned rollback is not running after the call returned")
		}
		select {
		case <-finished:
			t.Error("the abandoned rollback finished before it was released")
		default:
		}
		close(release)
		select {
		case <-finished:
		case <-time.After(5 * time.Second):
			t.Error("the abandoned rollback never finished")
		}
	}
}

// A detached rollback that returns in time is not abandoned: its result
// is the rollback's, unchanged.
func TestExplainDetachedRollback_ReturnsTheRollbacksResult(t *testing.T) {
	if err := ExplainDetachedRollback(context.Background(), func() error { return nil }); err != nil {
		t.Errorf("err = %v, want nil", err)
	}
	rollbackErr := errors.New("rollback failed")
	if err := ExplainDetachedRollback(context.Background(), func() error { return rollbackErr }); err != rollbackErr {
		t.Errorf("err = %v, want the rollback error itself", err)
	}
	err := ExplainRollback(context.Background(), nil, func(c context.Context) error {
		return ExplainDetachedRollback(c, func() error { return rollbackErr })
	})
	if !errors.Is(err, ErrExplainRollback) || !errors.Is(err, rollbackErr) || errors.Is(err, ErrExplainRollbackAbandoned) {
		t.Errorf("err = %v, want ErrExplainRollback and the rollback error, not ErrExplainRollbackAbandoned", err)
	}
}

// A failed rollback that is not abandoned never carries the abandoned
// sentinel, also when the EXPLAIN itself ended on a deadline.
func TestExplainRollback_ExplainDeadlineIsNotAbandonment(t *testing.T) {
	rollbackErr := errors.New("rollback failed")
	err := ExplainRollback(context.Background(), context.DeadlineExceeded, func(context.Context) error { return rollbackErr })
	if !errors.Is(err, context.DeadlineExceeded) || !errors.Is(err, ErrExplainRollback) || errors.Is(err, ErrExplainRollbackAbandoned) {
		t.Errorf("err = %v, want the deadline and ErrExplainRollback, not ErrExplainRollbackAbandoned", err)
	}
}

func TestExplainRollbackTimeout_Value(t *testing.T) {
	if ExplainRollbackTimeout != 30*time.Second || explainRollbackTimeout != ExplainRollbackTimeout {
		t.Errorf("ExplainRollbackTimeout = %v (effective %v), want 30s: design 22 §6.2 states the value", ExplainRollbackTimeout, explainRollbackTimeout)
	}
}

// ownTx is a transaction for ExplainOwnTx: it records the context it
// was begun under and what its rollback returns.
type ownTx struct {
	ctx      context.Context
	rollback error
	calls    int
}

func (t *ownTx) Rollback() error { t.calls++; return t.rollback }

// Design 22 §6.2: the transaction's context keeps the call's values and
// does not end with the call's context once begin has returned, so
// database/sql never rolls the transaction back on its own; the
// rollback's result reaches ExplainRollback, and the context is
// released after it.
func TestExplainOwnTx_TheCallsContextDoesNotEndTheTransaction(t *testing.T) {
	type key struct{}
	ctx, cancel := context.WithCancel(context.WithValue(context.Background(), key{}, "v"))
	rollbackErr := errors.New("rollback failed")
	tx, done, err := ExplainOwnTx(ctx, func(c context.Context) (*ownTx, error) {
		return &ownTx{ctx: c, rollback: rollbackErr}, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if tx.ctx.Value(key{}) != "v" {
		t.Error("the transaction's context lost the caller's values")
	}
	cancel()
	// A context.AfterFunc of the cancelled context runs on a goroutine
	// of its own: give a wrongly linked one the time to act.
	time.Sleep(50 * time.Millisecond)
	if tx.ctx.Err() != nil {
		t.Fatalf("the transaction's context ended with the call's: %v", tx.ctx.Err())
	}
	err = ExplainRollback(ctx, ctx.Err(), done)
	if !errors.Is(err, context.Canceled) || !errors.Is(err, ErrExplainRollback) || !errors.Is(err, rollbackErr) {
		t.Errorf("err = %v, want the cancellation, ErrExplainRollback and the rollback error", err)
	}
	if tx.calls != 1 {
		t.Errorf("Rollback was called %d times, want 1", tx.calls)
	}
	if tx.ctx.Err() == nil {
		t.Error("the transaction's context was not released after the rollback")
	}
}

// The begin itself still follows the call's context, and its expiry is
// reported as the call's context reports it.
func TestExplainOwnTx_BeginFollowsTheCallsContext(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	var begun *ownTx
	tx, done, err := ExplainOwnTx(ctx, func(c context.Context) (*ownTx, error) {
		<-c.Done()
		return nil, c.Err()
	})
	if !errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) || tx != nil || done != nil {
		t.Errorf("begin cancelled: tx = %v, done set = %v, err = %v, want only context.DeadlineExceeded", tx, done != nil, err)
	}

	// A transaction begun as the context ends is not handed out: its
	// context has ended, which is what makes database/sql roll it back.
	ctx2, cancel2 := context.WithCancel(context.Background())
	tx, done, err = ExplainOwnTx(ctx2, func(c context.Context) (*ownTx, error) {
		cancel2()
		begun = &ownTx{ctx: c}
		return begun, nil
	})
	if !errors.Is(err, context.Canceled) || tx != nil || done != nil {
		t.Errorf("context ended during begin: tx = %v, done set = %v, err = %v, want context.Canceled and no transaction", tx, done != nil, err)
	}
	if begun.ctx.Err() == nil {
		t.Error("the context of a transaction that is not handed out must have ended")
	}

	// A begin error that is no cancellation is returned unchanged.
	beginErr := errors.New("begin failed")
	_, _, err = ExplainOwnTx(context.Background(), func(context.Context) (*ownTx, error) { return nil, beginErr })
	if err != beginErr {
		t.Errorf("err = %#v, want the begin error unchanged", err)
	}
	ctx3, cancel3 := context.WithCancel(context.Background())
	_, _, err = ExplainOwnTx(ctx3, func(context.Context) (*ownTx, error) { cancel3(); return nil, beginErr })
	if err != beginErr {
		t.Errorf("context ended during a failing begin: err = %#v, want the begin error unchanged", err)
	}
}
