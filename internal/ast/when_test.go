package ast

import (
	"slices"
	"testing"
)

func TestGuardsPossible(t *testing.T) {
	frag := func(cond string) string { return "@when(" + cond + ")\n  AND t.a = 1\n@end\n" }
	for _, tc := range []struct {
		name, body string
		possible   []uint64 // guard masks, bit i = the i-th distinct condition
	}{
		{"presence atoms are independent", "@if-present(a)\n  AND t.a = :a\n@endif\n@if-present(b)\n  AND t.b = :b\n@endif\n", []uint64{0, 1, 2, 3}},
		{"one boolean condition", frag("f = true"), []uint64{0, 1}},
		{"both booleans", frag("f = true") + frag("f = false"), []uint64{1, 2}},
		{"= true and != false are one", frag("f = true") + frag("f != false"), []uint64{0, 3}},
		{"two strings", frag("m = 'a'") + frag("m = 'b'"), []uint64{0, 1, 2}},
		{"equal and not equal", frag("m = 'a'") + frag("m != 'a'"), []uint64{1, 2}},
		{"equal and not equal to another", frag("m = 'a'") + frag("m != 'b'"), []uint64{0, 2, 3}},
		{"two not equal", frag("m != 'a'") + frag("m != 'b'"), []uint64{1, 2, 3}},
		{"two parameters", frag("f = true") + frag("g = true"), []uint64{0, 1, 2, 3}},
		{"two integers", frag("n = 1") + frag("n = 2"), []uint64{0, 1, 2}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			q := scanOne(t, "-- name: Q :many\nSELECT t.a FROM t WHERE TRUE\n"+tc.body+";\n")
			var got []uint64
			for mask := range uint64(1) << len(q.GuardAtoms) {
				if GuardsPossible(q, mask) {
					got = append(got, mask)
				}
			}
			if !slices.Equal(got, tc.possible) {
				t.Errorf("possible masks = %v, want %v", got, tc.possible)
			}
		})
	}
}
