package runtime

import (
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"slices"
	"sort"
	"strings"
	"testing"
)

// rejectSentinels is every exported sentinel a refused call can carry
// to [Observer.ObserveReject]: the errors composition and its argument
// conversions return before any SQL is sent.
var rejectSentinels = map[string]error{
	"ErrChooseRequired":   ErrChooseRequired,
	"ErrOrderKey":         ErrOrderKey,
	"ErrFilterRequired":   ErrFilterRequired,
	"ErrTreeTooLarge":     ErrTreeTooLarge,
	"ErrTreePredicate":    ErrTreePredicate,
	"ErrTreeArity":        ErrTreeArity,
	"ErrTreeEmptyOr":      ErrTreeEmptyOr,
	"ErrShapeKeyLimit":    ErrShapeKeyLimit,
	"ErrShapeNotExpanded": ErrShapeNotExpanded,
	"ErrNoCipher":         ErrNoCipher,
	"ErrRecordValue":      ErrRecordValue,
}

// notRejections are the exported sentinels no composition returns: the
// Explain methods and CheckSQLMode return them and report nothing to the
// observer, and a failed decryption is reported as a failed execution.
var notRejections = []string{"ErrExplainNoTx", "ErrExplainRollback", "ErrExplainRollbackAbandoned", "ErrExplainUnsupported", "ErrMySQLSQLMode", "ErrStoredNull"}

// exportedErrSentinels lists the exported package-level Err variables
// declared in the package's non-test sources.
func exportedErrSentinels(t *testing.T) (names []string, files []*ast.File) {
	t.Helper()
	entries, err := os.ReadDir(".")
	if err != nil {
		t.Fatal(err)
	}
	fset := token.NewFileSet()
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".go") || strings.HasSuffix(e.Name(), "_test.go") {
			continue
		}
		f, err := parser.ParseFile(fset, e.Name(), nil, parser.ParseComments)
		if err != nil {
			t.Fatal(err)
		}
		if f.Name.Name != "runtime" {
			t.Fatalf("%s declares package %s", e.Name(), f.Name.Name)
		}
		files = append(files, f)
	}
	for _, f := range files {
		for _, d := range f.Decls {
			gd, ok := d.(*ast.GenDecl)
			if !ok || gd.Tok != token.VAR {
				continue
			}
			for _, spec := range gd.Specs {
				for _, n := range spec.(*ast.ValueSpec).Names {
					if strings.HasPrefix(n.Name, "Err") && n.IsExported() {
						names = append(names, n.Name)
					}
				}
			}
		}
	}
	sort.Strings(names)
	return names, files
}

// Every exported sentinel is either a rejection or listed as not one. A
// sentinel added to the package fails here until it is placed, and
// placing it among the rejections obliges the contract below.
func TestRejectSentinels_CoverEveryExportedErr(t *testing.T) {
	declared, _ := exportedErrSentinels(t)
	var placed []string
	for name := range rejectSentinels {
		placed = append(placed, name)
	}
	placed = append(placed, notRejections...)
	sort.Strings(placed)
	if !slices.Equal(declared, placed) {
		t.Fatalf("exported Err sentinels and their classification differ:\ndeclared   %v\nclassified %v", declared, placed)
	}

	// The sentinels are pairwise distinct under errors.Is, wrapped or
	// not, so an observer's errors.Is chain gives each its own class.
	for a, ea := range rejectSentinels {
		wrapped := fmt.Errorf("%w: detail", ea)
		for b, eb := range rejectSentinels {
			if got, want := errors.Is(wrapped, eb), a == b; got != want {
				t.Errorf("errors.Is(wrapped %s, %s) = %v, want %v", a, b, got, want)
			}
		}
	}
}

// The ObserveReject contract names every sentinel an implementation
// must classify, and no other.
func TestObserveRejectDoc_NamesEveryRejectSentinel(t *testing.T) {
	_, files := exportedErrSentinels(t)
	doc := ""
	for _, f := range files {
		ast.Inspect(f, func(n ast.Node) bool {
			ts, ok := n.(*ast.TypeSpec)
			if !ok || ts.Name.Name != "Observer" {
				return true
			}
			for _, m := range ts.Type.(*ast.InterfaceType).Methods.List {
				if len(m.Names) == 1 && m.Names[0].Name == "ObserveReject" {
					doc = m.Doc.Text()
				}
			}
			return false
		})
	}
	if doc == "" {
		t.Fatal("Observer.ObserveReject has no doc comment")
	}
	for name := range rejectSentinels {
		if !strings.Contains(doc, "["+name+"]") {
			t.Errorf("the ObserveReject contract does not name [%s]", name)
		}
	}
	for _, name := range notRejections {
		if strings.Contains(doc, name) {
			t.Errorf("the ObserveReject contract names %s, which no refused call carries", name)
		}
	}
}

// A leaf with the wrong argument count is refused as ErrTreeArity on
// the composing and on the cached path, and as nothing else.
func TestTreeArity_IsItsOwnRejection(t *testing.T) {
	frags := arityFrags()
	tree := And(NewLeaf(0, int64(1)), NewLeaf(1, "one-of-two"))
	_, _, composeErr := ComposeTree(frags, ShapeKey{}, tree, DefaultTreeCaps)
	_, _, cacheErr := NewComposedCache(4).GetTree("Q", frags, ShapeKey{Trees: []string{tree.Encode()}}, tree, DefaultTreeCaps)
	for path, err := range map[string]error{"ComposeTree": composeErr, "GetTree": cacheErr} {
		for name, sentinel := range rejectSentinels {
			if got, want := errors.Is(err, sentinel), name == "ErrTreeArity"; got != want {
				t.Errorf("%s: errors.Is(%v, %s) = %v, want %v", path, err, name, got, want)
			}
		}
	}
}
