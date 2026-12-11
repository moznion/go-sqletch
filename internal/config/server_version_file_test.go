package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/moznion/go-sqletch/internal/diagnostics"
)

// withVersionFile swaps validYAML's literal server_version for a
// server_version_file entry pointing at ref.
func withVersionFile(ref string) string {
	return strings.Replace(validYAML, `server_version: "16"`, "server_version_file: "+ref, 1)
}

// diagWith reports whether diags holds an ERROR of code, spanned on the
// config file (every test here names it sqletch.yaml), whose message
// contains frag — the fragment only tells the two keys apart.
func diagWith(diags []diagnostics.Diagnostic, code diagnostics.Code, frag string) bool {
	for _, d := range diags {
		if d.Code == code && d.Severity == diagnostics.Error && strings.Contains(d.Message, frag) &&
			filepath.Base(d.Span.File) == "sqletch.yaml" {
			return true
		}
	}
	return false
}

// TestLoad_ServerVersionFile pins the accepted spellings of a version
// file: the value is the file's content with surrounding ASCII
// whitespace removed (a trailing newline is what every editor and
// `echo` leave), and it then behaves exactly like the literal key — the
// fingerprint, container tag and version pin all read cfg.ServerVersion.
func TestLoad_ServerVersionFile(t *testing.T) {
	for _, tt := range []struct {
		name, content, want string
	}{
		{"bare", "16.16", "16.16"},
		{"trailing newline", "16.16\n", "16.16"},
		{"crlf", "16.16\r\n", "16.16"},
		{"surrounding blanks", " \t16.16 \n\n", "16.16"},
		{"major only", "16\n", "16"},
		{"suffixed tag", "8.4.11-oracle\n", "8.4.11-oracle"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			write(t, dir, ".postgres-version", tt.content)
			cfg, diags := Load(write(t, dir, "sqletch.yaml", withVersionFile(".postgres-version")))
			if len(diags) != 0 {
				t.Fatalf("diags: %+v", diags)
			}
			if cfg.ServerVersion != tt.want {
				t.Errorf("ServerVersion = %q, want %q", cfg.ServerVersion, tt.want)
			}
			if cfg.ServerVersionFile != ".postgres-version" {
				t.Errorf("ServerVersionFile = %q", cfg.ServerVersionFile)
			}
		})
	}

	// The use case: several configs in one directory share one file.
	t.Run("shared by two configs", func(t *testing.T) {
		dir := t.TempDir()
		write(t, dir, "versions/pg", "16.16\n")
		for _, name := range []string{"sqletch.a.yaml", "sqletch.b.yaml"} {
			cfg, diags := Load(write(t, dir, name, withVersionFile("versions/pg")))
			if len(diags) != 0 || cfg.ServerVersion != "16.16" {
				t.Errorf("%s: ServerVersion = %q, diags %+v", name, cfg.ServerVersion, diags)
			}
		}
	})

	// A symlinked file whose target stays inside the project is fine.
	t.Run("in-tree symlink", func(t *testing.T) {
		dir := t.TempDir()
		write(t, dir, "real-version", "16.16\n")
		if err := os.Symlink(filepath.Join(dir, "real-version"), filepath.Join(dir, ".postgres-version")); err != nil {
			t.Skipf("symlink unsupported: %v", err)
		}
		cfg, diags := Load(write(t, dir, "sqletch.yaml", withVersionFile(".postgres-version")))
		if len(diags) != 0 || cfg.ServerVersion != "16.16" {
			t.Errorf("ServerVersion = %q, diags %+v", cfg.ServerVersion, diags)
		}
	})
}

// TestLoad_ServerVersionSourceExclusive: exactly one of the two keys.
// Both is refused rather than resolved by precedence (one declaration
// per value, the SQLETCH319 stance); neither keeps the old error, now
// naming the alternative.
func TestLoad_ServerVersionSourceExclusive(t *testing.T) {
	t.Run("both", func(t *testing.T) {
		dir := t.TempDir()
		write(t, dir, ".postgres-version", "16\n")
		y := strings.Replace(validYAML, `server_version: "16"`,
			"server_version: \"16\"\nserver_version_file: .postgres-version", 1)
		_, diags := Load(write(t, dir, "sqletch.yaml", y))
		if !diagWith(diags, diagnostics.CodeConfigInvalid, "mutually exclusive") {
			t.Errorf("want SQLETCH301 for both keys, got %+v", diags)
		}
	})
	t.Run("neither", func(t *testing.T) {
		dir := t.TempDir()
		y := strings.Replace(validYAML, "server_version: \"16\"\n", "", 1)
		_, diags := Load(write(t, dir, "sqletch.yaml", y))
		if !diagWith(diags, diagnostics.CodeConfigInvalid, "server_version_file") {
			t.Errorf("want SQLETCH301 naming server_version_file, got %+v", diags)
		}
	})
}

// TestLoad_ServerVersionFileEscape: the file must live inside the
// project directory. A committed config is repository-controlled, and a
// cloned repository must not be able to make sqletch read (and echo in
// diagnostics or the container tag) a file elsewhere on the developer's
// machine — the read-side counterpart of the SQLETCH306 write policy.
// Unlike cache.path, an ABSOLUTE path is an error, not a warning: no
// operator use case needs a version file outside the repository.
func TestLoad_ServerVersionFileEscape(t *testing.T) {
	outside := t.TempDir()
	outsideFile := write(t, outside, "pg", "16\n")

	t.Run("absolute", func(t *testing.T) {
		dir := t.TempDir()
		_, diags := Load(write(t, dir, "sqletch.yaml", withVersionFile(outsideFile)))
		if !diagWith(diags, diagnostics.CodePathEscape, "server_version_file") {
			t.Errorf("want SQLETCH306 error, got %+v", diags)
		}
	})
	t.Run("dot-dot", func(t *testing.T) {
		root := t.TempDir()
		write(t, root, "pg", "16\n")
		dir := filepath.Join(root, "proj")
		_, diags := Load(write(t, dir, "sqletch.yaml", withVersionFile("../pg")))
		if !diagWith(diags, diagnostics.CodePathEscape, "server_version_file") {
			t.Errorf("want SQLETCH306 error, got %+v", diags)
		}
	})
	t.Run("symlinked file", func(t *testing.T) {
		dir := t.TempDir()
		if err := os.Symlink(outsideFile, filepath.Join(dir, ".postgres-version")); err != nil {
			t.Skipf("symlink unsupported: %v", err)
		}
		_, diags := Load(write(t, dir, "sqletch.yaml", withVersionFile(".postgres-version")))
		if !diagWith(diags, diagnostics.CodePathEscape, "server_version_file") {
			t.Errorf("want SQLETCH306 error, got %+v", diags)
		}
	})
	t.Run("symlinked directory", func(t *testing.T) {
		dir := t.TempDir()
		if err := os.Symlink(outside, filepath.Join(dir, "link")); err != nil {
			t.Skipf("symlink unsupported: %v", err)
		}
		_, diags := Load(write(t, dir, "sqletch.yaml", withVersionFile("link/pg")))
		if !diagWith(diags, diagnostics.CodePathEscape, "server_version_file") {
			t.Errorf("want SQLETCH306 error, got %+v", diags)
		}
	})
}

// TestLoad_ServerVersionFileUnreadable: a missing, unreadable or
// oversized file is SQLETCH301 at the config, never an empty version.
func TestLoad_ServerVersionFileUnreadable(t *testing.T) {
	t.Run("missing", func(t *testing.T) {
		dir := t.TempDir()
		_, diags := Load(write(t, dir, "sqletch.yaml", withVersionFile(".postgres-version")))
		if !diagWith(diags, diagnostics.CodeConfigInvalid, "cannot read server_version_file") {
			t.Errorf("want SQLETCH301, got %+v", diags)
		}
	})
	t.Run("directory", func(t *testing.T) {
		dir := t.TempDir()
		if err := os.Mkdir(filepath.Join(dir, "v"), 0o755); err != nil {
			t.Fatal(err)
		}
		_, diags := Load(write(t, dir, "sqletch.yaml", withVersionFile("v")))
		if !diagWith(diags, diagnostics.CodeConfigInvalid, "cannot read server_version_file") {
			t.Errorf("want SQLETCH301, got %+v", diags)
		}
	})
	t.Run("oversized", func(t *testing.T) {
		dir := t.TempDir()
		write(t, dir, ".postgres-version", "16"+strings.Repeat(" ", maxServerVersionFileBytes))
		_, diags := Load(write(t, dir, "sqletch.yaml", withVersionFile(".postgres-version")))
		if !diagWith(diags, diagnostics.CodeConfigInvalid, "cannot read server_version_file") {
			t.Errorf("want SQLETCH301, got %+v", diags)
		}
	})
}

// TestLoad_ServerVersionCharset: whichever key supplied it, the value
// becomes part of a container image reference (`postgres:<v>-alpine`,
// `mysql:<v>`), so it is held to the image-tag alphabet. A space, a
// colon, `@` (a digest), `/` or a second line would otherwise change
// WHICH image is pulled, not just which tag.
func TestLoad_ServerVersionCharset(t *testing.T) {
	bad := []string{
		"",
		"16 beta",
		"16\n17",
		"16@sha256:abc",
		"16:latest",
		"../16",
		"-16",
		".16",
		"16/alpine",
		"１６", // full-width digits: not the ASCII tag alphabet
		strings.Repeat("1", maxServerVersionLen+1),
	}
	for _, v := range bad {
		t.Run("literal "+v, func(t *testing.T) {
			dir := t.TempDir()
			y := strings.Replace(validYAML, `server_version: "16"`, "server_version: "+quoteYAML(v), 1)
			_, diags := Load(write(t, dir, "sqletch.yaml", y))
			if !diagWith(diags, diagnostics.CodeConfigInvalid, "server_version") {
				t.Errorf("want SQLETCH301 for %q, got %+v", v, diags)
			}
		})
		t.Run("file "+v, func(t *testing.T) {
			dir := t.TempDir()
			write(t, dir, ".postgres-version", v+"\n")
			_, diags := Load(write(t, dir, "sqletch.yaml", withVersionFile(".postgres-version")))
			if !diagWith(diags, diagnostics.CodeConfigInvalid, "server_version_file") {
				t.Errorf("want SQLETCH301 naming the file for %q, got %+v", v, diags)
			}
		})
	}

	good := []string{"16", "16.16", "3", "8.4.11", "8.4.11-oracle", "16_rc1", strings.Repeat("1", maxServerVersionLen)}
	for _, v := range good {
		t.Run("ok "+v, func(t *testing.T) {
			dir := t.TempDir()
			y := strings.Replace(validYAML, `server_version: "16"`, "server_version: "+quoteYAML(v), 1)
			cfg, diags := Load(write(t, dir, "sqletch.yaml", y))
			if len(diags) != 0 || cfg.ServerVersion != v {
				t.Errorf("%q: ServerVersion = %q, diags %+v", v, cfg.ServerVersion, diags)
			}
		})
	}
}

// quoteYAML renders s as a double-quoted YAML scalar (newline escaped).
func quoteYAML(s string) string {
	return `"` + strings.ReplaceAll(strings.ReplaceAll(s, `\`, `\\`), "\n", `\n`) + `"`
}
