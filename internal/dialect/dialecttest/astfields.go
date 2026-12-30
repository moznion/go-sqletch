package dialecttest

import (
	"errors"
	"fmt"
	"go/importer"
	"go/token"
	"go/types"
	"io"
	"maps"
	"os"
	"os/exec"
	"slices"
	"strings"
	"testing"
)

// ASTType is one struct type of a third-party AST package that a walker
// can meet: a node, or a helper struct through which a node is reached
// (rqlite's CTE and CollationClause are not nodes themselves).
type ASTType struct {
	Name string
	// Interfaces are the package's exported interfaces that embed the
	// root node interface and that the type (or its pointer) implements,
	// sorted.
	Interfaces []string
	// ChildFields are the fields that can hold a node, in declaration
	// order. Unexported and embedded fields are included.
	ChildFields []ASTField
	// Fields are the names of all fields, in declaration order.
	Fields []string
}

// ASTField is a field that can hold a node: directly, through pointers,
// slices, arrays or maps, or inside a helper struct.
type ASTField struct {
	Name string
	// Holds are the names of the struct types whose values the field can
	// hold, sorted. An interface-typed field holds every node that
	// implements the interface, so `any` holds all of them.
	Holds []string
}

// ASTTypes enumerates the struct types of the package at pkgPath from its
// compiled type information, so the list cannot omit a type or a field the
// parser module really has. nodeInterface names the root interface every
// AST node implements.
//
// The package is resolved with "go list" in the test's module: it is the
// version the walkers are compiled against.
func ASTTypes(t testing.TB, pkgPath, nodeInterface string) map[string]ASTType {
	t.Helper()
	pkg, err := loadExportData(pkgPath)
	if err != nil {
		t.Fatalf("loading type information of %s: %v", pkgPath, err)
	}
	scope := pkg.Scope()
	rootObj := scope.Lookup(nodeInterface)
	if rootObj == nil {
		t.Fatalf("%s declares no %s", pkgPath, nodeInterface)
	}
	root, ok := rootObj.Type().Underlying().(*types.Interface)
	if !ok {
		t.Fatalf("%s.%s is not an interface", pkgPath, nodeInterface)
	}

	var structs []*types.Named
	c := astClassifier{bearing: map[*types.Named]bool{}}
	ifaces := map[string]*types.Interface{}
	for _, name := range scope.Names() {
		tn, ok := scope.Lookup(name).(*types.TypeName)
		if !ok || tn.IsAlias() {
			continue
		}
		named, ok := tn.Type().(*types.Named)
		if !ok {
			continue
		}
		switch u := named.Underlying().(type) {
		case *types.Struct:
			structs = append(structs, named)
			if implements(named, root) {
				c.nodes = append(c.nodes, named)
				c.bearing[named] = true
			}
		case *types.Interface:
			if tn.Exported() && types.Implements(named, root) {
				ifaces[name] = u
			}
		}
	}
	// A helper struct holds a node when one of its fields does; helpers
	// nest (and recurse), so repeat until nothing changes.
	for changed := true; changed; {
		changed = false
		for _, named := range structs {
			if !c.bearing[named] && len(c.holds(named.Underlying())) > 0 {
				c.bearing[named], changed = true, true
			}
		}
	}

	out := map[string]ASTType{}
	for _, named := range structs {
		if !c.bearing[named] {
			continue
		}
		at := ASTType{Name: named.Obj().Name()}
		for f := range named.Underlying().(*types.Struct).Fields() {
			at.Fields = append(at.Fields, f.Name())
			if held := c.holds(f.Type()); len(held) > 0 {
				at.ChildFields = append(at.ChildFields, ASTField{
					Name: f.Name(), Holds: slices.Sorted(maps.Keys(held)),
				})
			}
		}
		for name, iface := range ifaces {
			if implements(named, iface) {
				at.Interfaces = append(at.Interfaces, name)
			}
		}
		slices.Sort(at.Interfaces)
		out[at.Name] = at
	}
	return out
}

// Implementers returns the sorted names of the types that implement the
// package's interface iface.
func Implementers(all map[string]ASTType, iface string) []string {
	var out []string
	for name, at := range all {
		if slices.Contains(at.Interfaces, iface) {
			out = append(out, name)
		}
	}
	slices.Sort(out)
	return out
}

// Reachable returns the sorted names of the types a tree rooted at one of
// roots can contain. narrow replaces what a field ("Type.Field") holds
// where the parser's grammar fills it with less than its Go type admits.
func Reachable(t testing.TB, all map[string]ASTType, roots []string, narrow map[string][]string) []string {
	t.Helper()
	//maporder:ok test failures, one per key: their order reaches no output
	for key := range narrow {
		typ, field, _ := strings.Cut(key, ".")
		if !slices.ContainsFunc(all[typ].ChildFields, func(f ASTField) bool { return f.Name == field }) {
			t.Errorf("narrowed field %s does not exist or holds no node", key)
		}
	}
	seen := map[string]bool{}
	todo := slices.Clone(roots)
	for len(todo) > 0 {
		name := todo[len(todo)-1]
		todo = todo[:len(todo)-1]
		if seen[name] {
			continue
		}
		at, ok := all[name]
		if !ok {
			t.Fatalf("no AST type named %s", name)
		}
		seen[name] = true
		for _, f := range at.ChildFields {
			held, ok := narrow[name+"."+f.Name]
			if !ok {
				held = f.Holds
			}
			todo = append(todo, held...)
		}
	}
	return slices.Sorted(maps.Keys(seen))
}

// CheckRegistry reports every item of found that registered does not
// account for, and every registered key that is no longer in found.
func CheckRegistry[V any](t testing.TB, what string, found []string, registered map[string]V) {
	t.Helper()
	for _, name := range found {
		if _, ok := registered[name]; !ok {
			t.Errorf("%s: %s is not registered; make the walkers handle it and register how, or register why they need not", what, name)
		}
	}
	for _, name := range slices.Sorted(maps.Keys(registered)) {
		if !slices.Contains(found, name) {
			t.Errorf("%s: %s is registered but the parser no longer has it; delete the entry", what, name)
		}
	}
}

func implements(named *types.Named, iface *types.Interface) bool {
	return types.Implements(named, iface) || types.Implements(types.NewPointer(named), iface)
}

type astClassifier struct {
	nodes []*types.Named
	// bearing marks the structs that are nodes or hold one.
	bearing map[*types.Named]bool
}

// holds returns the names of the bearing structs a value of typ can hold,
// looking through everything that is not itself a named struct.
func (c *astClassifier) holds(typ types.Type) map[string]bool {
	out := map[string]bool{}
	switch u := types.Unalias(typ).(type) {
	case *types.Pointer:
		return c.holds(u.Elem())
	case *types.Slice:
		return c.holds(u.Elem())
	case *types.Array:
		return c.holds(u.Elem())
	case *types.Map:
		maps.Copy(out, c.holds(u.Key()))
		maps.Copy(out, c.holds(u.Elem()))
	case *types.Struct:
		for f := range u.Fields() {
			maps.Copy(out, c.holds(f.Type()))
		}
	case *types.Interface:
		for _, n := range c.nodes {
			if implements(n, u) {
				out[n.Obj().Name()] = true
			}
		}
	case *types.Named:
		if _, ok := u.Underlying().(*types.Struct); !ok {
			return c.holds(u.Underlying())
		}
		if c.bearing[u] {
			out[u.Obj().Name()] = true
		}
	}
	return out
}

// loadExportData type-checks nothing itself: it reads the export data the
// go command has built (and cached) for the package and its dependencies.
func loadExportData(pkgPath string) (*types.Package, error) {
	cmd := exec.Command("go", "list", "-export", "-deps", "-f", "{{.ImportPath}}\t{{.Export}}", pkgPath)
	raw, err := cmd.Output()
	if err != nil {
		if ee, ok := errors.AsType[*exec.ExitError](err); ok {
			return nil, fmt.Errorf("go list: %w: %s", err, ee.Stderr)
		}
		return nil, fmt.Errorf("go list: %w", err)
	}
	exports := map[string]string{}
	for line := range strings.Lines(string(raw)) {
		if path, file, ok := strings.Cut(strings.TrimSpace(line), "\t"); ok && file != "" {
			exports[path] = file
		}
	}
	lookup := func(path string) (io.ReadCloser, error) {
		file, ok := exports[path]
		if !ok {
			return nil, fmt.Errorf("no export data for %s", path)
		}
		return os.Open(file)
	}
	return importer.ForCompiler(token.NewFileSet(), "gc", lookup).Import(pkgPath)
}
