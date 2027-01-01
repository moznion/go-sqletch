package config

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/moznion/go-sqletch/internal/diagnostics"
)

// maxServerVersionLen bounds the version string. It is spliced into a
// container image tag (`postgres:<v>-alpine`), and a tag is at most 128
// bytes; anything near that is not a version.
const maxServerVersionLen = 64

// maxServerVersionFileBytes caps how much of a server_version_file is
// read: a version plus a trailing newline is a few bytes, and a
// committed file must not make Load read arbitrarily much.
const maxServerVersionFileBytes = 256

// resolveServerVersion settles cfg.ServerVersion from exactly one of
// `server_version` (literal) and `server_version_file` (design 07 §1.1),
// then holds the value to the image-tag alphabet whichever key supplied
// it. Config values stay literal — there is still no `${VAR}`
// expansion; the file is part of the repository like the config itself,
// and it must stay inside the project (SQLETCH306) so a cloned
// repository cannot make sqletch read a file elsewhere on the machine.
func (c *Config) resolveServerVersion(span diagnostics.Span) []diagnostics.Diagnostic {
	invalid := func(format string, args ...any) []diagnostics.Diagnostic {
		return []diagnostics.Diagnostic{diagnostics.Errorf(diagnostics.CodeConfigInvalid, span, format, args...)}
	}
	source := "server_version"
	switch {
	case c.ServerVersion != "" && c.ServerVersionFile != "":
		return invalid("server_version and server_version_file are mutually exclusive: give the version once, either literally or as the file holding it")
	case c.ServerVersionFile != "":
		v, diags := c.readServerVersionFile(span)
		if diags != nil {
			return diags
		}
		c.ServerVersion = v
		source = fmt.Sprintf("server_version_file %q", c.ServerVersionFile)
	case c.ServerVersion == "":
		return invalid("server_version is required (it pins the oracle and keys the cache); set it literally, or set server_version_file to a project file holding it")
	}
	if !validServerVersion(c.ServerVersion) {
		return []diagnostics.Diagnostic{diagnostics.Errorf(diagnostics.CodeConfigInvalid, span,
			"%s gives %q, which is not a server version: it becomes part of a container image reference (`postgres:<version>-alpine`), so it must be 1-%d ASCII letters, digits, '.', '_' or '-', starting with a letter or digit — anything else (a space, ':', '@', '/', a second line) would change which image is pulled",
			source, c.ServerVersion, maxServerVersionLen).
			WithHint("write the version alone, e.g. 16.4")}
	}
	return nil
}

// readServerVersionFile returns the file's content with surrounding
// ASCII whitespace removed (a trailing newline is the norm).
func (c *Config) readServerVersionFile(span diagnostics.Span) (string, []diagnostics.Diagnostic) {
	const field = "server_version_file"
	p := c.ServerVersionFile
	if filepath.IsAbs(p) {
		return "", []diagnostics.Diagnostic{diagnostics.Errorf(diagnostics.CodePathEscape, span,
			"%s %q is an absolute path: the version file must be inside the project directory, so a cloned repository cannot make sqletch read a file elsewhere on the machine", field, p).
			WithHint("put the file in the repository and give a project-relative path")}
	}
	if d := c.pathEscapeDiags(field, p, absoluteAllowed); d != nil {
		return "", d
	}
	f, err := os.Open(c.Abs(filepath.FromSlash(p)))
	if err == nil {
		defer func() { _ = f.Close() }()
		var data []byte
		data, err = io.ReadAll(io.LimitReader(f, maxServerVersionFileBytes+1))
		if err == nil && len(data) > maxServerVersionFileBytes {
			err = fmt.Errorf("the file exceeds the %d-byte cap", maxServerVersionFileBytes)
		}
		if err == nil {
			return strings.Trim(string(data), " \t\r\n"), nil
		}
	}
	return "", []diagnostics.Diagnostic{diagnostics.Errorf(diagnostics.CodeConfigInvalid, span,
		"cannot read %s %q: %v", field, p, err)}
}

// validServerVersion reports whether v fits the image-tag alphabet:
// ASCII [A-Za-z0-9._-], first byte alphanumeric, at most
// maxServerVersionLen bytes.
func validServerVersion(v string) bool {
	if v == "" || len(v) > maxServerVersionLen {
		return false
	}
	for i := 0; i < len(v); i++ {
		b := v[i]
		alnum := b >= '0' && b <= '9' || b >= 'A' && b <= 'Z' || b >= 'a' && b <= 'z'
		if !alnum && (i == 0 || b != '.' && b != '_' && b != '-') {
			return false
		}
	}
	return true
}
