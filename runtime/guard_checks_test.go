package runtime

import (
	"errors"
	"math"
	"runtime"
	"slices"
	"testing"
)

// The checks pinned here guard the public runtime against caller-built
// values (sort keys, filter trees) and against its own cache serving a
// foreign shape. Each test fails when its check is removed or loosened;
// none needs a database.

// An @order-by selection is key<<1|desc. The first value past the last
// key must be refused in both directions: accepted, it indexes the key
// table out of range at composition.
func TestOrderSeq_RejectsFirstKeyPastTheEnd(t *testing.T) {
	for _, numKeys := range []int{1, 3, MaxOrderKeys} {
		for _, desc := range []int{0, 1} {
			v := numKeys<<1 | desc
			seq, err := OrderSeq([]int{v}, numKeys)
			if !errors.Is(err, ErrOrderKey) {
				t.Errorf("OrderSeq(%d) with %d keys: got %v / %v, want ErrOrderKey", v, numKeys, seq, err)
			}
		}
		// The last key itself stays selectable.
		if _, err := OrderSeq([]int{(numKeys-1)<<1 | 1}, numKeys); err != nil {
			t.Errorf("last key of %d must be accepted: %v", numKeys, err)
		}
	}
}

// A negative selection has a negative key (arithmetic shift), which is
// below every upper bound, and its uint8 truncation is a valid-looking
// element: -256 becomes key 0 ascending, -1 becomes key 127 descending.
// Only the sign check refuses them.
func TestOrderSeq_RejectsNegativeValues(t *testing.T) {
	type sortKey int
	for _, v := range []sortKey{-1, -2, -255, -256, -257, math.MinInt} {
		seq, err := OrderSeq([]sortKey{v}, 4)
		if !errors.Is(err, ErrOrderKey) {
			t.Errorf("OrderSeq(%d): got %v / %v, want ErrOrderKey", v, seq, err)
		}
		// Also behind a valid selection, where a truncated value would
		// compose as a second key.
		seq, err = OrderSeq([]sortKey{2, v}, 4)
		if !errors.Is(err, ErrOrderKey) {
			t.Errorf("OrderSeq(2, %d): got %v / %v, want ErrOrderKey", v, seq, err)
		}
	}
}

// composeNoPanic runs one composition and reports a panic as a test
// failure instead of taking the test binary down.
func composeNoPanic(t *testing.T, what string, f func() error) error {
	t.Helper()
	var err error
	func() {
		defer func() {
			if r := recover(); r != nil {
				t.Errorf("%s panicked: %v", what, r)
			}
		}()
		err = f()
	}()
	return err
}

// A hand-built leaf with a negative predicate index is below the upper
// bound check; unrefused it indexes the predicate table at -1.
func TestTreeLeafNegativePredicate(t *testing.T) {
	frags := arityFrags()
	for _, pred := range []int16{-1, -2, math.MinInt16} {
		trees := map[string]Tree{
			"alone":  NewLeaf(pred, int64(1)),
			"nested": And(NewLeaf(0, int64(1)), Or(NewLeaf(2, int64(2)), NewLeaf(pred, int64(3)))),
		}
		for _, name := range []string{"alone", "nested"} {
			tree := trees[name]
			err := composeNoPanic(t, "ComposeTree", func() error {
				sql, binds, err := ComposeTree(frags, ShapeKey{}, tree, DefaultTreeCaps)
				if sql != "" || binds != nil {
					t.Errorf("predicate %d (%s) composed anyway: %q / %v", pred, name, sql, binds)
				}
				return err
			})
			if !errors.Is(err, ErrTreePredicate) {
				t.Errorf("ComposeTree, predicate %d (%s): got %v, want ErrTreePredicate", pred, name, err)
			}

			c := NewComposedCache(4)
			err = composeNoPanic(t, "GetTree", func() error {
				_, _, err := c.GetTree("Q", frags, ShapeKey{Trees: []string{"x"}}, tree, DefaultTreeCaps)
				return err
			})
			if !errors.Is(err, ErrTreePredicate) {
				t.Errorf("GetTree, predicate %d (%s): got %v, want ErrTreePredicate", pred, name, err)
			}
			if len(c.m) != 0 {
				t.Errorf("a refused tree left %d cache entries", len(c.m))
			}
		}
	}
}

// The cache composes outside its mutex, so an entry can appear under
// the caller's map key between the miss and the insert. That entry is
// kept only when its FULL key matches; one filed there for another
// shape (an encoding collision) must be dropped, never returned.
//
// White-box: the composer draws its scratch buffer from composeBufs
// exactly once, after the miss and before the insert, so the pool's New
// hook is where the colliding entry is planted.
func TestCache_CollidingEntryInsertedDuringCompose(t *testing.T) {
	frags := benchFrags()
	victim := ShapeKey{Guards: 0x1, Choices: []uint8{0}}
	other := ShapeKey{Guards: 0x2, Choices: []uint8{0}}
	wantSQL, wantIdx := ComposeStyle(StyleDollar, frags, victim)
	foreignSQL, foreignBinds, err := ComposeTreeStyle(StyleDollar, frags, other, Tree{}, DefaultTreeCaps)
	if err != nil {
		t.Fatal(err)
	}
	if wantSQL == foreignSQL {
		t.Fatal("fixture: the two shapes must compose differently")
	}

	var buf [keyBufSize]byte
	mk := append(buf[:0], '0'+byte(StyleDollar), '|')
	mk = append(mk, "Q|"...)
	mapKey := string(victim.appendTo(mk))

	origNew := composeBufs.New
	t.Cleanup(func() { composeBufs.New = origNew })

	// The hook runs only when the pool is empty; two collections empty
	// it (the second drops the victim cache). A buffer returned by
	// another goroutine in between is the one thing that can keep the
	// hook from running, so the attempt is repeated rather than assumed.
	for attempt := 0; attempt < 20; attempt++ {
		c := NewComposedCache(16)
		planted := false
		composeBufs.New = func() any {
			if !planted {
				planted = true
				c.mu.Lock()
				if len(c.m) != 0 {
					c.mu.Unlock()
					panic("fixture: the cache must still be empty while the victim composes")
				}
				e := newCacheEntry(mapKey, "Q", other, foreignSQL, foreignBinds)
				e.el = c.order.PushFront(e)
				c.m[mapKey] = e
				c.sqlBytes += int64(len(foreignSQL))
				c.totalBytes += entryBytes(e)
				c.mu.Unlock()
			}
			return origNew()
		}
		runtime.GC()
		runtime.GC()
		gotSQL, gotIdx := c.Get("Q", frags, victim)
		composeBufs.New = origNew
		if !planted {
			continue
		}

		if gotSQL != wantSQL || !slices.Equal(gotIdx, wantIdx) {
			t.Fatalf("served the entry another shape inserted during composition:\n got %q %v\nwant %q %v",
				gotSQL, gotIdx, wantSQL, wantIdx)
		}
		c.mu.Lock()
		defer c.mu.Unlock()
		if len(c.m) != 1 {
			t.Fatalf("cache holds %d entries, want 1 (the victim's)", len(c.m))
		}
		e := c.m[mapKey]
		if e == nil || !keysEqual(e.key, victim) || e.sql != wantSQL {
			t.Fatalf("resident entry is %+v, want the victim's", e)
		}
		if c.sqlBytes != int64(len(e.sql)) || c.totalBytes != entryBytes(e) {
			t.Fatalf("byte accounting drifted: sql=%d total=%d, want %d/%d",
				c.sqlBytes, c.totalBytes, len(e.sql), entryBytes(e))
		}
		return
	}
	t.Fatal("fixture: the compose buffer pool never called New, so no entry was planted")
}

// A nil order sequence is the maximal rendering (every key; verification
// only) and an empty one is default-or-omit. They are different SQL, so
// their canonical encodings must differ: the encoding is the cache's
// index and the name verification keys are compared by.
func TestShapeKeyString_NilAndEmptyOrderDiffer(t *testing.T) {
	for _, tc := range []struct {
		key  ShapeKey
		want string
	}{
		{ShapeKey{Orders: [][]uint8{nil}}, "g=0;o=*"},
		{ShapeKey{Orders: [][]uint8{{}}}, "g=0;o=-"},
		{ShapeKey{Guards: 3, Orders: [][]uint8{nil, {}, {2, 5}}}, "g=3;o=*|-|1a,2d"},
		{ShapeKey{Guards: 3, Orders: [][]uint8{{}, nil, {2, 5}}}, "g=3;o=-|*|1a,2d"},
	} {
		if got := tc.key.String(); got != tc.want {
			t.Errorf("%#v encodes as %q, want %q", tc.key, got, tc.want)
		}
	}

	// Through composition: the two shapes render differently, and the
	// cache keeps one entry for each.
	frags := []Frag{
		{Kind: Skel, Text: "SELECT 1 FROM t\n"},
		{Kind: OrderBy, Cases: []Case{{Text: "t.a"}, {Text: "t.b"}}, Default: &Case{Text: "ORDER BY t.id"}},
	}
	maximal := ShapeKey{Orders: [][]uint8{nil}}
	def := ShapeKey{Orders: [][]uint8{{}}}
	maxSQL, _ := ComposeStyle(StyleDollar, frags, maximal)
	defSQL, _ := ComposeStyle(StyleDollar, frags, def)
	if maxSQL == defSQL {
		t.Fatalf("fixture: maximal and default order must render differently, both %q", maxSQL)
	}
	c := NewComposedCache(16)
	for range 3 {
		if got, _ := c.Get("Q", frags, maximal); got != maxSQL {
			t.Fatalf("maximal order: got %q, want %q", got, maxSQL)
		}
		if got, _ := c.Get("Q", frags, def); got != defSQL {
			t.Fatalf("default order: got %q, want %q", got, defSQL)
		}
	}
	if c.misses != 2 || c.inserts != 2 || len(c.m) != 2 {
		t.Fatalf("misses=%d inserts=%d entries=%d over 3 calls of each shape, want 2/2/2",
			c.misses, c.inserts, len(c.m))
	}
}

// Under StyleDollar a bind source placed twice reuses its number. The
// source is (FromTree, Idx): a @filter-tree argument and a params-struct
// field with the same index are different values and must get different
// placeholders.
func TestDollarPlaceholder_TreeAndStructArgsNeverShare(t *testing.T) {
	frags := []Frag{
		{Kind: Skel, Text: "SELECT id FROM t WHERE x = :x AND y = :y AND ",
			ParamSpans: []Span{{Start: 27, End: 29}, {Start: 38, End: 40}}, ParamIdx: []int16{0, 1}},
		{Kind: FilterTree, Cases: []Case{
			{Text: "a = :one", ParamSpans: []Span{{Start: 4, End: 8}}, ParamIdx: []int16{0}},
			{Text: "d = :two", ParamSpans: []Span{{Start: 4, End: 8}}, ParamIdx: []int16{0}},
		}},
		{Kind: Skel, Text: " AND z = :x", ParamSpans: []Span{{Start: 9, End: 11}}, ParamIdx: []int16{0}},
	}
	tree := And(NewLeaf(0, "tree-0"), NewLeaf(1, "tree-1"))

	sql, binds, err := ComposeTreeStyle(StyleDollar, frags, ShapeKey{}, tree, DefaultTreeCaps)
	if err != nil {
		t.Fatal(err)
	}
	const wantSQL = "SELECT id FROM t WHERE x = $1 AND y = $2 AND ((a = $3) AND (d = $4)) AND z = $1"
	if sql != wantSQL {
		t.Errorf("composed\n got %q\nwant %q", sql, wantSQL)
	}
	wantBinds := []Bind{{Idx: 0}, {Idx: 1}, {FromTree: true, Idx: 0}, {FromTree: true, Idx: 1}}
	if !slices.Equal(binds, wantBinds) {
		t.Errorf("bind plan %+v, want %+v", binds, wantBinds)
	}
	args := ResolveArgs(binds, []any{"struct-0", "struct-1"}, TreeArgs(tree))
	if want := []any{"struct-0", "struct-1", "tree-0", "tree-1"}; !slices.Equal(args, want) {
		t.Errorf("driver arguments %v, want %v", args, want)
	}

	// The cached path serves the same plan.
	c := NewComposedCache(4)
	for range 2 {
		gotSQL, gotBinds, err := c.GetTreeStyle(StyleDollar, "Q", frags, ShapeKey{Trees: []string{tree.Encode()}}, tree, DefaultTreeCaps)
		if err != nil {
			t.Fatal(err)
		}
		if gotSQL != sql || !slices.Equal(gotBinds, binds) {
			t.Errorf("cache served %q %+v, want %q %+v", gotSQL, gotBinds, sql, binds)
		}
	}
}
