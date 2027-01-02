package config

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/moznion/go-sqletch/internal/diagnostics"
)

// An absolute output.path is refused: when the config is loaded where the
// path is absolute as written, when the targets are resolved where a capture
// that matched no directory makes it absolute.
func TestAbsoluteOutputPathIsRefused(t *testing.T) {
	out := filepath.ToSlash(filepath.Join(t.TempDir(), "out"))
	for _, tc := range []struct {
		name, pattern, pkg, path string
		atLoad, atResolve        bool
	}{
		{name: "literal", pattern: "a/q/*.sql", pkg: "gen", path: out, atLoad: true},
		{name: "capture in the path", pattern: "(a)/q/*.sql", pkg: "gen", path: out + "/$1", atLoad: true},
		{name: "capture in the package", pattern: "(a)/q/*.sql", pkg: "$1", path: out, atLoad: true},
		{name: "pattern without a match", pattern: "(none)/*.sql", pkg: "gen", path: out + "/$1", atLoad: true},
		{name: "inside the project", pattern: "a/q/*.sql", pkg: "gen", path: "{dir}/gen", atLoad: true},
		{name: "after substitution", pattern: "(**)/a/q/*.sql", pkg: "gen", path: "$1/gen", atResolve: true},
		{name: "relative", pattern: "(a)/q/*.sql", pkg: "gen", path: "$1/gen"},
		{name: "relative, several directories", pattern: "(**)/q/*.sql", pkg: "gen", path: "$1/gen"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			write(t, dir, "a/q/x.sql", "")
			yaml := strings.NewReplacer("queries/*.sql", `"`+tc.pattern+`"`, "package: gen", `package: "`+tc.pkg+`"`,
				"path: gen", `path: "`+strings.ReplaceAll(tc.path, "{dir}", filepath.ToSlash(dir))+`"`).Replace(validYAML)
			cfg, diags := Load(write(t, dir, "sqletch.yaml", yaml))
			if got := refusedAbsolute(t, diags); got != tc.atLoad {
				t.Fatalf("refused at load = %v, want %v: %+v", got, tc.atLoad, diags)
			}
			if tc.atLoad {
				return
			}
			res, diags := cfg.ResolveTargets()
			if got := refusedAbsolute(t, diags); got != tc.atResolve {
				t.Errorf("refused at resolution = %v, want %v: %+v", got, tc.atResolve, diags)
			}
			if (len(res.Targets) == 0) != tc.atResolve {
				t.Errorf("targets = %+v", res.Targets)
			}
		})
	}
}

func refusedAbsolute(t *testing.T, diags []diagnostics.Diagnostic) bool {
	t.Helper()
	n := 0
	for _, d := range diags {
		if d.Code == diagnostics.CodePathEscape && d.Severity == diagnostics.Error && strings.Contains(d.Message, "is an absolute path") {
			n++
		} else if d.Severity == diagnostics.Error {
			t.Errorf("unexpected error: %+v", d)
		}
	}
	if n > 1 {
		t.Errorf("reported %d times: %+v", n, diags)
	}
	return n > 0
}

// A path that starts at the root of a drive is not absolute to Go on
// Windows, and joined to the project it would name another directory there.
func TestStartsAtRoot(t *testing.T) {
	for _, tc := range []struct {
		path      string
		separator rune
		want      bool
	}{
		{"/gen", '/', true},
		{"/gen", '\\', true},
		{`\gen`, '\\', true},
		{`\gen`, '/', false}, // a file name on other systems
		{"gen", '/', false},
		{"gen", '\\', false},
		{"a/gen", '\\', false},
		{"./gen", '\\', false},
		{"", '\\', false},
	} {
		if got := startsAtRoot(tc.path, tc.separator); got != tc.want {
			t.Errorf("startsAtRoot(%q, %q) = %v, want %v", tc.path, tc.separator, got, tc.want)
		}
	}
}

// An absolute cache.path stays a warning.
func TestAbsoluteCachePathWarns(t *testing.T) {
	_, diags := Load(write(t, t.TempDir(), "sqletch.yaml", validYAML+"cache: {path: \""+filepath.ToSlash(t.TempDir())+"\"}\n"))
	if len(diags) != 1 || diags[0].Code != diagnostics.CodePathEscape || diags[0].Severity != diagnostics.Warning {
		t.Errorf("want one SQLETCH306 warning, got %+v", diags)
	}
}
