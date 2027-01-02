# Map-order check

This directory holds a static analyzer that reports loops over a Go map
whose result can depend on the iteration order. The policy is
`docs/development/testing.md` §8.1; this file says what the analyzer
accepts and how to run it.

sqletch promises byte-identical output for identical input: renderings,
cache JSON, generated Go, composed SQL and the order of diagnostics. Go
randomizes map iteration, and a test sees an order-dependent loop only
when the orders it happens to draw differ, so the property is checked on
the code instead.

The analyzer is its own Go module. It is not a dependency of the sqletch
module and not part of `go test ./...`; it runs in the `lint` job of
`.github/workflows/ci.yml` and on demand.

## What is checked

Every `for … range` over a map, or over `maps.Keys`, `maps.Values` or
`maps.All`, in a non-test, non-generated file. A loop passes when every
statement of its body is one of the forms below; any other loop is
reported. The analyzer judges the shape of the statements and reads no
callee: it is a check of these forms, not a proof (see Limits).

| Form | Why the order cannot matter |
|---|---|
| `out[k] = …` at the loop's key, whose value the body does not change; `delete(out, k)` | every element writes an entry of its own |
| `out[x] = v` at another key, where `v` does not read `out[x]` | the entry is replaced, not accumulated (two elements with one `x`: see Limits) |
| `n++`, `n += v`, `n \|= v` on an integer | commutative and associative |
| `x = <constant>`, `x = x \|\| cond`, `x = x && cond` | the same result from every order |
| `if v > hi { hi = v }`, `hi = max(hi, v)` | a running minimum or maximum |
| `s = append(s, …)` followed, after the loop, by a call that sorts `s` | the order is replaced |
| an assignment to, or a sort of, a value of the iteration | nothing leaves the iteration |
| `return` of values that mention no variable of the loop | every element that returns, returns the same |
| `continue`; `break` out of a nested statement | all elements are still visited |

The forms that accumulate (`n += v`, `x = x || cond`, `max`) hold for an
element of an output map too. `out[x] = append(out[x], …)` and `out[x]
+= s` on a string at a key other than the loop's are reported: several
elements can share `x`, and the entry then keeps the map's order. A
value reads the entry also through a variable of the loop that was given
an entry of that map (`prev := out[x]`, `prev, ok := out[x]`, or a
variable assigned from such a one): `out[x] = append(prev, k)` is
reported like the direct form. So is a read under another name of the
map or of the key, given by `dst := out` or `y := x` anywhere in the
function. Which key the variable was read at is not compared, and
neither is what was done to it, so `out[b] = len(out[a])` through a
variable and a read-modify-write of a struct entry (`e := out[x]; e.n++;
out[x] = e`) are reported too; mark them.

A range over `maps.Values` has no key: two elements can hold the same
value. The loop's key counts as changed when the body assigns to the
variable or to a part of its value (`k = normalize(k)`, `k.ID = 0`,
`k.tags[0] = ""`), assigns it in a nested `range`, or takes its address
(`&k`, `k.tags[:]` of an array, a method with a pointer receiver).

"A value of the iteration" is a variable declared inside the loop (the
key and the element included), anything reached through one, and the
element of the ranged map at the loop's key. A variable given the entry
of any map at the loop's key (`p := recs[k]`) is one too, unless the
body puts a value from outside into that map (`recs[k] = h`); what a
field or an element of the entry refers to (`recs[k].parent`, and
`p.parent.children` through the variable) is not. A
variable of the loop that is given a pointer, map, slice or interface
living outside it (`p := h`, `var p = &x`, `p, ok := hs["shared"]`, the
element of a nested range over such a value) is not one: a write through
it leaves the iteration.

"A call that sorts" is a call, later in the same function, with the
slice as an argument, of `sort.Strings`, `Ints`, `Float64s`, `Slice`,
`SliceStable`, `Sort`, `Stable`, of `slices.Sort`, `SortFunc`,
`SortStableFunc`, or of a function or method outside those two packages
whose own name starts with `sort` or `Sort` (`sortNames`,
`diagnostics.Sort`). A conversion to another slice type and
`sort.Reverse` around the slice count as the slice
(`sort.Sort(sort.StringSlice(s))`), and so does the receiver of a method
without arguments and results (`sort.StringSlice(s).Sort()`). Another
name of the slice (`p := h` in the loop, `h.names` sorted after it) does
not count.
`sort.SearchStrings`, `slices.IsSorted` and a name that merely contains
the word do not count.

Reported, among others: an append that is not sorted in the same
function, a call made as a statement (the analyzer does not read the
callee), a writer that outlives the iteration passed to any call
(`fmt.Fprintf(w, …)`, `b.WriteString(…)`), string concatenation and
floating-point sums, `return` of a value taken from the element, and
`break`.

## Marking a loop

A loop that is order-independent for a reason the analyzer cannot see
carries a mark with that reason, alone on the line above the `for` or at
the end of the `for` line:

```go
//maporder:ok spans within one file are disjoint: at most one hint contains off
for name, hint := range q.TypeHints {
```

The mark is checked too: a mark without a reason, a mark on a loop that
passes without it, and a mark that is not on a loop over a map are
reported. A mark behind other code belongs to that line only, never to
the loop below it.

## Limits

The analyzer accepts a loop from the shape of its statements, so these
are not seen:

- two elements that write the same key of the output map
  (`out[normalize(k)] = v`): the last one wins;
- an effect inside a call that is not a statement and takes no writer
  (`x := record(k)`);
- a reference to an outside value that a call or conversion returns
  (`p := find(k)`), that a copied struct carries in a field
  (`c := h; c.items[0] = k`), that a type switch gives its variable
  (`switch p := h.(type)`), that a nested range takes from an iterator
  (`for p := range maps.Values(shared)`), or that the elements of a map
  share (two keys with one pointer, `p := m[k].parent` of the ranged map);
- an outside object put into every entry by an assignment with two results
  (`recs[k], ok = hs["shared"]`);
- a shared entry that is read under a computed index
  (`b := k % 2; out[b] = append(out[k%2], k)`), by a nested range over it,
  or through a field of a local struct;
- another name of a map that a call returns (`dst := pick(out)`): an entry
  read through it is taken as a read of another map;
- a sort that leaves ties (by span only, by one field): equal elements
  keep the map's order, also under a stable sort;
- a function that is named like a sort and does not sort, a sort that a
  branch skips, and a sort of another variable of the same name in an
  inner block;
- a slice that is appended to here and sorted by the caller: mark the
  loop and name the caller.

## Running it

```console
tools/maporder/run.sh            # the whole module, devdb files included
tools/maporder/run.sh ./internal/cli/
go test -C tools/maporder ./...  # the analyzer's own tests
```

`run.sh` builds the analyzer and runs it through `go vet -vettool`; it
exits non-zero on any finding. The accepted and reported forms are
pinned in `testdata/src/a/a.go`.
