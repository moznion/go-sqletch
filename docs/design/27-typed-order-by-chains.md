# sqletch Design — 27: Typed `@order-by` key chains

Status: ACCEPTED — owner decisions D1–D3 settled 2026-12-28;
implemented. Amends design 06 (codegen: more declarations per
`@order-by` block) and design 08 (`@order-by`). No change to the
scanner, the rules, renderings, the cache, or `runtime.Compose`.

## 1. Scope and motivation

This document defines the generated API a caller uses to select
`@order-by` keys when the selection is written out in Go source.

An `@order-by` block generates two constants per key, and the caller
passes a slice of them:

```go
Sort: []gen.ListUsersSortKey{
    gen.ListUsersSortCreatedAtAsc,
    gen.ListUsersSortCreatedAtDesc, // same key again
},
```

A key may appear at most once in a selection. The slice type cannot say
so: the selection above compiles and is refused only when the query
method runs (`runtime.ErrOrderKey`, "key 0 selected twice"). For a
selection that is fixed in the source, that is a mistake the compiler
can report.

## 2. Surface

Each `@order-by` block additionally generates a key chain: a
constructor, one function per key, and `Keys()`. A selection is built
by applying one function per key, first priority innermost, and is
handed to the params struct through `Keys()`:

```go
arg := gen.ListUsersParams{
    Sort: gen.ListUsersSortByCreatedAt(
        gen.ListUsersSortByEmail(gen.NewListUsersSortOrder(), runtime.Asc),
        runtime.Desc,
    ).Keys(), // ORDER BY u.email, u.created_at DESC
}
```

Applying a key's function to a chain that already holds the key does
not compile, whatever the direction:

```go
o := gen.ListUsersSortByCreatedAt(gen.NewListUsersSortOrder(), runtime.Asc)
gen.ListUsersSortByCreatedAt(o, runtime.Desc)
// in call to gen.ListUsersSortByCreatedAt, type
// gen.ListUsersSortOrder[runtime.OrderKeyUsed, runtime.OrderKeyFree,
// runtime.OrderKeyFree] of o does not match
// gen.ListUsersSortOrder[runtime.OrderKeyFree, K1, K2]
// (cannot infer K1 and K2)
```

The two ways to select keys:

| Selection is… | API | Duplicate key |
|---|---|---|
| written in the source | key chain | compile error |
| computed at run time (a data grid's sort state) | slice of `<Query><Param>Key` constants | `runtime.ErrOrderKey` before any SQL is sent |

A chain's type changes with every key, so it cannot be built in a
loop; run-time selections keep using the slice.

## 3. Owner decisions (2026-12-28)

- **D1 — a typed chain for static selections.** Key exclusivity is
  expressed in the chain's type.
- **D2 — the slice API stays.** The params field keeps its type
  (`[]<Query><Param>Key`), the `…Asc`/`…Desc` constants stay, and
  `runtime.OrderSeq` keeps validating every selection. The chain is an
  addition; existing callers compile unchanged.
- **D3 — functions, not methods.** The chain is extended by
  package-level functions, so that the block limit stays 64 keys
  (`runtime.MaxOrderKeys`) at a compile cost linear in the key count.
  §4.3 gives the reason.

## 4. Mechanism

### 4.1 Generated declarations

For `@order-by(sort)` with keys `created_at`, `email`, `id` in query
`ListUsers`:

```go
type ListUsersSortOrder[K0, K1, K2 runtime.OrderKeyState] struct {
    _    [0]struct{ _ K0; _ K1; _ K2 }
    keys []ListUsersSortKey
}

func NewListUsersSortOrder() ListUsersSortOrder[
    runtime.OrderKeyFree, runtime.OrderKeyFree, runtime.OrderKeyFree]

func (o ListUsersSortOrder[K0, K1, K2]) Keys() []ListUsersSortKey

func ListUsersSortByCreatedAt[K1, K2 runtime.OrderKeyState](
    o ListUsersSortOrder[runtime.OrderKeyFree, K1, K2], d runtime.OrderDirection,
) ListUsersSortOrder[runtime.OrderKeyUsed, K1, K2]

func ListUsersSortByEmail[K0, K2 runtime.OrderKeyState](
    o ListUsersSortOrder[K0, runtime.OrderKeyFree, K2], d runtime.OrderDirection,
) ListUsersSortOrder[K0, runtime.OrderKeyUsed, K2]

func ListUsersSortByID[K0, K1 runtime.OrderKeyState](
    o ListUsersSortOrder[K0, K1, runtime.OrderKeyFree], d runtime.OrderDirection,
) ListUsersSortOrder[K0, K1, runtime.OrderKeyUsed]
```

In the public `runtime` package:

```go
type OrderDirection bool

const (
    Asc  OrderDirection = false
    Desc OrderDirection = true
)

type (
    OrderKeyFree struct{}
    OrderKeyUsed struct{}
)

type OrderKeyState interface {
    OrderKeyFree | OrderKeyUsed
}
```

### 4.2 How the type carries the selection

The chain type has one type parameter per key, in declaration order.
Each is `OrderKeyFree` until the key is selected and `OrderKeyUsed`
afterwards.

```
NewListUsersSortOrder()            Order[Free, Free, Free]
ListUsersSortByEmail(…, Asc)       Order[Free, Used, Free]
ListUsersSortByCreatedAt(…, Desc)  Order[Used, Used, Free]
ListUsersSortByCreatedAt(…, …)     no match: position 0 must be Free
```

A key's function accepts only a chain whose position for that key is
`OrderKeyFree`, is generic over every other position, and returns the
chain with its own position set to `OrderKeyUsed`. The chain's fields
are unexported, so the functions are the only way to extend a
selection.

The states carry no data, but they must be part of the chain's
underlying type: Go converts between struct types whose underlying
types are identical, so a chain made of `keys` alone could be
converted to the all-free instantiation and given a used key again.
The zero-size first field mentions every type parameter, which makes
each state a distinct underlying type and the conversion a compile
error. It is the first field because a trailing zero-size field makes
the compiler pad the struct.

Every function appends the key's `…Asc` or `…Desc` constant to a copy
of the sequence, and `Keys()` returns a copy. A chain value is
therefore immutable: two chains continued from a shared prefix do not
affect each other, and writing to a returned slice does not reach the
chain.

### 4.3 Why functions

The Go compiler instantiates every method of a type it instantiates. A
key *method* returns another instantiation of the chain type, whose
methods return further ones; building a package with an n-key block
would instantiate all 2ⁿ states, whether or not any caller uses the
chain. A function is instantiated only where it is called, so the cost
follows the calls a program actually makes. `Keys` is the only method
the chain type has, and it names no other instantiation.

### 4.4 What stays unchanged

`Keys()` returns exactly the slice a caller could have written by
hand, and the query method and its `Explain` sibling consume it
through the same `runtime.OrderSeq` call. Shape keys, fragment tables,
composed SQL, the cache fingerprint, and the verified renderings do
not change. A package without an `@order-by` block generates the same
bytes as before. The chain is declared for every block; there is no
config knob.

The chain adds no way to reach a shape: every selection it can
produce is one the slice API already accepts, so the list-clause
soundness argument of the spec is untouched.

The guarantee covers a selection built by the chain's functions. A
slice returned by `Keys()` is an ordinary slice; appending to it can
add a duplicate, which `runtime.OrderSeq` refuses.

### 4.5 Names

| Declaration | Name |
|---|---|
| chain type | `<Query><Param>Order` |
| constructor | `New<Query><Param>Order` |
| key function | `<Query><Param>By<Key>` |

All of them are claimed package-wide; a collision with another
generated type or function is SQLETCH310. A key function shares its
prefix with the block's constants, so the two can meet (`@key(by_x)`
declares the constant `…ByXAsc`, `@key(x_asc)` the function
`…ByXAsc`): a name that is both a `@choose`/`@order-by` constant and
a generated type or function is SQLETCH310. Two keys of one block
that map to the same Go name are SQLETCH310 at the second `@key`.

### 4.6 Language level

The emitted code uses type parameters and a union constraint, which
need Go 1.18. The `runtime` package already requires a newer
toolchain of every consumer, so no minimum-language-level decision
beyond the existing one is involved.

## 5. Tests

- **Codegen** (`internal/codegen/order_chain_test.go`): the
  declarations of §4.1 for one key and several keys; `Keys` as the
  chain type's only method; nothing emitted for a package without a
  block; SQLETCH310 for each collision of §4.5.
- **Must not compile**: a generated package plus callers that select a
  key twice (same direction, opposite direction, with another key in
  between, as the last key, nested in one expression, in a one-key
  block) or convert a chain back to the all-free state are built with
  the Go toolchain, and the test asserts one error at the offending
  expression. A caller that selects each key once builds.
- **Equivalence**: for every permutation of every subset of three keys
  and every direction assignment (79 selections), the chain's
  `Keys()` equals the slice written from the constants, and
  `runtime.OrderSeq` accepts it. The same program checks that an empty
  chain yields nil, that chains from one prefix are independent, and
  that a 64-key block builds and runs within a deadline.
- **Runtime**: `TestOrderChainAppend`.
- **E2E**: the generated-module runs of the devdb suite (PostgreSQL,
  SQLite) issue an `@order-by` query through a chain and compare the
  row order with the slice form.

## 6. Documentation

`docs/spec.md` (`@order-by`), `docs/manual/02-template-language.md`
§7, `docs/manual/07-runtime-and-generated-code.md`,
`docs/manual/08-diagnostics.md` (SQLETCH310), and
`skills/sqletch/SKILL.md` describe both ways to select keys.
