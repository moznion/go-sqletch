package codegen

import (
	"slices"
	"testing"
)

// A predicate constructor declares its parameters as "name type" and
// passes them on by bare name; both spellings come from lowerFirst and
// must be the same identifier. A name that is one initialism (ID, URL)
// used to be lowered as "iD" in the declaration and "id" in the body,
// so the generated constructor did not compile.
func TestLowerFirst_DeclarationAndUseAgree(t *testing.T) {
	names := []string{"ID", "URL", "IDList", "ScopeOwner", "X", "HTTPServerID"}
	var decls []string
	for _, n := range names {
		decls = append(decls, n+" int64")
	}
	bare, typed := lowerFirst(names), lowerFirst(decls)
	want := []string{"id", "url", "idList", "scopeOwner", "x", "httpServerID"}
	if !slices.Equal(bare, want) {
		t.Errorf("bare names: got %v, want %v", bare, want)
	}
	for i := range names {
		if typed[i] != want[i]+" int64" {
			t.Errorf("declaration of %s: got %q, want %q", names[i], typed[i], want[i]+" int64")
		}
	}
	if got := lowerFirst([]string{"IDList []int64", "Opts map[string]any"}); !slices.Equal(got, []string{"idList []int64", "opts map[string]any"}) {
		t.Errorf("composite types: got %v", got)
	}
}
