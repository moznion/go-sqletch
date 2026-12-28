//go:build !unix

package codegen

import "os/exec"

// killWithChildren has no process groups to work with here: context
// cancellation kills the go command only (exec.CommandContext's
// default).
func killWithChildren(*exec.Cmd) {}
