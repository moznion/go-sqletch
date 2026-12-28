//go:build unix

package codegen

import (
	"os/exec"
	"syscall"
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
