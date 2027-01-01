package cli

import (
	"fmt"
	"io"
	"runtime/debug"
	"strings"

	"github.com/moznion/go-sqletch/internal/config"
	"github.com/moznion/go-sqletch/internal/diagnostics"
	"github.com/moznion/go-sqletch/internal/lsp"
)

// LSP implements `sqletch lsp`: the language server of
// docs/design/10-lsp.md over stdio, backed by the OfflineChecker. A
// broken config does not kill the server (clients would restart it in
// a loop) — it serves degraded and reports the config diagnostics via
// window/showMessage.
func LSP(configPath string, in io.Reader, out, errW io.Writer) int {
	ws, initErr := openWorkspace(config.Load, NewOfflineChecker, configPath, errW)
	return lsp.Serve(in, out, ws, initErr, errW)
}

// openWorkspace loads the config and compiles its policies. Both hand
// the repository's text to parsers, before the server reads a message
// and so outside its own recover: a panic there serves degraded like
// any other broken config. load and build are config.Load and
// NewOfflineChecker; tests pass ones that panic.
func openWorkspace(load func(string) (config.Config, []diagnostics.Diagnostic), build func(config.Config) *OfflineChecker, configPath string, errW io.Writer) (ws lsp.Workspace, initErr string) {
	defer func() {
		if r := recover(); r != nil {
			fmt.Fprintf(errW, "sqletch-lsp: recovered panic loading the config: %v\n%s", r, debug.Stack())
			ws, initErr = nil, configPath+": internal error while loading the config and its policies; `sqletch check` shows the details"
		}
	}()
	cfg, diags := load(configPath)
	if len(diags) > 0 {
		// Config diagnostics name the file and no offset in it, so they
		// render the same without its content. Do not read it here: it
		// may be the very file config.Load refused for its size.
		var b strings.Builder
		for _, d := range diags {
			b.WriteString(d.Render(nil))
			b.WriteByte('\n')
		}
		return nil, strings.TrimSpace(b.String())
	}
	return &workspaceAdapter{checker: build(cfg)}, ""
}

// workspaceAdapter narrows the OfflineChecker to the lsp.Workspace
// seam (identical shape, distinct types to keep lsp free of cli).
type workspaceAdapter struct {
	checker *OfflineChecker
}

func (a *workspaceAdapter) Check(overlay map[string][]byte) (lsp.WorkspaceResult, error) {
	res, err := a.checker.Check(overlay)
	if err != nil {
		return lsp.WorkspaceResult{}, err
	}
	return lsp.WorkspaceResult{Diags: res.Diags, Files: res.Files, Sources: res.Sources}, nil
}
