//go:build unix

package codegen

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// The tests below run this test binary again as a stand-in for a test
// that builds a generated module: TestProcCleanup_Helper starts a shell
// that starts a second, long-running process, through the same
// functions goInModule and goInModuleContext use. Each test then ends
// the helper one way and requires both processes to be gone.

const (
	procHelperModeEnv = "SQLETCH_PROC_HELPER_MODE"
	procHelperDirEnv  = "SQLETCH_PROC_HELPER_DIR"

	// procHelperTimedOut is the helper's exit code after its command
	// was killed by the deadline.
	procHelperTimedOut = 3
)

// procHelperScript writes the shell's process id, then starts a child
// that writes its own and sleeps. Both stay in the foreground: a shell
// makes a background command ignore SIGINT.
const procHelperScript = `echo $$ > parent.pid; sh -c 'echo $$ > child.pid; exec sleep 300'; true`

func TestProcCleanup_Helper(t *testing.T) {
	mode := os.Getenv(procHelperModeEnv)
	if mode == "" {
		return // not a helper process
	}
	dir := os.Getenv(procHelperDirEnv)
	switch mode {
	case "attached":
		_, _ = runAttached(dir, "sh", "-c", procHelperScript)
	case "cancellable":
		_, _ = runCancellable(context.Background(), dir, "sh", "-c", procHelperScript)
	case "timeout":
		ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
		defer cancel()
		_, _ = runCancellable(ctx, dir, "sh", "-c", procHelperScript)
		if ctx.Err() != nil {
			os.Exit(procHelperTimedOut)
		}
	}
	os.Exit(1) // the command ended on its own
}

// startProcHelper starts the helper in a process group of its own, the
// stand-in for the group a terminal interrupts, and waits until both of
// its processes run.
func startProcHelper(t *testing.T, mode string) (helper *exec.Cmd, pids []int) {
	t.Helper()
	dir := t.TempDir()
	helper = exec.Command(os.Args[0], "-test.run=^TestProcCleanup_Helper$")
	helper.Env = append(os.Environ(), procHelperModeEnv+"="+mode, procHelperDirEnv+"="+dir)
	helper.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := helper.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = syscall.Kill(-helper.Process.Pid, syscall.SIGKILL)
		for _, pid := range pids {
			_ = syscall.Kill(pid, syscall.SIGKILL)
		}
	})
	for _, name := range []string{"parent.pid", "child.pid"} {
		pids = append(pids, awaitPidFile(t, filepath.Join(dir, name)))
	}
	return helper, pids
}

func awaitPidFile(t *testing.T, path string) int {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for {
		if b, err := os.ReadFile(path); err == nil {
			if pid, err := strconv.Atoi(strings.TrimSpace(string(b))); err == nil {
				return pid
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("the helper never wrote %s", path)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// requireGone fails when one of pids is still a process a few seconds
// on.
func requireGone(t *testing.T, pids []int) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for _, pid := range pids {
		for !errors.Is(syscall.Kill(pid, 0), syscall.ESRCH) {
			if time.Now().After(deadline) {
				t.Errorf("process %d is still running", pid)
				break
			}
			time.Sleep(20 * time.Millisecond)
		}
	}
}

func TestProcCleanup_Timeout(t *testing.T) {
	helper, pids := startProcHelper(t, "timeout")
	err := helper.Wait()
	var exit *exec.ExitError
	if !errors.As(err, &exit) || exit.ExitCode() != procHelperTimedOut {
		t.Fatalf("the helper did not report a timeout: %v", err)
	}
	requireGone(t, pids)
}

func TestProcCleanup_Interrupt(t *testing.T) {
	for _, tc := range []struct {
		name, mode string
		// group: the signal goes to the helper's process group, as a
		// terminal's Ctrl-C does; otherwise to the helper alone.
		group bool
		sig   syscall.Signal
	}{
		{"attached/group", "attached", true, syscall.SIGINT},
		{"cancellable/group", "cancellable", true, syscall.SIGINT},
		{"cancellable/process", "cancellable", false, syscall.SIGINT},
		{"cancellable/terminate", "cancellable", false, syscall.SIGTERM},
	} {
		t.Run(tc.name, func(t *testing.T) {
			helper, pids := startProcHelper(t, tc.mode)
			target := helper.Process.Pid
			if tc.group {
				target = -target
			}
			if err := syscall.Kill(target, tc.sig); err != nil {
				t.Fatal(err)
			}
			err := helper.Wait()
			var exit *exec.ExitError
			if !errors.As(err, &exit) {
				t.Fatalf("the helper survived %v: %v", tc.sig, err)
			}
			// The handler must not turn the signal into an ordinary
			// exit: the helper still ends by it.
			if ws, ok := exit.Sys().(syscall.WaitStatus); !ok || !ws.Signaled() || ws.Signal() != tc.sig {
				t.Errorf("the helper ended with %v, want %v", err, tc.sig)
			}
			requireGone(t, pids)
		})
	}
}
