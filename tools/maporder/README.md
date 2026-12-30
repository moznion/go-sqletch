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
reported.

| Form | Why the order cannot matter |
|---|---|
| `out[k] = v`, `delete(out, k)` | a map element is written by the elements that produce its key |
| `n++`, `n += v`, `n \|= v` on an integer | commutative and associative |
| `x = <constant>`, `x = x \|\| cond`, `x = x && cond` | the same result from every order |
| `if v > hi { hi = v }`, `hi = max(hi, v)` | a running minimum or maximum |
| `s = append(s, …)` followed, after the loop, by a call that sorts `s` | the order is replaced |
| an assignment to, or a sort of, a value of the iteration | nothing leaves the iteration |
| `return` of values that mention no variable of the loop | every element that returns, returns the same |
| `continue`; `break` out of a nested statement | all elements are still visited |

"A value of the iteration" is a variable declared inside the loop (the
key and the element included), anything reached through one, and the
element of the ranged map at the loop's key. "A call that sorts" is a
call, later in the same function, of a function whose name contains
`sort` with the slice as an argument.

Reported, among others: an append that is not sorted in the same
function, a call made as a statement (the analyzer does not read the
callee), a writer that outlives the iteration passed to any call
(`fmt.Fprintf(w, …)`, `b.WriteString(…)`), string concatenation and
floating-point sums, `return` of a value taken from the element, and
`break`.

## Marking a loop

A loop that is order-independent for a reason the analyzer cannot see
carries a mark with that reason, on the line above the `for` or at its
end:

```go
//maporder:ok spans within one file are disjoint: at most one hint contains off
for name, hint := range q.TypeHints {
```

The mark is checked too: a mark without a reason, a mark on a loop that
passes without it, and a mark that is not on a loop over a map are
reported.

## Limits

The analyzer accepts a loop from the shape of its statements, so these
are not seen:

- two elements that write the same key of the output map
  (`out[normalize(k)] = v`): the last one wins;
- an effect inside a call that is not a statement and takes no writer
  (`x := record(k)`);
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
