package runtime

import (
	"errors"
	"testing"
)

// An Or without operands matches nothing, and the composer has no
// verified text for "nothing": the only empty form it renders is TRUE.
// A caller who builds Or(leaves...) from a list that turns out empty
// (the tenants a user may read) must therefore get an error, never
// every row. This holds on required and optional trees alike.
func TestEmptyOrIsRefused(t *testing.T) {
	frags := arityFrags()
	leaf := NewLeaf(0, int64(1))
	for name, tree := range map[string]Tree{
		"Or()":                Or(),
		"Or(zero, zero)":      Or(Tree{}, Tree{}),
		"Or(Or())":            Or(Or()),
		"And(leaf, Or())":     And(leaf, Or()),
		"Or(leaf, Or())":      Or(leaf, Or()),
		"Or(leaf, And(Or()))": Or(leaf, And(Or())),
		"Or(And())":           Or(And()),
	} {
		t.Run(name, func(t *testing.T) {
			if tree.IsZero() {
				t.Fatal("reports IsZero: an optional tree would render TRUE")
			}
			sql, binds, err := ComposeTree(frags, ShapeKey{}, tree, DefaultTreeCaps)
			if !errors.Is(err, ErrTreeEmptyOr) {
				t.Fatalf("ComposeTree: err %v, want ErrTreeEmptyOr", err)
			}
			if sql != "" || binds != nil {
				t.Fatalf("composed SQL anyway: %q / %v", sql, binds)
			}
			c := NewComposedCache(8)
			if _, _, err := c.GetTree("Q", frags, ShapeKey{}, tree, DefaultTreeCaps); !errors.Is(err, ErrTreeEmptyOr) {
				t.Fatalf("GetTree: err %v, want ErrTreeEmptyOr", err)
			}
			if s := c.Stats(); s.Entries != 0 {
				t.Fatalf("a refused tree left %d cache entries", s.Entries)
			}
		})
	}
}

// A warm entry of the same query must not serve an empty Or either.
func TestEmptyOrIsRefused_WarmCache(t *testing.T) {
	frags := arityFrags()
	c := NewComposedCache(8)
	for _, good := range []Tree{NewLeaf(0, int64(1)), Unscoped(), Or(NewLeaf(0, int64(1)), NewLeaf(2, int64(2)))} {
		if _, _, err := c.GetTree("Q", frags, ShapeKey{}, good, DefaultTreeCaps); err != nil {
			t.Fatal(err)
		}
	}
	if _, _, err := c.GetTree("Q", frags, ShapeKey{}, Or(), DefaultTreeCaps); !errors.Is(err, ErrTreeEmptyOr) {
		t.Fatalf("GetTree on a warm cache: err %v, want ErrTreeEmptyOr", err)
	}
}

// An And without operands constrains nothing, which is what the zero
// Tree says: generated code refuses it on a required @filter-tree!
// (ErrFilterRequired) and an optional one renders TRUE. It is never
// Unscoped(), the one deliberate opt-out.
func TestEmptyAndIsTheZeroTree(t *testing.T) {
	for name, tree := range map[string]Tree{
		"And()":           And(),
		"And(zero, zero)": And(Tree{}, Tree{}),
		"And(And())":      And(And()),
	} {
		if !tree.IsZero() {
			t.Errorf("%s is not the zero Tree: a required @filter-tree! would accept it", name)
		}
	}
	// Non-empty combinations are unchanged.
	a, b := NewLeaf(0, int64(1)), NewLeaf(2, int64(2))
	for _, tc := range []struct {
		tree Tree
		want string
	}{
		{And(a, Tree{}), "p0"},
		{Or(a, Tree{}), "p0"},
		{And(a, And()), "p0"},
		{And(a, b), "&(p0,p2)"},
		{Or(a, b), "|(p0,p2)"},
		{Or(a, Unscoped()), "|(p0,T)"},
	} {
		if got := tc.tree.Encode(); got != tc.want {
			t.Errorf("encoding %q, want %q", got, tc.want)
		}
	}
}
