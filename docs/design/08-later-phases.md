# sqletch Design — 08: Later Phases (v0.2 – v0.4, implementation deltas)

Outline-level design for post-v0.1 work: what each feature touches per
component, plus the decisions already fixed by the spec so
future implementers don't re-litigate them. Each item gets a full
design doc (this series' numbering continues) before its milestone
starts; this file records the deltas and the landmines.

## v0.2 — the second half of everyday dynamic SQL

### UPDATE SET slot (`@if-present` on SET items)

- scanner (01): `Set` context accepts `@if-present`; separator lifting
  gains `SepComma` (body must start with `,` unless first item).
- rules (03): R6 anchor check — at least one unconditional SET item;
  minimal-shape validity is *structural* (spec: `SQLETCH113` sibling,
  new code `SQLETCH118`).
- render/runtime (02/06): comma joining for SET lists. Item wrapping:
  **no parentheses** around SET items (unlike conjuncts — a SET item
  `col = expr` is not parenthesizable); node-completeness probe:
  `UPDATE sqletch_probe_t SET <item>` must parse with exactly one
  target.
- nullability (05): untouched (RETURNING is skeleton, R2).

### INSERT column/value pairs (R7)

- scanner: `InsertColumns`/`InsertValues` contexts; pairing by
  *position within guard group* collected lexically.
- rules: R7 full algorithm — for guard set G, the guarded column items
  and guarded value items must be equinumerous and positionally
  aligned (compare ordinal-within-clause); multi-row `VALUES` requires
  the pairing in every row. Diagnostic `SQLETCH119`.
- oracle/codegen: nothing structural — but emit the spec'd warning
  when an optional column is `NOT NULL` without default
  (`SQLETCH212`, warning severity; catalog has `HasDefault`).

### `@choose` in projection and GROUP BY

- scanner: `Projection`/`GroupBy` contexts accept `@choose`; the
  projection form is expression-level (`@choose … @end AS alias`) —
  the **alias stays in the skeleton** (R8). A case whose column name or
  type differs, as without the alias, is `SQLETCH210`.
- rules: R8 — a case body is exactly one expression, so it cannot
  define a name (`SQLETCH102`).
- oracle (04): cross-rendering agreement per case already exists;
  **nullability union** lands in 05: run `Analyze` per case rendering,
  OR the results per column (the spec's nullable-most rule).
- Landmine (from review): type agreement is by OID; two cases with
  same OID but different nullability is exactly why the union exists.

### Strict static expansion + `explain --enumerate` + `fmt`

- expansion: `shape.Enumerate` × `ast.Render` → `.sql` files +
  dispatch table instead of compose; config
  `static_expansion.queries` names the queries, `max_shapes` is the
  shape-count ceiling (`SQLETCH302` if exceeded). Excluded
  automatically for future tree/arity constructs.
- `fmt`: scanner round-trip (01 §9 invariant makes this cheap) +
  canonical layout + `WHERE TRUE` anchor insertion. fmt must be
  fixpoint (fmt∘fmt = fmt; golden-tested).

## v0.3 — expressiveness within the model

### `@when(param op literal)`

- template model: `GuardAtom{Param, Op, Value}` — the v0.1 struct
  already reserves the fields; shape bits allocated per *atom*.
- rules: R3 atom equality is already atom-based (03 §2). New checks:
  all `@when` fragments included in maximal rendering (existing path),
  so mutually exclusive joins need distinct aliases: the database
  rejects a shared one (`SQLETCH202`).
- codegen: guard evaluation compiles to `arg.Mode == "a"` etc.; typed
  from the literal; if the param also binds, the field takes the SQL
  type's Go type and 04 §5's `@when` literal check requires the literal
  to agree with it on every dialect (`SQLETCH211` reused).

### `@filter-tree`

Post-v1.0 delta: the WHERE-only slot restriction is lifted — the
construct occupies a WHERE **or HAVING** conjunct slot
(`FilterTree.Slot`), with the conjunct-anchor discipline enforced on
both sides (scan-time: directly after an unconditional `AND`, conjunct
ended after `@end`; R1: the empty rendering's `TRUE` maps to exactly
one top-level conjunct of its clause via
`TopConjunctLocs`/`HavingConjunctLocs`). The empty tree form is a
verified rendering (`ast.RenderTreeEmpty`), conformance-pinned to the
runtime's zero-value/`Unscoped` composition. One block per query remains.

- runtime: `Tree` value type (And/Or/Leaf), canonical encoding
  (preorder, ordinals + arity) as cache key — full-encoding compare on
  LRU hit; caps (nodes/depth) checked before composition
  (`ErrTreeTooLarge`).
  The cap check (`Tree.checkCaps`) must run before **anything** walks
  the tree, including the encoder that builds the cache key: the tree
  is caller-built from request data, and every other traversal recurses
  without a depth bound of its own, so an unchecked deep tree is a
  fatal stack overflow rather than an error. `checkCaps` is the one
  traversal that is safe on an arbitrary tree — its counters trip
  within `MaxNodes` nodes and `MaxDepth` frames. `Tree.Encode` cannot
  self-defend: it does not receive the caps, and a built-in bound would
  collapse the encoding of legitimate trees wherever `filter_tree_caps`
  was raised, which is a cache-key collision.
  It also bounds total predicate arguments at `MaxTreeArgs` (32767),
  independently of the configured caps, because tree bind indices are
  int16 and the composer accumulates one per argument. This is checked
  on the value rather than on `filter_tree_caps.max_nodes`: predicates
  may take no parameters at all, so no node count implies an argument
  count, and a config bound would reject working setups.
- required mode: `@filter-tree!(param)` — zero-value tree returns
  `ErrFilterRequired` before composition; codegen emits an explicit
  `<Query>Unscoped()` constructor (renders `TRUE`) as the sole opt-out
  path. Scanner: the `!` is part of the construct token
  (`@filter-tree!(`). Motivation and the repository/use-case layering
  pattern are documented in the spec's Use Case 5; the
  example project gains a multi-tenant repository sample.
- compose: every predicate and subtree parenthesized (P2); placeholder
  numbering per *occurrence* — `Frag.ParamSpans` machinery already
  supports repeated emission, and `Bind.FromTree` marks a slot whose
  value comes from the tree (a leaf carries its own bound values via
  the typed constructors, `TreeArgs`).
- rules: predicates have empty guard sets (03 §2 path); probe each
  predicate body as an expression (02 machinery).
- oracle: maximal rendering conjoins all predicates (existing).
- codegen: one tree type per query (`<Query><Param>`, a struct that
  wraps `runtime.Tree`), per-predicate typed constructors that return
  it, and generic `gen.And/Or` over one query's type. A leaf holds a
  predicate INDEX, so the type is what keeps a leaf of another query
  from composing as another predicate here. The struct's first field
  is a zero-length array of pointers to the type itself: it gives each
  query's type its own underlying type, so two of them do not convert
  into each other. Every package-level name a query generates
  goes through one registry: the tree type, the predicate
  constructors, `<Query>Unscoped`, the params and row structs, the
  `@choose` / `@order-by` types and their constants, and the query's
  fragment or shape table (`<query>Frags` / `<query>Shapes`). A
  constructor argument that would hide a name its body uses (the tree
  type of an unexported query, an imported package, a Go keyword or
  predeclared identifier) gets the suffix `Arg`, like a required
  argument of the query method. A name claimed
  twice is `SQLETCH310`, within one query or across two, whichever
  is declared first.

### `@order-by`

- Verified renderings: maximal (all keys, declaration order) **plus
  the `@default` body** (spec fix from review — it is a rendering,
  not a structural freebie).
- rules: reject under `DISTINCT ON` (`SQLETCH122`); require
  `@default` when skeleton has `FETCH FIRST … WITH TIES`
  (`SQLETCH123`) — both detectable from the tree facade
  (`HasDistinctOn`, add `HasFetchWithTies`).
- rules: a `@key` body must be one sort key both as written and with
  ` DESC` appended (`SQLETCH102`). The verified renderings hold the
  ascending form only, and the descending form is the body plus
  ` DESC`, so a body with its own direction or NULLS placement is
  refused by the second probe.
- runtime: key-sequence composition (the one sanctioned reordering,
  P2); shape key gains the key sequence.

### HAVING slot, `explain --analyze`

Mechanical extensions of existing paths (conjunct machinery; the
`--exhaustive` harness with output capture).

## v0.4 — dialect breadth and adoption

### Tier 2 drivers (MySQL, SQLite)

- New lexer profiles (01): MySQL backtick idents, `@var`/`@@sysvar`
  passthrough, `#` comments; SQLite `[ident]`/backtick.
- Frontends: TiDB parser (MySQL), SQLite grammar via
  rqlite/sql (Go, byte offsets).
- Oracles: `COM_STMT_PREPARE` metadata (MySQL; params from
  annotations — new annotation parser in scanner, `-- @param name:
  type` directives feed `TypeRef` directly); `sqlite3_prepare` +
  decltype.
- The conformance tests (`internal/codegen`) are the gate, for both
  placeholder styles, with the devdb suites per dialect.

### `@in`

- Postgres: rewrite to `= ANY($n)`, single shape (no runtime delta).
- Expanding dialects: arity in shape key; placeholder-run synthesis is
  a new P2-vocabulary connective (`IN (?, ?, …)`); empty list →
  a subquery without rows (`dialect.InEmptySQL`). Compose-conformance
  test extended over arities.
  Arity is bounded by `MaxInArity` (32767, `ErrShapeKeyLimit`) because
  `Bind.Elem` — the 1-based element index of the bind plan — is an
  int16. The bound is enforced during composition, not by the scanner:
  the arity is caller data, not a property of the template. Widening
  `Bind` was considered and rejected: engines cap placeholders below
  this anyway (SQLite's default `SQLITE_MAX_VARIABLE_NUMBER` is 32766),
  so the extra word per bind would buy an arity no engine accepts.

### Embedded PostgreSQL oracle backend

- New `Oracle` implementation (04 §1 seam): wazero-hosted WASM build
  of PostgreSQL (PGlite-class), or auto-fetched native binaries as
  fallback. `server_version` pins the embedded build. devdb selection
  becomes `database.backend: server | embedded`.
- Explicit spike before committing: WASM PG maturity, extension
  availability, cold-start time budget (< 2s target). **Spike done
  (2026-08): see doc 09.** Feasible — the unmodified pgx oracle runs
  against libpglite's WASI PG 16.6 under wazero within budget — but
  shipping waits for upstream (libpglite official bindings; today's
  build aborts the instance on every PG error). Harness:
  `spike/wasm-oracle/`.

### Editor support (LSP)

- The `--json` diagnostics (07) are the wire format; the LSP
  server wraps `check` incrementally (per-file scan is already
  independent; oracle hits cache). tree-sitter grammar for the
  template constructs layered over SQL highlighting.
- Full design: doc 10 (`sqletch lsp`, `internal/lsp` +
  `cli.OfflineChecker`). Grammars: doc 11 (`editors/` — TextMate
  injection + VS Code extension, tree-sitter with SQL injection; both
  with executable tests in the `grammars` CI job). **Shipped.**

## Beyond 1.0 (recorded, unscheduled)

- Native-inference oracle backend, differential-tested against the
  accumulated `(schema fp, rendered SQL, Desc)` corpus that every
  cache entry and conformance run produces — the corpus format (04 §3)
  is already exactly the required test-case triple; nothing extra to
  collect. First candidate: MySQL (no embeddable real engine).
  Expanded into a design draft: doc 15
  (`15-native-inference-oracle.md`) — fail-closed inference subset,
  the differential gate, and the open decisions that need spec
  answers before implementation.
- Policy weaving/enforcement (tenant scoping): config-declared
  predicate expanded into matching queries **after P1 scan, before
  rendering** (pure pre-verification expansion — every downstream
  phase sees ordinary fragments); enforcement lint = a
  `CheckResolved` pass proving a scoping conjunct exists in every
  shape touching designated tables, with per-query opt-out
  annotations. `explain` reports per-query policy coverage.
  Expanded into a design: doc 14 (`14-policy-weaving.md`) — benefit
  case, weaving algorithm, and the open decisions. **Decisions D1–D6
  settled 2026-08-02; specified in spec §"Cross-Query Policies";
  implementation phased per doc 14 §10.**
