# sqletch Design — 02: Renderings, Frontend, Source Maps, R1 (Phase P2)

Deliverable: `internal/ast` + the frontend half of each
`internal/dialect/<dialect>` — build the verified renderings, parse
them with the dialect's parser (pg_query on PostgreSQL), tie fragments
to AST nodes via source maps, and enforce R1 (slot legality + node
completeness). Still no database.

Prerequisites: P1 (`QueryTemplate`).

## 1. Renderings

```go
// internal/ast
type Rendering struct {
    Kind      RenderKind  // Maximal | Case | OrderDefault | InEmpty |
                          // TreeEmpty | Interaction
    Shape     string      // name within the query (21 §3)
    SQL       string      // placeholders already written
    ParamsSeq []string    // template param name per placeholder
    Frags     []FragRange // where each construct landed in SQL
    Map       SourceMap
    // … block indexes, About
}
```

`Renderings(profile, q)` builds the verified set, and `RenderShape` any
single shape. Both walk `q.Items` in order and emit:

- Skeleton chunks: verbatim.
- `@if-present` and `@when` (all active, except in an interaction
  below — maximal inclusion):
  - `SlotWhereConjunct`: `AND (` + body + `)` — the composer-owned
    separator and **mandatory parentheses** (spec P2). The same
    wrapping is used at runtime; the shared conformance test (see 00)
    pins this.
  - `SlotSetItem`, `SlotInsertColumn`, `SlotInsertValue`: `, ` + body.
  - `SlotJoinItem`: body verbatim (no separator, no parens).
- `@choose`: the selected case's body (maximal = case 0; `@default`
  counts as the last selectable case). Non-selected cases contribute
  nothing.
- `@order-by`: `ORDER BY ` and the keys joined by `, ` (maximal = every
  key), or the `@default` body.
- `@in`: `= ANY($n)` on PostgreSQL; `IN (?)` or the dialect's empty form
  on MySQL and SQLite.
- `@filter-tree`: every predicate in parentheses, joined by ` AND `, the
  whole in parentheses; or `TRUE` for the empty tree.
- A single `\n` in front of an optional fragment, a `@choose` and an
  `@order-by` (P2: line-comment safety).
- `:name` → `$n` on PostgreSQL, numbered in first-occurrence order
  *within this rendering* (`ParamsSeq[n-1]` records the name), and `?`
  per occurrence on MySQL and SQLite (one `ParamsSeq` entry each).
  The rewrite happens
  token-wise using the lexer profile (never regex), so params inside
  strings/comments are untouched. Each `@predicate` of a `@filter-tree`
  numbers its parameters anew, also those that an earlier predicate has:
  the runtime binds them as separate arguments of separate leaves, and
  PostgreSQL types each placeholder by itself. `SQLETCH211` then reports
  two predicates that give one parameter two types.

The set of renderings: 1 maximal + (cases−1) per `@choose`
block (each non-first case substituted into the otherwise-maximal
query; `@default` is one of the cases, spec: verified like any case) +
one `@order-by` `@default` substitution per block, one arity-0 form per
`@in` (expanding dialects, `RenderInEmpty`), and one empty form per `@filter-tree`
(`RenderTreeEmpty`: the tree slot emits the literal `TRUE`, exactly
what the runtime composes for a zero/`Unscoped` tree — verified so the
fallback is never unchecked, and the R1 conjunct-membership test runs
on it).

The set ends with the **interactions** (`RenderInteraction`,
`internal/ast/interact.go`): shapes that no single substitution stands
for.

- *Pairs of alternatives.* One non-first case or `@order-by` `@default`
  from each of two blocks, with every fragment active. `GROUP BY` and
  `DISTINCT` restrict what the projection and `ORDER BY` may contain.
  As in the maximal query, `@when` conditions may contradict each other
  here.
- *Shared parameters* (numbered placeholders only, i.e. PostgreSQL,
  which infers a parameter's type from its first deciding occurrence).
  For a parameter bound by parts that are not always present together —
  the skeleton, a guard set, a case, a sort key — each part gets a shape
  that contains it and as few of the others as possible. A block whose
  every case binds the parameter contributes each of its cases. These
  are shapes a call can reach: a `@when` parameter always has a value, so
  with `f = true` and `f = false` one of the two fragments is present
  (`whenParams`). Judging an impossible shape would reject working
  templates.

A query without a shared parameter and with at most one block has no
interactions. Selections are compared before rendering, so a shape is
never rendered twice.

Renderings are deterministic; the `SQL` of each rendering is part of
the key of its oracle cache entry (04).

## 2. Source map

```go
type SourceMap struct{ segs []Seg } // sorted by rendered offset
type Seg struct {
    ROff, RLen int  // rendered range
    TOff       int  // template byte offset (same file)
    Synth      bool // composer-synthesized text (AND, parens, \n, $n)
}
func (m SourceMap) ToTemplate(rOff int) (tOff int, synth bool)
```

Built during rendering: every verbatim copy appends a 1:1 segment;
every synthesized token appends a `Synth` segment pointing at the
nearest enclosing construct's span (so an error inside synthesized
parens still lands on the fragment). Placeholder rewrites map `$n`
back to the `:name` token span.

All downstream position translation (parse errors, oracle errors,
rule diagnostics) goes through `ToTemplate` — there is exactly one
implementation of position math in the codebase.

## 3. Frontend interface and pg_query integration

```go
// internal/dialect
type Frontend interface {
    Parse(sql string) (Tree, error)      // error carries byte offset
    // Probe helpers for node-completeness (see §4):
    ProbeExpr(expr string) error         // parses as ONE a_expr?
    ProbeJoinItem(item string) error     // parses as ONE join item?
    ProbeOrderBy(clause string) error    // parses as ORDER BY clause?
    ProbeOrderByKey(expr string) error   // parses as ONE sort key?
    ProbeGroupBy(clause string) error    // parses as GROUP BY clause?
    ProbeSetItem(item string) error      // parses as ONE assignment?
    ProbeInsertValue(expr string) error  // parses as ONE VALUES item?
}
```

`dialect/postgres` implements `Parse` with `pg_query.Parse` (protobuf
tree). `Tree` is a thin dialect-neutral facade over what P3 needs —
not a full AST abstraction:

```go
type Tree interface {
    StmtCount() int
    Kind() StmtKind            // SELECT/INSERT/UPDATE/DELETE, or other
                               // (rejected)
    Relations() []RelRef       // FROM items: alias, table name, join
                               // type, location, nullable-side flag
    ColumnRefs() []ColRef      // every ColumnRef: fields, location
    TargetItems() []TargetItem // projection: name/star/location
    TopConjunctLocs() []int    // WHERE conjunct locations
    HavingConjunctLocs() []int
    OrderByLocs() []int        // statement-level ORDER BY item locations
    HasDistinctOn() bool
    HasLockingClause() bool    // FOR UPDATE/SHARE (planner-check, P3)
    SetOpBranches() []Tree
    // … what nullability, policies and lints read
}
```

Deliberately narrow: it holds only what a check reads; extending it is
a compile-visible act, keeping the "nothing outside dialect/postgres
imports pg_query" rule honest.

Each driver calls its parser in one function. The parsers, and the code
that walks their trees, recurse per nested node, and a stack overflow ends
the process: neither libpg_query's C stack nor a Go stack can be recovered,
so the language server would die with the text still in the editor. Each
dialect therefore bounds the depth in front of that call, and SQL beyond the
bound is an ordinary parse error (`SQLETCH100`):

| Dialect | Bound | Why it holds |
| --- | --- | --- |
| PostgreSQL | 10,000 tokens that no comma separates, those of nested brackets included (`postgres.checkParseDepth`) | A node needs a token of its own, and every comma stands between siblings. A set operation nests across commas, so each one counts as well. libpg_query overflows an 8 MB stack from about 20,000 nested operators on. |
| MySQL | The parser's own, about 10,000 levels | The TiDB parser refuses deeper brackets and trees with an error. |
| SQLite | 500,000 bytes per statement text (`sqlite.maxSQLBytes`) | A level needs at least one byte. rqlite/sql limits brackets, but not chains (`a AND b AND …`, `FROM a, b, …`); the walks over its tree overflow from about 800,000 comma joins (1.6 MB) on. |

On PostgreSQL a run of operator characters counts its length, since it can
be many operators (`+++1`). Lists of values of any length stay legal on
PostgreSQL and MySQL, and up to the byte limit on SQLite.

pg_query gives start locations only. We do **not** compute node end
offsets; every check that would need extents is instead formulated as
a probe (§4) or a location-membership test ("is this location inside
fragment F's rendered range" — start locations suffice for that).

## 4. R1: slot legality and node completeness

Implemented in `internal/rules` (file `r1.go`) but executed in this
phase's pipeline position.

**Slot legality.** For every fragment, cross-check the scanner's
clause context against the parsed maximal tree:

- `SlotWhereConjunct`: fragment's rendered range must fall inside the
  statement's WHERE (verified via the wrapping parens' location being
  a direct BoolExpr(AND) argument of the WHERE qual — location
  membership on the top-level qual's arg list).
  `SlotHavingConjunct` runs the same membership over the HAVING
  clause's conjuncts (`Tree.HavingConjunctLocs`).
  Inside a statement-level set operation (spec R1, "set-operation
  operands", 2026-09-29) both memberships run over the union of every
  operand core's own conjunct locations (`Tree.SetOpBranches()`
  sub-facades, `rules.conjunctSlotLocs`) instead of the statement's:
  PostgreSQL reports no statement-level WHERE for a set operation and
  SQLite reports the FIRST core's, so the statement's list is never
  mixed in. A fragment lies in exactly one core, so the union counts
  it against its own core. Parenthesized operands never get here — the
  scanner rejects constructs inside parentheses (SQLETCH006). Optional
  join items and `@filter-tree` are refused outright in a set-operation
  statement (`setOpUnsupported`, SQLETCH102) on every dialect: before
  this, SQLite's whole-statement `Relations()`/WHERE (the first core's)
  accepted them in the first operand only, while PostgreSQL rejected
  them everywhere.
  The membership test compares where a conjunct STARTS, which on the
  TiDB and rqlite frontends cannot see text that extends the
  fragment's last operand after its end marker. That side is closed
  lexically by the scanner's tail check (01 §5, `SQLETCH008`), for
  every guarded slot kind.
- `@filter-tree`: membership runs on the **empty rendering**
  (`RenderTreeEmpty`), not the maximal — the maximal conjunction
  AND-flattens through its parentheses into several top-level
  conjuncts, but the empty form is the single constant `TRUE`, which
  must map to exactly one top-level conjunct of its slot's clause
  (`SQLETCH102`; catches precedence splicing the scanner's lexical
  anchor checks cannot see).
- `SlotJoinItem`: the fragment range must coincide with exactly one
  `RelRef` of join type INNER or LEFT (`SQLETCH101` for RIGHT/FULL —
  R2's join-type restriction is enforced here where join type is
  visible).
- `SlotOrderBy` (`@choose`, `@order-by`): each case rendering's ORDER BY item
  locations must all lie within the case body's rendered range, and
  the maximal tree without the clause parses when `@default` is empty
  (that rendering exists iff an empty default is declared: render it
  and parse — this *is* the omission-validity check).

**Node completeness** (fragment = one complete AST node) by probing:

- WHERE or HAVING conjunct: `ProbeExpr(body)` parses
  `SELECT 1 WHERE (<body>)`. It must parse AND the parenthesized qual
  must be the entire WHERE qual (single node).
  Combined with mandatory parens at composition, a
  probe-passing body is one node in every context. Failure:
  `SQLETCH102` ("fragment must be a single predicate; got trailing
  tokens / multiple clauses").
- Join item: `ProbeJoinItem` parses `SELECT 1 FROM sqletch_probe_t
  <item>` and requires exactly 2 relations, the first of them still the
  plain probe table (no alias, no schema, no function call), and no
  WHERE. `SQLETCH102`. On MySQL the item also needs its own `ON` or
  `USING`: the grammar takes an inner join without one and gives it the
  second of two `ON`s that follow the next join (`JOIN z JOIN b ON …
  ON …`), which the shape without `z` has no join for.
- `@choose` ORDER BY case: `ProbeOrderBy` parses
  `SELECT 1 <case-body>` requiring the body to contribute only an
  ORDER BY clause. `SQLETCH102`. A GROUP BY case, an `@order-by` key, a
  `SET` item and a `VALUES` item have probes of their own; a projection
  case and a `@predicate` use `ProbeExpr`.

Probes use placeholder-rewritten bodies (params → `$n`) so `:name`
never reaches pg_query. Probe parse errors are mapped through the
fragment's source map.

**Parse of every rendering.** All renderings must parse
(`SQLETCH100`, position mapped). A rendering that parses as a utility
statement or as >1 statement: `SQLETCH103`.

## 5. Failure-mode notes (implementation gotchas)

- pg_query locations are byte offsets into the *rendered* SQL — always
  translate before showing users; tests must include a multibyte
  (UTF-8) template to pin this.
- `WHERE TRUE AND (frag)` : pg_query flattens nested ANDs into one
  BoolExpr args list — the membership test must handle both the
  flattened and nested forms (normalize by walking BoolExpr(AND)
  recursively into a conjunct list).
- Renderings with zero placeholders still need `ParamsSeq` non-nil
  (empty) for cache-key stability.

## 6. Testing & acceptance criteria

- Rendering tests (`internal/ast/render_test.go`) compare the SQL text
  byte for byte.
- Source-map tests: for a corpus of (rendered offset → expected
  template offset) probes, including offsets inside synthesized text.
- R1 tests: every Rejected Example lands its documented code; a
  crafted `AND a = 1 OR b = 2` conjunct triggers `SQLETCH102`
  (node-completeness); RIGHT JOIN fragment triggers `SQLETCH101`.
- Multibyte template test (Japanese comments in SQL) for position math.
- Acceptance: Use Case 1 produces 4 byte-stable renderings; all parse;
  R1 passes.
