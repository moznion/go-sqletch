package otelsqletch

import (
	"os"
	"regexp"
	"testing"
)

// The adapter is a module of its own and is developed against the
// repository's root module through a replace directive. A replace is
// ignored when another module depends on this one, so the version the
// require line names is the one a consumer's build resolves: it must be
// a released version of the root module. With the placeholder v0.0.0
// `go get` of this module fails ("unknown revision v0.0.0").
//
// The test checks the form of the version only. Whether that version
// has every runtime symbol the adapter uses shows only in a build
// without the replace directive.
func TestModuleRequiresReleasedRoot(t *testing.T) {
	src, err := os.ReadFile("go.mod")
	if err != nil {
		t.Fatal(err)
	}
	m := regexp.MustCompile(`(?m)^\s*github\.com/moznion/go-sqletch (v\S+)\s*$`).FindSubmatch(src)
	if m == nil {
		t.Fatal("go.mod does not require github.com/moznion/go-sqletch")
	}
	version := string(m[1])
	if !regexp.MustCompile(`^v\d+\.\d+\.\d+$`).MatchString(version) || version == "v0.0.0" {
		t.Fatalf("go.mod requires github.com/moznion/go-sqletch %s; want a released version (vX.Y.Z, not v0.0.0)", version)
	}
}
