package config

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/moznion/go-sqletch/internal/diagnostics"
)

// One directory written in two ways is one directory: grouped apart, the
// two targets would remove each other's generated files.
func TestResolveTargets_SameDirectoryTwoSpellings(t *testing.T) {
	for _, tc := range []struct {
		name, first, second string
		collide             bool
	}{
		{name: "dot segment", first: "gen", second: "./gen", collide: true},
		{name: "trailing slash", first: "gen", second: "gen/", collide: true},
		{name: "back out of a directory", first: "gen", second: "x/../gen", collide: true},
		{name: "through a link", first: "real/gen", second: "link/gen", collide: true},
		{name: "through a link to a directory", first: "real", second: "link", collide: true},
		{name: "two directories", first: "gen", second: "gen2"},
		{name: "one below the other", first: "gen", second: "gen/sub"},
		{name: "the same spelling merges", first: "./gen", second: "./gen"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := project(t, `targets:
  - queries: [a/*.sql]
    output: {package: gen, path: one}
  - queries: [b/*.sql]
    output: {package: gen, path: two}
`, "a/x.sql", "b/y.sql")
			if err := os.MkdirAll(filepath.Join(cfg.Dir, "real"), 0o755); err != nil {
				t.Fatal(err)
			}
			symlink(t, "real", filepath.Join(cfg.Dir, "link"))
			cfg.Targets[0].Output.Path = tc.first
			cfg.Targets[1].Output.Path = tc.second
			res, diags := cfg.ResolveTargets()
			if got := diagWith(diags, diagnostics.CodeTargetCollision, "under different spellings"); got != tc.collide {
				t.Errorf("SQLETCH315 = %v, want %v; %+v", got, tc.collide, diags)
			}
			if !tc.collide && diagnostics.HasErrors(diags) {
				t.Errorf("want no error, got %+v", diags)
			}
			if tc.name == "the same spelling merges" && len(res.Targets) != 1 {
				t.Errorf("want one target, got %+v", res.Targets)
			}
		})
	}
}
