package runtime

import (
	"context"
	"errors"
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

func TestExplainRollback_BlockedRollbackReturnsAtTheDeadline(t *testing.T) {
	shortenExplainRollbackTimeout(t, 50*time.Millisecond)
	release := make(chan struct{})
	t.Cleanup(func() { close(release) })
	first := errors.New("explain failed")
	for _, c := range []struct {
		name     string
		rollback func(context.Context) error
	}{
		// database/sql's Tx.Rollback takes no context.
		{"ignores the context", func(context.Context) error { <-release; return nil }},
		{"honors the context", func(c context.Context) error { <-c.Done(); return c.Err() }},
	} {
		for _, explainErr := range []error{nil, first} {
			start := time.Now()
			err := ExplainRollback(context.Background(), explainErr, c.rollback)
			if took := time.Since(start); took > 5*time.Second {
				t.Errorf("%s: returned after %v, want the 50ms cleanup deadline", c.name, took)
			}
			if !errors.Is(err, ErrExplainRollback) || !errors.Is(err, context.DeadlineExceeded) {
				t.Errorf("%s: err = %v, want ErrExplainRollback and context.DeadlineExceeded", c.name, err)
			}
			if explainErr != nil && !errors.Is(err, explainErr) {
				t.Errorf("%s: err = %v lost the explain error", c.name, err)
			}
		}
	}
}

func TestExplainRollbackTimeout_Value(t *testing.T) {
	if ExplainRollbackTimeout != 30*time.Second || explainRollbackTimeout != ExplainRollbackTimeout {
		t.Errorf("ExplainRollbackTimeout = %v (effective %v), want 30s: design 22 §6.2 states the value", ExplainRollbackTimeout, explainRollbackTimeout)
	}
}
