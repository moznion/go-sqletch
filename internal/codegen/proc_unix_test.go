//go:build unix

package codegen

import (
	"context"
	"os"
	"os/exec"
	"os/signal"
	"sync"
	"syscall"
	"time"
)

// killWithChildren makes cmd's context cancellation kill the whole
// process group: `go build` and `go run` do their work in child
// processes, which a kill of the go command alone leaves running.
func killWithChildren(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	}
}

// cancelOnInterrupt returns a context that also ends when the test
// process receives SIGINT or SIGTERM. A command in a process group of
// its own (killWithChildren) does not get the signal a terminal sends
// to the test's group, so the context is what stops it.
//
// The caller runs release once its command has returned. A signal that
// arrived meanwhile is then sent again with its default action
// restored: the test process ends the way it would have without the
// handler, only after its children.
func cancelOnInterrupt(parent context.Context) (ctx context.Context, release func()) {
	ctx, cancel := context.WithCancel(parent)
	sigs := make(chan os.Signal, 1)
	signal.Notify(sigs, syscall.SIGINT, syscall.SIGTERM)
	done := make(chan struct{})
	var (
		wg  sync.WaitGroup
		got os.Signal
	)
	wg.Go(func() {
		select {
		case got = <-sigs:
			cancel()
		case <-done:
		}
	})
	return ctx, func() {
		signal.Stop(sigs)
		close(done)
		wg.Wait()
		cancel()
		if got == nil {
			select {
			case got = <-sigs: // arrived as the command returned
			default:
				return
			}
		}
		_ = syscall.Kill(syscall.Getpid(), got.(syscall.Signal))
		// The signal ends the process; the test must not carry on
		// until it lands.
		time.Sleep(10 * time.Second)
	}
}
