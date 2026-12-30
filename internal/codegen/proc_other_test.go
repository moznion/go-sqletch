//go:build !unix

package codegen

import (
	"context"
	"os/exec"
)

// killWithChildren has no process groups to work with here: context
// cancellation kills the go command only (exec.CommandContext's
// default).
func killWithChildren(*exec.Cmd) {}

// cancelOnInterrupt changes nothing here: the command stays with the
// test process, and an interrupt reaches both.
func cancelOnInterrupt(parent context.Context) (context.Context, func()) {
	return parent, func() {}
}
