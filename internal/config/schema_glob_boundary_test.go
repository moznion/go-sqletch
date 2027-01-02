package config

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/moznion/go-sqletch/internal/diagnostics"
)

// A pattern whose fixed part is neither inside nor above the project
// directory is refused before it is expanded: on Windows, listing
// `//host/share` opens a connection to that host. The directory named here
// does not exist, so a lookup would have answered "matches no files".
func TestExpandGlobs_OutsidePatternIsNotLookedUp(t *testing.T) {
	outside := filepath.Join(t.TempDir(), "absent")
	for _, pat := range []string{
		filepath.Join(outside, "*.sql"),
		filepath.Join(outside, "schema.sql"),
		filepath.Join(outside, "*", "db", "*.sql"),
		"../absent/*.sql",
		"../absent/schema.sql",
	} {
		_, err := Config{Dir: t.TempDir()}.ExpandGlobs([]string{pat})
		if err == nil || !strings.Contains(err.Error(), string(diagnostics.CodePathEscape)) {
			t.Errorf("pattern %q: want SQLETCH306 before the lookup, got %v", pat, err)
		}
	}
}

// Runs on every platform: `??` right after a drive letter is the name of
// a device namespace to path/filepath on Windows.
func TestFixedPrefix(t *testing.T) {
	const sep = string(filepath.Separator)
	root := filepath.VolumeName(t.TempDir()) + sep
	for pattern, want := range map[string]string{
		root + "??" + sep + "db" + sep + "*.sql": root,
		root + "??" + sep + "*.sql":              root,
		root + "db" + sep + "??" + sep + "x.sql": root + "db" + sep,
		root + "db" + sep + "x.sql":              root + "db" + sep + "x.sql",
		root + "*":                               root,
		"db" + sep + "*.sql":                     "db" + sep,
		"*.sql":                                  "",
	} {
		if got := fixedPrefix(pattern); got != want {
			t.Errorf("fixedPrefix(%q) = %q, want %q", pattern, got, want)
		}
	}
}

func TestPatternLeavesRoot(t *testing.T) {
	if filepath.Separator != '/' {
		t.Skip("the cases are spelled with slashes and no volume name")
	}
	for _, tc := range []struct {
		dir, pattern string
		want         bool
	}{
		// Inside: expanded, and every match is checked.
		{"/work/proj", "/work/proj/db/schema.sql", false},
		{"/work/proj", "/work/proj/db/*.sql", false},
		{"/work/proj", "/work/proj/*/*.sql", false},
		{".", "db/*.sql", false},
		{".", "*.sql", false},
		{"../proj", "../proj/db/*.sql", false},
		// Above: the wildcard may stand for the project directory.
		{"/work/proj", "/work/*/db/*.sql", false},
		{"/work/proj", "/*/proj/db/*.sql", false},
		{"/work/proj", `/work/pr\oj/db/*.sql`, false},
		// Elsewhere: no match could be accepted.
		{"/work/proj", "/work/other/db/*.sql", true},
		{"/work/proj", "/work/proj-old/*.sql", true},
		{"/work/proj", "/net/host.example/share/*.sql", true},
		{".", "/work/proj/db/*.sql", true},
		{".", "../other/*.sql", true},
		{".", "../*/db/*.sql", true}, // no match is accepted either
	} {
		if got := (Config{Dir: tc.dir}).patternLeavesRoot(tc.pattern); got != tc.want {
			t.Errorf("dir %q, pattern %q: leaves = %v, want %v", tc.dir, tc.pattern, got, tc.want)
		}
	}
}
