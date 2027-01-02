# CLAUDE.md

sqletch is a compiler for a restricted conditional-SQL template
language: templates compile to typed Go where every reachable query
shape is statically verified and runtime work is deterministic
composition of pre-verified constant fragments.

## Document authority

1. **`docs/spec.md` is the specification** — the structural
   rules R1–R9, runtime premises P1/P2, the soundness argument, and
   the design boundary (including the **Threat model / trust boundary**
   subsection: self-authored config/template DoS is a known
   limitation, not a vulnerability; soundness and outward
   trust-boundary crossings stay in scope). It survived multiple
   adversarial review cycles; do not weaken a rule to make an
   implementation easier.
2. **`docs/design/00–08` is the implementation design**, phased P1–P7
   (all implemented for v0.1) plus later-phase deltas.
3. On any contradiction or gap between spec, design, and code:
   **ask the user before deviating.** Minor mechanical choices may be
   made directly but must be reflected back into the design docs.

## Commands

```console
go test ./...                              # unit suites (no DB)
go test -tags devdb ./internal/e2e/        # real-DB E2E (needs Docker or SQLETCH_TEST_DSN)
golangci-lint run --build-tags devdb ./... # must be 0 issues before "done"
tools/maporder/run.sh                      # map-order check, must report nothing
goimports -w .                             # run after every change
go run ./cmd/sqletch generate --config examples/postgres/sqletch.yaml
go test ./internal/template -run '^$' -fuzz=FuzzScan -fuzztime=15s
go test ./internal/template -run '^$' -fuzz=FuzzFormat -fuzztime=15s
go test ./internal/codegen  -run '^$' -fuzz=FuzzComposeConformance -fuzztime=15s
go test ./internal/dialect/postgres -run '^$' -fuzz=FuzzProvenanceFlags -fuzztime=15s
go test ./internal/dialect/postgres -run '^$' -fuzz=FuzzLexerVsPgScan -fuzztime=15s
go test ./internal/dialect/mysql -run '^$' -fuzz=FuzzNativeDescribe -fuzztime=15s
go test ./internal/pathpat -run '^$' -fuzz=FuzzPattern -fuzztime=15s
go test ./internal/policy -run '^$' -fuzz=FuzzPolicyRelationCoverage -fuzztime=15s
go test ./internal/cli -run '^$' -fuzz=FuzzPolicyWeaveNoLeak_SQLite -fuzztime=15s
go test ./internal/cli -run '^$' -fuzz=FuzzPolicyWeaveTreeBinds_SQLite -fuzztime=15s
go test ./internal/cli -run '^$' -fuzz=FuzzPolicySetOrder_SQLite -fuzztime=15s
go test ./internal/cli -run '^$' -fuzz=FuzzWarmCold_SQLite -fuzztime=60s
go test ./internal/cli -run '^$' -fuzz=FuzzNullabilitySound_SQLite -fuzztime=15s
go test -tags devdb ./internal/cli -run '^$' -fuzz=FuzzPolicyWeaveNoLeak_Postgres -fuzztime=60s -parallel=4
go test -tags devdb ./internal/cli -run '^$' -fuzz=FuzzPolicyWeaveNoLeak_MySQL -fuzztime=60s -parallel=4
go test -tags devdb ./internal/cli -run '^$' -fuzz=FuzzNullabilitySound_Postgres -fuzztime=60s -parallel=4 -fuzzminimizetime=1x
go test -tags devdb ./internal/cli -run '^$' -fuzz=FuzzNullabilitySound_MySQL -fuzztime=60s -parallel=4 -fuzzminimizetime=1x
go test -tags devdb ./internal/cli -run '^$' -fuzz=FuzzShapesSound_Postgres -fuzztime=60s -parallel=4 -fuzzminimizetime=1x
```

`tools/placement-smt/run.sh` (nightly in `smt-nightly.yml`, needs
Python + Z3, never part of `go test`) asks an SMT solver whether the
weaver's conjunct placement leaks or over-restricts for every join tree
of up to four relations (testing.md §7.4). It judges the REAL weaver's
placements (`TestSMTPlacement_Dump`), PostgreSQL and SQLite only; do
not add a dialect before the model's join grammar is replayed against
its engine, and never feed the solver a restatement of the weaver's
rules.

Twelve of the thirteen plain fuzz targets run in CI for 30s per PR
(smoke, empty corpus; `FuzzWarmCold_SQLite` is nightly only, one input
being about ten `generate` runs). `.github/workflows/fuzz-nightly.yml` is the depth half: all
eighteen targets (server dialects included) for 10m each, nightly and on
demand, with each target's corpus committed to the orphan branch
`fuzz-corpus` (one directory per target, Go fuzz-cache format; restored
via `-test.fuzzcachedir`), so coverage compounds and never expires. Only
the workflow's single `commit-corpus` job writes that branch, and only
for runs of main. The policy-weave leak
targets judge the woven SQL by executing it (a tenant-2 marker in a
tid=1 result is a leak), never by re-reading it with the weaver's own
scanners; the Postgres/MySQL variants need Docker or
SQLETCH_TEST_DSN / SQLETCH_TEST_MYSQL_DSN. On PostgreSQL the harness
also compares every woven statement with the unwoven one under
row-level security (`rlsDiff`): the engine supplies the expected result. A crasher is written to the
package's `testdata/fuzz/<target>/`; commit it — that file *is* the
regression test.

## Go toolchain policy (v0.5)

- The module requires go1.27.3+ (`go 1.27.3` directive, the minimum
  the TiDB parser module declares; no `toolchain` line — GOTOOLCHAIN=auto makes the requirement
  transparent for most consumers).
  A `go 1.26` directive + 1.27 `toolchain` split (keeping consumers
  on 1.26) was considered and rejected 2026-08, during the rc period:
  it would need a build-tagged v1 fallback for the LSP's json/v2
  decode path plus a 1.26 CI leg to test it — not worth it.
  golangci-lint must be v2.15.0 or later: it runs staticcheck and
  unused, and v2.15.0 is the first release that bundles
  honnef.co/go/tools v0.8.2, the version checked against Go 1.27
  (v0.7.0 panics on the go1.27 LINUX stdlib). Do not add a separate staticcheck install.
  All staticcheck checks are on, including `QF*` (refactoring
  suggestions). CI's setup-go reads
  `go-version-file: go.mod` again (the rc-era explicit `1.27.0-rc.3`
  pin — `go-version-file` cannot parse an rc directive — is gone).
- **JSON v1/v2 split**: byte-pinned outputs (cache JSON, `--json`
  diagnostics, LSP outbound frames) marshal with the v1 API; external
  input (LSP inbound, doc 10 §3) decodes with `encoding/json/v2` for
  its stricter defaults. Never move a pinned output to v2 marshaling
  without re-verifying byte-identity (and deciding a cache
  FormatVersion bump if it changes).
- **Generated code stays conservative.** Consumers need a 1.27
  toolchain (the module graph forces it via `runtime/`), but the
  *language level* of emitted code is governed by the user module's
  own `go` directive, which sqletch does not control — do not emit
  1.26+ syntax (`new(expr)`, generic methods, …) without a documented
  minimum-language-level decision.
- Generic methods (1.27): surveyed 2026-08, no genuine application in
  this codebase — the few package-level generic functions have no
  receiver-shaped first argument. Don't force them in.

## Working conventions (user-mandated)

The full, normative version is `docs/development/testing.md` (testing
policy: required tests per change type, mutation checks, oracle
independence, coverage obligation, fuzzing requirements, gates). The
bullets below are its summary.

- **Test-first; tests are the spec.** Every layer gets thorough tests;
  rejected inputs are asserted down to their `SQLETCHnnn` code. Never
  report a task complete with failing or missing tests.
- **Real-DB E2E is first-class** (normative: `docs/development/testing.md`
  §5 — standing suites per dialect, when E2E must be extended,
  counterexample-first for nullability). The devdb suite must stay green: the
  property test (every enumerable shape PREPAREs and EXPLAINs), the
  generated-module run (NULL-heavy seed data scanning into generated
  structs), and the CLI cold→warm offline round-trip. Extend it when
  adding features; seed data should be adversarial (NULLs, empty
  results, multibyte).
- **goimports + golangci-lint on every change.**
- **Keep the agent skill current.** `skills/sqletch/SKILL.md` is copied
  into consuming projects. When a change alters what a template author
  or a caller of generated code sees (constructs, annotations, CLI
  flags, config keys, diagnostics and their fixes, generated API,
  nullability or policy behavior that needs a rewrite), update the
  skill in the same change. Its templates, codes and chapter names are
  tested (`internal/cli/agent_skill_test.go`,
  `internal/e2e/agent_skill_devdb_test.go`).
- **Commit per completed phase/feature**, message ends with the
  Co-Authored-By trailer.

## Architecture (pipeline order)

```
internal/template   P1  scanner: constructs, spans, params (lexer via
                        dialect.LexerProfile; postgres profile in
                        internal/dialect/postgres/lexer.go)
internal/gosrc      —   templates authored in `//sqletch:query` consts
                        inside .go files (doc 13); go/parser only, and
                        it hands the scanner offset-preserving views so
                        internal/template needs no notion of Go at all
                        (cli.scanSource is the single dispatch)
internal/ast        P2  Render/RenderShape + SourceMap — the reference
                        emission (premise P2)
internal/rules      P2/3/4  CheckR1 (probe-based node completeness),
                        CheckLexical (R6, R9), CheckResolved (R3
                        resolution-based, R2 star, planner table),
                        CheckTypeAgreement/ResolveParamTypes (P1 types);
                        ColumnResolver = the R3 resolver's one export
internal/lint       —   opt-in performance lints (doc 24, SQLETCHLnnn):
                        Check (L001–L004, in cli.scanChecks) and
                        CheckTypes (L005, last in cli.resolvedChecks);
                        never imports a dialect implementation, never
                        forks resolution (uses rules.ColumnResolver)
internal/policy     —   cross-query policy weaving (doc 14, spec
                        §Cross-Query Policies): Weave runs between
                        CheckLexical (unwoven) and Renderings (woven)
                        via cli.scanChecks — the single shared scan
                        sequence for pipeline.Run AND the LSP; Enforce
                        (SQLETCH124/126) runs inside cli.resolvedChecks
internal/dialect    —   driver interfaces; postgres/ = pg_query
                        frontend + pgx Describe oracle + TypeMap
internal/cache      P4  committed fingerprint-keyed store (offline)
internal/devdb      P4  DSN or testcontainers; DISPOSABLE by contract
                        (resets public schema when applying schema)
internal/nullability P5 skeleton-only narrowing discipline
internal/encryption —   encrypted columns (doc 28): Compile (block vs
                        catalog, SQLETCH139) and Set.Check (137/138) in
                        cli.resolvedChecks; its Plan drives codegen
internal/codegen    P6  BuildFrags + Go emission
runtime/            P6  PUBLIC package: Compose mirrors ast.Render
internal/pathpat    —   query-file patterns: recursive `**` globs with
                        capture groups (doc 19); one engine both
                        enumerates and captures, so the two cannot drift
internal/config,cli P7  sqletch.yaml + generate/check/explain pipeline;
                        config.ResolveTargets = the single seam mapping
                        files -> output packages (pipeline AND LSP);
                        OfflineChecker = the LSP's analysis seam
internal/lsp        —   language server (doc 10): JSON-RPC framing,
                        LSP subset, UTF-16 positions; stdlib only,
                        checker injected via the Workspace interface
cmd/sqletch         P7  cobra wiring only
```

Only `internal/dialect/postgres` may import pg_query/pgx (plus
`internal/devdb`, tests, and generated code for pgx binding).

The import boundaries above, the ban on Go's Unicode case/space tables
(identifier comparison keys, below) and `queryGen.resolveType` as the
one type resolution are CHECKED, not conventions: depguard and forbidigo
rules in `.golangci.yml`, and `tools/maporder` (its own module, run by
`run.sh` through `go vet -vettool`) reports the loops over a map that
it cannot show harmless from the shape of their statements
(testing.md §8.1; what it does not see is in its README, "Limits"). A new "must not import / must
not call" rule goes into those checks in the same change. A harmless
map loop the analyzer cannot prove carries `//maporder:ok <reason>`;
never mark one to silence a finding you have not read. In the analyzer
itself, fix crashes, endless work and false reports; a newly found missed
form goes into its README "Limits" (owner decision 2027-01-02).

## Load-bearing invariants — do not break

- **Compose conformance**: `runtime.Compose` over `codegen.BuildFrags`
  must be byte-identical to `ast.RenderShape` for every shape, with
  identical bind order. `TestComposeConformance` pins it; any emission
  change must touch both sides.
- **A PostgreSQL cast is total only where no cast function can return
  NULL** (design 05 §3a, `postgres.totalCast`). The target must be one
  of `castScalarTypes` written as the TWO-PART name `pg_catalog.<name>`
  (`postgres.castScalarType`): the parser writes that for the SQL
  spellings (`bigint`, `int`, `boolean`, `numeric`, `varchar(3)`,
  `timestamp`, `interval` …) and an author can (`x::pg_catalog.text`).
  A one-part name (`text`, `date`, `int8`, `uuid`, `timestamptz`, a
  quoted `"bigint"`) is resolved by the session — `pg_temp`, or a schema
  `search_path` puts before `pg_catalog`, takes it — so it is never a
  known type, as target or as source; never resolve one through the
  `-- @param` table (`typesByName`). Given such a target, the cast is
  total directly over a string literal (input function plus the type's
  own listed length coercion; NOT for a user type or domain, whose
  length coercion is a user cast), or from a total argument whose type
  the syntax fixes to one of `castScalarTypes` (`postgres.knownType`:
  typed constants, NullTest/BooleanTest/EXISTS and BoolExpr over them,
  such a cast again) to the same type or over a pair of `builtinCasts`.
  A cast function can return NULL for a non-null argument:
  `'null'::jsonb::int` on PostgreSQL 18, built-in
  `'infinity'::timestamp::time`, and a user `CREATE CAST` wherever
  pg_cast has no row for the pair — between two built-in types too,
  which is also where the engine converts through I/O functions
  (`1::pg_catalog.text` is NOT total). `builtinCasts`
  (`cast_table.go`) is derived by `TestBuiltinCastTableMatchesServer`
  (devdb; `SQLETCH_UPDATE_CASTTABLE=1` rewrites it): built-in pg_cast
  rows between the listed types whose cast returned no NULL for the
  test's sample values. Never add a pair by hand, never accept a pair
  for being "between built-in types", and add a type to
  `castScalarTypes` only with samples that reach every NULL its
  built-in casts return. Never admit a column, an A_Expr (user
  operators), COALESCE, a function call (`count`/`now` included: a user
  function can take the name, and the facade has no catalog),
  json/jsonb or a user type into a chain.
  `TestCastTotality_UserCasts` and `TestCastTotality_ShadowedTypeNames`
  hold the counterexamples; `TestCastTotality_Postgres18` runs on a
  PostgreSQL 18 server (SQLETCH_TEST_PG18_DSN or a container).
- **Nullability never narrows from guarded fragments.** The analyzer
  intentionally ignores guarded joins/predicates (review
  counterexamples F1a/F1b are permanent must-stay-nullable tests).
  "Guarded INNER join implies non-null FK" is per-shape UNSOUND.
- **A foreign table's NOT NULL is never trusted** (design 05 §2a):
  PostgreSQL does not check it, so a relation with a foreign table among
  its inheritance descendants or partitions never narrows (FROM ONLY and
  a skeleton IS NOT NULL excepted). `Catalog.ForeignDescendants` reads
  it from `Catalog.Inherits` (a child that `Catalog.Tables` does not
  hold); `nameKeys.unenforced` is the one place the analyzer asks, for
  this and for `HasChildren`. A PostgreSQL catalog
  without the inheritance record (`Catalog.Inheritance` 0) is unenforced
  for EVERY table: never read an absent `Inherits` as "no descendants".
  Hand-built PostgreSQL test catalogs set `Inheritance`.
  `cli.catalogPredatesNullabilityRecord` is true for such a catalog
  whatever nullability version it states: `generate` replaces it,
  policies or not, and `check` reports SQLETCH207 (never per-file
  SQLETCH323, and before any SQLETCH134 the missing record would cause).
  The snapshot NAMES the foreign tables (`Catalog.ForeignTables`,
  `cache.NullabilityVersion` 3): `nameKeys.tables` returns no certain
  table for a name a foreign table may carry (unqualified: any schema),
  because `Catalog.Lookup` would take it for a same-named table of
  another schema.
- **An aggregate without GROUP BY nulls every bare column** (design 05
  §2c): on SQLite and MySQL it returns a row even for no input, so it
  switches narrowing off (statement) or poisons (body exposing a column).
  `Tree.Aggregates` finds the calls wherever they stand;
  `nameKeys.aggregates` decides whether one in a subquery is the outer
  query's: crediting it to the subquery is a GRANT. MySQL moves `count(*)`
  out of a subquery's WHERE/ON/VALUES (`dialect.StrayAggregator`): whole
  statement off. `AnalyzeAll` judges this and grouping sets over ALL
  renderings (`nullability.grouping`, design 05 §2d): the interaction
  renderings pair two @choose blocks, a shape can combine more.
- **Nullability narrows only under provenance trust** (design 05
  §2a/§2b): a SrcRel OID must be accounted for by a
  schema-aware-resolved FROM relation — engines attribute columns
  THROUGH derived tables/CTEs/views to base tables. Derived tables
  and CTEs are analyzed recursively with hazards merged across ALL
  exposing paths; set ops, grouping sets, and recursive CTEs POISON
  every table their subquery mentions (SQLite attributes compound
  output to a branch's table even one level down), and so do SQLite
  bodies projecting a sublink and data-modifying CTEs. Every poisoning
  goes through `nullability.poison`, which follows CTE names to the
  tables behind them (all definitions sharing the "may" key in scope,
  later ones included); never poison from a bare `DeepTables()` list. A clean body
  naming a LATER CTE poisons through it too (`nameKeys.later`: SQLite binds
  the name to it, PG/MySQL do not). MySQL resolves a CTE body in the scope
  of each REFERENCE (`dialect.CTEReferenceScope`): a nested WITH that
  redefines a name the body reads poisons both readings
  (`nameKeys.rebound`). MySQL reports a column read through a derived table
  or CTE by NAMES (`dialect.NamedProvenance`: `org_name` = the output name,
  `org_table` = possibly a CTE's name or an inner alias), so there a non-null
  verdict also needs `internal/nullability/named.go` to follow the name to
  the reported column; it only withdraws verdicts, and anything it cannot
  follow stays nullable. Never confirm an expression item (MySQL can report a
  source for a scalar subquery), and never assume a star's column order:
  `dialect.StarMerger` says when it is known (USING without RIGHT JOIN; the
  orders are pinned by `TestMySQLStarOrder`). Test MySQL hazards with `runMySQLHazardCases`, which
  also runs them without that check. A bare `IS NOT NULL` on a name that
  a join merges (`Tree.MergedColumns`: USING, or any name under NATURAL)
  never narrows a null-extended relation's column: it tests the preserved
  side. Do not key that on catalog ambiguity, which misses derived tables,
  CTEs and SQLite generated columns. A QUALIFIED name can also read
  something else (`instanceResolver.elsewhere`): SQLite accepts FROM items
  of one name (a merged column is the FIRST one's, also for `max(g.id)`),
  and a join group's alias frees the names it hides. Refuse
  there, never skip to the next relation: that would grant. A PG
  column alias list (`RelRef.ColumnAliases`, `JoinColumnsRenamed`) gives a
  catalog name to another column: only a column that keeps its name resolves
  (`instanceResolver.renamed`; list positions are `Table.Cols` indexes, not
  attribute numbers). A LATERAL body can return an outer relation's column,
  which PostgreSQL attributes to a table the body does not mention: when the
  body is null-extended or hazardous, `lateral.go` poisons the tables behind
  the outer relations its select items name (`TargetItem.Origins`; candidates
  by "may", the search stops at "must"; a FROM item is found by
  `RelRef.Derived`, never by its alias). A
  one-argument call is a field (`c(t)`) AND a cast (`int4(t.c)` keeps the
  column's source): follow both. No list of builtin functions can rule the
  cast out (a type can have any name); only the catalog's column types can.
  A polymorphic type (`anyelement(t.s)`) keeps every string column.
  Statement-level
  set ops/grouping sets (plus db-qualified names on MySQL/SQLite)
  still disable narrowing wholesale. Proven counterexamples live in
  the devdb adversarial suite (nullability_soundness_devdb_test.go);
  extend it first.
  go-mysql result strings are zero-copy over pooled buffers: anything
  retained past res.Close() must strings.Clone (a corrupted catalog
  silently un-marks null-extended tables).
- **A not-null constraint that is not validated is nullable** (design 04,
  catalog model; PostgreSQL 18 `NOT NULL … NOT VALID`): `attnotnull` is true while the
  old rows keep their NULLs, so `postgres.snapshotQuery` also requires that
  no `pg_constraint` row (`contype = 'n'`) of the column is unvalidated.
  Never read `attnotnull` alone. The suites run on PostgreSQL 16:
  `TestPostgres18NotValidNotNull` starts its own 18 server.
- **PostgreSQL 18 `old`/`new` in RETURNING** (design 05 §3b): the server
  reports `old.c`/`new.c` with the target table as source, but `old` is all
  NULL for an INSERT (upserts included) and `new` for a DELETE.
  `dialect.ReturningRows` reports the items, `nullability.absentRows`
  makes them nullable (a star in the list: the whole statement). Every
  reference counts, a name that stands alone included: a whole row hands
  its columns on as `c(old)`, `(old::t).c`, a function argument. A relation
  of the statement named `old`/`new` is that relation. The suites run on
  PostgreSQL 16: `TestPostgres18ReturningOldNew` starts its own 18 server.
- **A name-based nullability grant holds for every table in
  `nameKeys.tables`**; never use `Catalog.Lookup` for one. SQLite
  `sum`/`avg` are never strict (`dialect.NullSums`).
- **Composed tokens equal the template's tokens**
  (`checkParamBoundaries`, `checkConstructBoundaries`, SQLETCH001):
  extend `composedTexts` with every new construct, and never add
  separators to emitted text. What may follow a token
  (`BreaksToken`) and which prefixes join a quote (`LiteralPrefixes`) are
  judged by the engines, not by the profile.
- **Each dialect calls its SQL parser in one function, and the depth is
  bounded there or by the parser itself** (design 02 §3): a stack
  overflow ends the process.
- **Foreign text reaches the terminal only through
  `diagnostics.EscapeLine`, `EscapeText` or `EscapeMessage`**, and
  `--json` output through `EscapeJSON`.
- **Determinism everywhere**: byte-identical outputs for identical
  inputs (renderings, cache JSON, generated Go, composed SQL). Never
  range over a map into output without sorting.
- **Diagnostics carry stable codes** (`SQLETCH0xx` scanner, `1xx`
  rules, `2xx` oracle, `3xx` codegen/config; opt-in performance lints
  are `SQLETCHLnnn`) and template-file spans
  via the source map; messages state the rule *and its rationale*,
  hints show the compliant rewrite.
- **Hashes are an index, never identity**: cache entries store full
  keys and compare on read; the runtime LRU compares full shape keys.

## Known v0.2/v0.3 decisions and limits

- @when literals: string/integer/boolean; `=`/`!=` (`<>` alias);
  modeled as IfPresent items carrying value atoms so all downstream
  machinery is shared. A @when parameter that also binds in SQL is
  generated with the SQL type's Go type; `rules.CheckWhenLiterals`
  (in `cli.resolvedChecks`, every dialect) requires the literal to
  agree with it (SQLETCH211, design 04 §5). It decides from
  `TypeMap.GoType` only — never add a per-dialect OID list; the Go
  compiler is its oracle (`TestWhenLiteralAgreement_MatchesGoBuild`).
- @filter-tree: one block per query (local restriction, documented in
  the spec); WHERE or HAVING conjunct slot, and the conjunct-anchor
  discipline is ENFORCED — directly after an unconditional `AND`,
  conjunct ended after `@end` (SQLETCH008), plus R1 membership of the
  empty rendering's TRUE as exactly one top-level conjunct
  (SQLETCH102, via TopConjunctLocs/HavingConjunctLocs). The empty tree
  form is a verified rendering (ast.RenderTreeEmpty), conformance-
  pinned to nil/Unscoped composition. Caps configurable via
  `filter_tree_caps` and baked into generated code; predicate params
  are constructor arguments, never struct fields; composition caches
  bind PLANS (positions), never values; generated code sets key.Trees
  before composing so OnQuery logs the `;t=` segment.
  Owner decision 2026-12-29 (breaking, v0.x): generated code has ONE
  TREE TYPE PER QUERY (`<Query><Param>`, a struct over `runtime.Tree`
  whose first field `_ [0]*<itself>` makes the underlying types
  distinct, so no conversion between two queries' types), and
  `gen.And`/`gen.Or` are generic over one query's type. A leaf is a
  predicate INDEX: never hand application code a bare `runtime.Tree`
  again, and never give two queries' tree types one underlying type.
  `TestGenerate_FilterTreeTypesArePerQuery` compiles the refusals.
  Every package-level name a query generates is claimed in ONE registry
  (`claimType`; `claimConst` for @choose/@order-by constants; the
  `<query>Frags`/`<query>Shapes` table included): never emit a
  package-level name that did not go through it (SQLETCH310).
  `TestGenerate_EveryPackageLevelNameIsClaimed` parses the generated Go
  and fails on an unclaimed one. Query names may be unexported, so a
  function parameter can be spelled like a package-level name:
  `shadowsPackageScope` decides the `Arg` suffix for method AND
  constructor arguments.
  Owner decision 2026-12-29: a combination without operands is never
  the opt-out. `And()` = the zero Tree (ErrFilterRequired on
  `@filter-tree!`); `Or()` = `ErrTreeEmptyOr` on required AND optional
  trees, at any depth (it matches nothing and no FALSE rendering
  exists; `checkCaps` refuses it on every entry point, after the caps).
  Only `Unscoped()` renders TRUE on purpose.
- Guarded fragments are anchored at BOTH ends (design 01 §5): the lifted
  `AND`/comma in front (a join item: `checkJoinFront`), and
  `checkGuardTail` behind — the skeleton token
  after `@endif`/`@end` must be one that cannot extend the fragment's
  last node (SQLETCH008; per-slot whitelists, a following `@in` refused).
  R1's conjunct membership compares expression STARTS on TiDB/rqlite and
  cannot see a tail (`@endif IS NOT TRUE`), so never drop the lexical
  check in favor of it. A join item can end in a relation name: a
  keyword the dialect does not reserve is an ALIAS there, so it passes
  only via `dialect.ReservedClauseKeywords` or after a depth-0 ON/USING
  (`TestGuardTail_Counterexample_*` pins the words on the engines). A
  comma is accepted after every join item: it ends the FROM item on
  all three engines (`checkJoinTailComma`).
- @order-by: verification = maximal + @default renderings only (plus the
  interactions below); the full permutation space is enumerated for
  exhaustive/property checks.
- Interaction renderings (`internal/ast/interact.go`, design 02 §1):
  every pair of @choose/@order-by alternatives from two blocks, and on
  PostgreSQL one shape per part that binds a shared parameter. The
  latter must stay shapes a call can reach, `@when` values included
  (`ast.whenParams`): `shape.Enumerate` treats @when conditions as
  independent, so being enumerated is no proof. None of them may
  decide types (`rules.CheckTypeAgreement`). PostgreSQL re-infers
  parameter types per shape; this check is what upholds P1, and
  `FuzzShapesSound_Postgres` tests the whole claim in both directions
  (accepted ⇒ sound, rejected by an interaction ⇒ broken).
- SQLETCH135 (owner decision 2026-12-28, design 04 §5): on PostgreSQL an
  ORDER BY / GROUP BY item of an @order-by or @choose block may not
  read, by name or position, a result column that is a bare parameter
  (`SELECT :q AS v` + key `v`). It makes `:q` text without binding it,
  so no interaction shape sees it (nightly finding: `LIMIT :q::bigint`
  failed in every shape without the key). Refused whether or not the
  parameter occurs again — do not narrow it to a list of later-analyzed
  clauses. `dialect.UntypedOutputReader` (PostgreSQL facade only,
  INSERT … SELECT included) over-reports on purpose; skeleton items stay
  legal. The facade mirrors findTargetlistEntrySQL92 and
  flatten_grouping_sets (implicit name `"?column?"`, which the hint
  keeps as the alias: a name made from the parameter can be reserved,
  `TestUntypedOutputRef_HintWorksForAReservedParameterName`; GROUP BY rows
  without ROW and grouping sets at any depth, never ORDER BY rows or
  explicit ROW). PostgreSQL judges that reading:
  `TestUntypedOutputRefs_AgreeWithServer` (devdb) prepares every item
  of a grammar and fails on a miss AND on a needless report. Add a new
  form to that grammar first, never to the facade alone.
- `EXPLAIN (GENERIC_PLAN)` output must go through pgconn's raw simple
  query (pgx's Query/Exec layers reject bare $n placeholders).

## Known v1.1 decisions and limits (policy weaving, doc 14)

- Policies weave AFTER the P1 scan, BEFORE rendering; everything
  downstream sees ordinary items. D1–D6 settled 2026-08-02 (doc 14
  §5): per-occurrence weaving at top level; subquery/CTE/set-op
  positions and guarded joins rejected (SQLETCH125);
  ordinary-parameter binding (D3a; the D3b ambient design is settled
  in doc 14 but unscheduled); empty guard set; hybrid span attribution
  (303 → config path, 124/125 → query).
- Row-modifying conflict arms on a designated target are refused
  (audit-12 M10): DO UPDATE / ON DUPLICATE KEY UPDATE when the policy
  covers update; MySQL `REPLACE` (F10) and SQLite `INSERT OR REPLACE` /
  `REPLACE INTO` / `UPDATE OR REPLACE` (F17) — which delete the
  colliding row — when it covers update OR delete (optional
  `dialect.ConflictDeleter`; `policy.conflictArm.governedBy` is the one
  rule Weave and Enforce share). UPDATE OR REPLACE is refused even with
  the conjunct present.
- Nullable-outer-join sides weave into THAT JOIN's ON clause (D2a
  refinement, second settlement 2026-08-02) — WHERE would inner-join
  them. USING/NATURAL joins on a nullable side stay SQLETCH125 (no ON
  expression to extend); enforcement checks the ON clause for those
  occurrences.
- ON placement (doc 14 §D2): `policy.joinOn` is the one seam Weave and
  Enforce share, and it credits an ON only when that ON PROVABLY gates
  the occurrence: its own join's, or that of an INNER/RIGHT join directly
  over its ON-less inner/cross join. The ON text ends at a further
  depth-0 ON/USING (stacked ONs) and at every tail keyword that is
  RESERVED in the dialect, whatever the operand position
  (`dialect.ReservedClauseKeywords`; `ON o.k = mod ORDER BY`; the WHERE
  scan shares `endsClause`). ON text that goes on after a construct is
  refused. BETWEEN's AND never splits conjuncts (`andSplits`). Uncertain ⇒ SQLETCH125/124, on every dialect:
  left operand of a CROSS JOIN, right operand of a NATURAL join (read
  from the text by `introducingJoin`; facades fold NATURAL away),
  SQLite outer join without an ON followed by a join
  (`dialect.TrailingJoinQual`), text and facade naming different outer
  joins (TiDB swaps a parenthesized RIGHT JOIN's operands). The leak
  fuzzers judge both directions: no tenant-2 influence, AND no own row
  lost on tenant-1-only / empty data (`ownRowsKept`).
- `Tree.DeepTables()` exists because `Relations()` never descends into
  subqueries; the weaver compares the two by per-name counts. CTE
  names shadowing designated tables are conservatively "touching".
- Idempotence matching is token-sequence equality over depth-0
  AND-split skeleton WHERE segments (stream-based from the first
  depth-0 WHERE keyword — woven items have zero-width spans, so
  NEVER key that walk on file offsets); a depth-0 OR poisons matching
  and the weaver weaves anyway (doubling is harmless, skipping leaks).
  "OR" = every operator looser than AND: XOR (all dialects) and `||`
  where the profile implements `dialect.PipesOr` (MySQL) — doc 14 §11.7.
  Token comparison (`conjTokMatch`, F13, owner decision 2026-10-21)
  folds ASCII only — never `strings.ToLower` (Kelvin sign → `k`); on
  MySQL/SQLite unquoted identifiers compare EXACTLY (MySQL aliases are
  case-sensitive: `A` ≠ `a`) and only reserved keywords outside a
  qualified name fold, so a case-variant-only match is absent and gets
  woven; PG folds unquoted identifiers (ASCII) like the server does.
- R6 anchors check the UNWOVEN template (template validity must not
  depend on config); a broken policy set (any SQLETCH303) disables ALL
  policies for the run — never half-woven output.
- `{}` binds to alias-else-table and must be a bare identifier; no
  dialect quoting facility exists (deliberate, doc 14 §11.3). On
  PostgreSQL (no `CaseInsensitiveIdents`) a bound name not already in
  folded form (quoted `"A"`) is SQLETCH125 and never credited by
  Enforce (SQLETCH124): unquoted it folds to `a` and can scope another
  relation (F7, owner decision 2026-10-21: fail closed, still no
  quoting). `policy.unquotedFoldChanges` is the one check both share
  (`dialect.ASCIILower` — PG downcases ASCII only, so `"É"` does not
  fold); Enforce also refuses a non-bare bound name (SQLETCH124),
  mirroring the weaver's SQLETCH125 (doc 14 §11.10).
- Policy parameter roles (doc 14 §11.4): a query may share the policy
  parameter's name only as a plain value parameter. Every other role
  (@in list, guard, @when value, @choose/@order-by/@filter-tree control,
  @predicate argument) is SQLETCH125, and Enforce never credits such a
  query (SQLETCH124); `policy.policyParamRoleConflict` is the one
  check both share. R9 runs on the UNWOVEN template and a woven bind
  adds no `Occurrence`: a shared parameter is marked
  `Param.PolicyBound` on the woven copy, and anything that judges a
  parameter by its occurrences (doc-20 nullability) must read it.
- Enforcement (SQLETCH124) re-derives conjunct presence from the woven
  template inside cli.resolvedChecks — do not "optimize" it into
  trusting the weaver's own record; catching weaver regressions is its
  purpose. The must-stay test: a hand-written conjunct inside
  @if-present fails (guard-off shapes lose it).
- Data-modifying CTEs (owner decision 2026-10-21, finding F9):
  applicability also keys on each nested DML's OWN kind
  (`Tree.NestedDML()`; PG walks the whole tree, MySQL/SQLite report
  nothing). A designated target of a nested UPDATE/DELETE (upsert ⇒
  `update`) the policy covers makes it active whatever the outer kind
  and is refused (SQLETCH125/124) — inside `analyzeApplicability`, the
  seam Weave and Enforce share.
- Reads inside UPDATE/DELETE (design 14 §D6, owner decision
  2026-12-27): a designated table that is read but not written is
  governed by the statement's kind OR `select` (`Policy.governsReads`:
  top-level reads woven, hidden ones 125); the target by its own kind
  alone. `RelRef.DMLTarget` marks the one written relation; unmarked =
  read, so a facade must only mark what the text proves (MySQL
  multi-table: exactly one target, every SET column qualified). An
  `[update]`-only policy still refuses hidden reads: never relax it to
  `select` coverage alone.
- Join-group aliases (design 14 §11.11, 2026-11-27): PG `(a JOIN b) AS
  j` hides member names, so a `{}` conjunct on a member resolves to an
  ENCLOSING query's same-named relation (correlated sublink, LATERAL:
  silent leak) or fails. The facade marks members
  `RelRef.JoinAliasHidden`; Weave refuses (125) and Enforce never
  credits (124) such an occurrence, at every level and slot.
- Column alias lists (design 14 §11.12): PG `orders AS o(x, y)` and
  `(a JOIN b) AS j(x, y)` rename columns in order, so the predicate's
  column may name another one. `policy.columnAliasWhy` is the one check
  Weave (125) and Enforce (124) share; it refuses EVERY list on a
  designated occurrence, harmless ones and `{}`-less predicates included.
  Lists on derived tables, CTEs and undesignated tables stay accepted
  (except on a reference to a CTE named like a designated table).
- Policy edits re-key only affected oracle entries (rendered SQL
  changes); the policy config must NEVER enter the cache fingerprint.
- Reads of a nested DML (`NestedDML.Reads`, CTE bodies included) answer
  to its own kind or `select`; extend `analyzeApplicability` and
  `viewReadFor` together.
- Predicate text is bound only through `Policy.bind`; never replace the
  placeholder in the raw text (`'{}'` can be a literal).
- Text behind a clause construct that can emit nothing
  (`canEmitNothing`) belongs to the WHERE in some shape: refused. A
  nested region that does not parse belongs to no core (`disown`).
- `TestPolicyWeaveNoLeak_Conjuncts_*` (testing.md §7.9) enumerates the
  text around the conjunct and lets the engine judge it: add every form
  a clause reader learns to `conjGrammarFor` first.

## Known decisions: views over designated tables (doc 14 §16)

- Owner decision 2026-12-27: a query that reads or writes a view over a
  policy-designated table is SQLETCH134 unless the policy designates
  the view too (then it is woven like a table) or the query opts out.
  The weaver has no catalog; the rule lives in
  `policy.EnforceWithCatalog` (`viewReadFor`), called from
  `cli.resolvedChecks`, and it also feeds the SQLETCH126 applicability.
- The snapshot records what each view reads (`cache.Table.Reads`,
  closed over views by `Catalog.SetViewReads`): pg_depend of the
  rewrite rule (PG), `VIEW_TABLE_USAGE` completed by the view's
  stored body (MySQL: the server hides usage rows by the account's
  rights, so a missing row proves nothing; `completeReads`), the parsed
  CREATE VIEW text (SQLite). Unknown is REFUSED, never assumed harmless: a
  `ReadsUnknown` view (unparsable SQLite body, MySQL cross-database
  reference), and a catalog holding views without
  `Catalog.ViewReads` (written before the record). All fields are
  omitempty. `Catalog.ViewReads` is set only when a view exists; on
  SQLite, `Reads`/`ReadsUnknown` are also set for virtual tables and
  their shadow tables, without any view too.
- Fail-closed matching: "may" key, every schema, a same-named CTE does
  not hide the view. `viewReadFor` mirrors `analyzeApplicability` for
  which occurrences a policy governs (reads, write target, conflict
  arms, data-modifying CTEs): extend both together. The weaver records
  no view opt-out, so `cli.policyCoverageOf` adds it for explain. Not
  covered: a function a view or the query calls (design 14 §18).
- Inheritance children and partitions (doc 14 §17, owner decision
  2026-12-27, PostgreSQL): a table that SHARES ROWS with a designated
  table is SQLETCH134 unless designated too: it inherits from it, the
  designated one inherits from it, or a third table inherits from both
  (multiple inheritance). The same for a view reading such a table;
  `FROM ONLY` is not credited. `cache.Catalog.Inherits` (pg_inherits
  edges of every TABLE relkind, r/p/f, never an index's; written by
  `Catalog.SetInherits`, closure by `InheritedFrom`) carries it at catalog level, never per table: a
  foreign table can be a child or partition and is not in
  `Catalog.Tables`. MySQL MERGE tables list their members there too.
  `Catalog.Inheritance` is the version of the relations record, on every
  dialect, in catalogs without an edge too; each dialect counts its own
  (`dialect.RelationsVersion`). A catalog of a lower version
  refuses every undesignated table: never infer "no inheritance" from
  absent fields (a partitioned parent has no `HasChildren`). It lives
  inside `viewReadFor`: one rule, one occurrence analysis.
- `policy.CatalogRelations` (`NewCatalogRelations`) is what the check
  reads of one snapshot (inheritance closure both ways, the relations
  behind each name), built ONCE per snapshot by `pipeline.Run` and the
  OfflineChecker and handed to `cli.resolvedChecks`, which takes the
  catalog only through it. It holds nothing of a policy or a query and
  is never updated: a replaced catalog gets a new value
  (`BenchmarkEnforceWithCatalog` measures the pass). It computes at the
  first policy judged (`read`), so no policies = no closure, and the
  OfflineChecker keeps it in `catalogMemo` beside the catalog: never
  give it a lifetime other than its catalog's
  (`BenchmarkOfflineCheckRelations`).
- A hint that says "run sqletch generate" must work on a warm cache:
  `cli.catalogPredatesPolicyRecords` makes `generate` (only generate:
  `check` and the LSP keep reporting, an old cache must not make them
  need a database) treat a catalog without a record the declared
  policies read (view reads, inheritance), or of a lower version, as
  missing, so it connects.
  Extend it with every new catalog record a policy check reads. Raise a
  dialect's `RelationsVersion` or `ViewReadsVersion` whenever its snapshot lists
  more than before or calls a view unknown that it did not, and add an
  old-cache test.
- A governed name the snapshot does not hold is SQLETCH134 unless the
  policy designates it or the query opts out
  (`CatalogRelations.outside`, doc 14 §20). `TableRef.Local` and
  `dialect.SystemRelations` must under-report.
- **A PostgreSQL snapshot rule that feeds nullability is versioned**
  (design 04 §3): `cache.Catalog.Nullability` = `cache.NullabilityVersion`
  (profile `dialect.NullabilityRecord`; MySQL/SQLite catalogs have no such
  field). The fingerprint does not move when such a rule changes, so
  `cli.catalogPredatesNullabilityRecord` makes `generate` (only generate,
  with or without policies) treat a catalog of a lower version as missing:
  it connects once and rewrites catalog, entries and code. Raise the
  version with every change of what the snapshot reads for the analyzer
  (a column's NOT NULL, a new record), regenerate
  examples/postgres, and add an old-warm-cache case with
  `runStaleNullabilityRecord` (internal/e2e). Never bump
  `cache.FormatVersion` for this. Plain `check` and the LSP never
  connect for it: `cli.staleCatalogDiag` reports SQLETCH207 once at
  `catalog.json`, and `check` stops there (the SQLETCH323 comparison is
  computed from the same old catalog and would pass or mislead).
  `check --exhaustive` names both versions in SQLETCH205
  (`recordDifference`, compared first).
- `FuzzPolicyRelationCoverage` (testing.md §7.5) judges these rules
  against a model that hands rows to direct parents. Never compute its
  expectation with `SetInherits`/`InheritedFrom`/`SetViewReads` or a
  helper of `viewReadFor`; a new way two relations can share rows is
  added to the model (and to its PostgreSQL DDL) first.

## Known decisions: unknown designated tables (doc 14 §19)

- Owner decision 2026-12-29: a policy `tables:` name that matches no
  relation of the snapshot and that no query of the run names is
  SQLETCH136, an ERROR at the config path
  (like SQLETCH303), once per (policy, name). `policy.UnknownDesignations`
  judges the policy set against a `CatalogRelations` and ALL queries,
  so it runs once beside the `cli.resolvedChecks` loop (`pipeline.Run`
  and every OfflineChecker Check), never per query, and not at all
  without a catalog.
- A name matches through the "may" key, in any schema, against tables,
  views and inheritance-only relations (`CatalogRelations.named`): the
  comparison `Policy.designates` uses. Never report a name that some
  server configuration matches to a relation.
- The snapshot is not every relation a query can read (a standalone
  PostgreSQL foreign table, a MySQL table of another database): a name
  some rendering reads or writes (`Tree.DeepTables()`, "may" key,
  collected by `cli.queriedRelations` for both callers) is known. The
  queries are read only when the snapshot lacks a name, and the editor
  reports nothing unless it sees every query (a file with scan errors
  hides its relations). Never judge from the snapshot alone again.

## Known decisions: set-operation branch weaving (doc 14 §13)

- Owner decision 2026-09-29: statement-level UNION/INTERSECT/EXCEPT
  branches are woven, each leaf core like a top-level statement
  (own WHERE / own join's ON). Subqueries and CTE bodies — inside a
  branch or in the set operation's own WITH/ORDER BY — stay
  SQLETCH125; so does a `TABLE t`/`VALUES` operand.
- Inside a set operation NEVER use the whole-statement `Relations()`,
  `q.WhereKwEnd`/`TailStart`, or `whereClause` (SQLite's Relations()
  is the FIRST core's — that was a silent wrong-branch leak).
  `policy.topRelations` (over `Tree.SetOpBranches`) is the one seam
  Weave and Enforce share.
- Two views must agree before anything is woven or credited: the
  AST branches and the lexical `scanSetOp` split (same branch count;
  each occurrence's name token in the core of the same index). The
  weaver also re-parses the woven statement and requires identical
  branches. Disagreement = SQLETCH125/124, never a best guess.
- `exprScan` is the single WHERE-expression reader for statements
  and branches — extend it, don't fork it.
- Nested-core weaving (doc 14 §14, owner decision 2026-11-20,
  PostgreSQL only): non-recursive CTE bodies and FROM subqueries are
  cores like set-op branches (`Tree.NestedCores`). Parser and lexical
  cores are matched by RELATION LOCATION (`coreMatch`), never by index —
  the lexical scan also opens sublink cores. `verifySetOpWeave` asks the
  re-parsed tree which cores got a woven top-level WHERE conjunct; that
  AST check, not lexical completeness, is what stops a conjunct landing
  in an enclosing core. WITH RECURSIVE stays SQLETCH125.
- Sublink weaving phase 1 (doc 14 §15, owner decision 2026-11-21,
  PostgreSQL SELECT only): `NestedCores` also enters EXISTS / ANY (IN,
  op ANY) / ALL / EXPR (scalar, row compare) SubLinks found anywhere in
  a core's WHERE or HAVING expression — walking a SubLink's Testexpr,
  never its body, from the expression walk. Other clauses, ARRAY
  sublinks, DML, and sublinks inside construct bodies stay SQLETCH125
  (a nested occurrence inside a construct emission is refused by
  `checkSetOpOccurrences`). The leak fuzzer judges sublink shapes with
  a tenant-2 influence oracle (`tenant2Influence`): markers are never
  projected there.
- MySQL: a set operation is StmtOther ⇒ R1 SQLETCH103 before weaving;
  admitting it is a separate decision (nullability, native oracle).
- R1 set-operation operands (spec R1, 2026-09-29): WHERE/HAVING
  conjunct slots (`@if-present`/`@when`) are legal in UNPARENTHESIZED
  operand cores; membership counts against the union of the branch
  cores' conjunct locs (`rules.conjunctSlotLocs`), never the
  statement's (SQLite's = first core's). Guarded joins and
  @filter-tree are refused anywhere in a set-op statement
  (`setOpUnsupported`; SQLite used to accept them in the first
  operand); @choose/@in inside operands were already legal and stay
  so; parenthesized operands are nested scopes (SQLETCH006).

## Known v0.4 decisions and limits

- `-- @param name: type` hints: parsed per query (the comment stays in
  the skeleton verbatim); resolved via the dialect's `TypeByName`
  (ASCII-lowercased, length args stripped); unknown param or type name →
  diagnostic. On Tier 2 they SUPPLY the type (mandatory). On Tier 1
  they ASSERT it: an annotation that disagrees with the oracle's
  inferred OID is SQLETCH213 and the oracle's type wins — never a
  silent override, because the oracle types the rendering and never
  sees the annotation, so a wrong hint is invisible to every other
  phase (it used to reach codegen and fail only at execution time).
  Diagnostics iterate `q.TypeHints` in sorted order (determinism).
  `postgres.TypeMap.WritableName` is TypeByName's inverse, used to
  spell the fix (`_text` → `text[]`).
- `@in(:param)`: v0.4-1 supports depth-0 WHERE/HAVING skeleton
  positions only; inside guarded bodies it is rejected with a
  diagnostic pointing at the PostgreSQL workaround (`= ANY(:param)`).
  PG rendering is `= ANY($n)` — one static shape, no arity dimension.
- MySQL driver (Tier 2): placeholder style is a dialect property
  (`dialect.PlaceholderStyle`); question style emits one '?' per
  occurrence and repeats binds. @in arity is a shape-key dimension
  (`;n=` segment); verification quotients arities to {non-empty≡1, 0}
  because IN-list growth is parse-invariant; arity 0 renders
  `IN (SELECT NULL FROM DUAL WHERE FALSE)` (FALSE even for NULL
  operands, matching PG). Generated MySQL code uses database/sql,
  GetBindsStyle + ResolveArgs (Bind.Elem selects slice elements).
- TiDB parser: expression nodes carry byte offsets, relation nodes do
  NOT — relation locations are recovered lexically (FROM-position
  predecessors: FROM/JOIN/','/'('/'.'/INTO/UPDATE; subqueries skipped
  whole) by `mysql/locate.go`: all or none; never search for a table by
  name. Parser needs the test_driver blank import.
- The TiDB tree can lack or turn what the text says: `losesWithClause`
  refuses a lost inner WITH, `joinsInWrittenOrder` tells whether a
  RIGHT JOIN was turned around. `builtinCall` decides builtin or stored
  function from the spelling, never from the name alone.
- MySQL oracle: COM_STMT_PREPARE column metadata is reliable
  (org_table/org_name resolve to synthetic-OID catalog positions);
  parameter slots are untyped — `-- @param` annotations are MANDATORY
  for every bind parameter (control-only params exempt). Plan =
  prepared `EXPLAIN` executed with all-NULL params (plans without
  touching data). TypeRef.OID encodes wire type code + unsigned/binary
  flag bits; TEXT vs BLOB splits on the binary charset (63).
- go-mysql client: ExecuteMultiple hides per-statement errors (only
  the callback sees them) — devdb splits schema SQL on top-level
  semicolons via the lexer profile and executes one at a time.
- SQLite driver (Tier 2): fully in-process (ncruces/go-sqlite3 =
  SQLite-as-WASM under wazero; no Docker). Frontend = rqlite/sql
  (byte offsets everywhere; no RIGHT/FULL JOIN; some non-reserved
  keywords like ACTION need quoting). Prepare IS the plan check;
  oracle errors carry offsets and the engine survives them. Expression
  columns (count(*) etc.) have no decltype — `-- @column name: type`
  annotations are MANDATORY for them (new scanner directive); params
  need `-- @param` like MySQL. Affinity mapping has BOOLEAN/date-time
  carve-outs. @in arity-0 emission is per-dialect via Frag.Text /
  dialect.InEmptySQL (SQLite: `IN (SELECT NULL WHERE 0)`). `$` and
  non-ASCII bytes inside unquoted identifiers (engine IdChar) are bridged
  for rqlite by a rune-count-preserving rewrite (each such rune → one
  `_`; rqlite offsets are runes) + reflection restore of every
  `*rsql.Ident` (`sqlite/ident_rewrite.go`); keyword-forming or uncovered
  rewrites are parse errors — never let a rewritten name reach a facade.
  SQLite folds identifier case ASCII-only (`É` ≠ `é`; see the
  identifier-comparison section) — never fold its names with
  `strings.ToLower`. devdb DSN
  is a file path resolved config-relative via `cli.sqliteDSNPath`
  (`:memory:`, absolute and in-memory `file:` URIs pass through; a
  plain path is handed over ABSOLUTE — joined to a relative `cfg.Dir`,
  `./file:..%2Fx.db` would start with `file:` and be read as a URI; a
  relative `file:` URI is rebuilt as `file:///<absolute path>` — never
  from a relative `cfg.Dir`, which SQLite reads as an authority and opens
  at the filesystem root; `config.ParseSQLiteFileURI` is the one
  classifier Load's SQLETCH306 check and the resolver share), reset = drop all
  tables/views, version pin compares dotted prefix ("3.50" vs
  "3.50.x").
  In-process ⇒ host filesystem: `sqlite.Restrict` (LIMIT_ATTACHED=0 +
  authorizer) refuses ATTACH/DETACH/VACUUM [INTO] and the directory
  pragmas on the devdb AND oracle connection; in schema files that is
  SQLETCH322 at the statement (F15, design 04 §2.0). Never apply
  schema SQL with a bare `conn.Exec`. A schema script creates nothing in
  temp (SQLETCH322): keep both checks of `Guard.Exec`, the authorizer and
  the empty `sqlite_temp_master`.
- Version-pin mismatch is a DIAGNOSTIC, not an environment error:
  `devdb.VersionMismatchError` (which names its own engine — it is
  shared by all three dialects) maps to SQLETCH200 against
  `config.Config.Path` via `cli.versionPinDiag`, in both pipeline.Run
  and explain --analyze. Exit 1, and it reaches `--format json`/LSP.
- Editor grammars (doc 11, editors/): TextMate INJECTION grammar into
  source.sql (selector excludes string|comment so directive-shaped
  comments still win at line start); tree-sitter grammar keeps SQL as
  opaque sql_token + combined injection; comment-shaped directives
  beat the generic comment token via lexical precedence. Tests run
  via `npm ci` + the locked tree-sitter-cli / vscode-tmgrammar-test in
  the CI grammars job; generated parser src/ is committed and diffed in CI.
- Embedded-PG WASM spike (docs/design/09, harness spike/wasm-oracle):
  feasible — unmodified pgx oracle over libpglite WASI PG 16.6 under
  wazero, warm cold-start 1.7s. NOT shipped: today's build aborts the
  whole instance on any PG error (sjlj off; clear_error is
  emscripten-only), mitigated only by ~0.5s reboot + fresh data dir.
  Transport is the socket-FILE pump (.s.PGSQL.5432.in/.out), not CMA;
  session bootstrap must CREATE SCHEMA public (template1 lacks it).
  Revisit when upstream libpglite ships official bindings.
- LSP (`sqletch lsp`, doc 10): STRICTLY offline — never opens a DB;
  catalog-dependent checks run only when the committed cache holds the
  catalog AND every rendering of the query (any miss skips the query's
  pass wholesale). Per-file scan/lexical/R1 memoized by content hash;
  duplicate-name check uses sorted-path first-wins like the pipeline.
  `cli.resolvedChecks` is the single shared catalog-dependent pass for
  pipeline.Run and OfflineChecker — extend it, don't fork it. Broken
  config ⇒ degraded server (showMessage once), never a crash loop.
  internal/lsp stays stdlib-only; positions are UTF-16 code units.

## Known v0.5 decisions and limits (native MySQL oracle, doc 15)

- `database.oracle: native` (MySQL only, strict, no fallback, no DSN):
  Describe = name resolution over a DDL-built catalog + Tier 2
  annotations. Fail-closed: SQLETCH214 (query construct) / 215 (DDL)
  refusals, never guesses. Expression result columns need `AS` +
  `-- @column`; subqueries (except the arity-0 @in emission), derived
  tables, and ENUM/SET projections are refused; Plan is
  describe-validation only and `check --exhaustive` says so.
- **Byte-identity across oracle backends is a hard invariant**:
  catalog, oracle entries, and the generated module must be
  byte-identical to the server backend's (the corpus gates pin all
  three; the backend never enters the cache fingerprint). Wire quirks
  pinned by the differential: TEXT/BLOB flavors collapse to the BLOB
  wire code, YEAR/BIT carry UNSIGNED, the catalog spells bare `year`.
- `internal/corpus` is the oracle ground-truth harness: a case =
  `corpus.json` (fingerprint inputs) + schema + a verbatim
  committed-cache tree under `internal/corpus/testdata/<case>/`.
  Offline replay gates run in plain `go test`; devdb
  `TestMySQLCorpusGroundTruth` re-derives cases against real MySQL
  (`SQLETCH_UPDATE_CORPUS=1` rewrites) — corpus authority is
  re-derivation, never entry provenance. Grow it: any live
  disagreement gets its triple committed as a case.
- `-- @column` hints ASSERT against any oracle-typed column
  (SQLETCH216, oracle wins) — the SQLETCH213 rule applied to columns.
- The native builder reads schema text only through `serverComments`:
  the TiDB parser executes version comments that the server skips.
- The native catalog builder models MySQL >= 8.0.19 COLUMN_TYPE
  rendering (TiDB `InfoSchemaStr` + `TiDBStrictIntegerDisplayWidth`).

## Known decisions: go-optional adoption (doc 17)

- Generated code represents SQL NULL with moznion/go-optional's
  `Option[T]` — nullable result columns, the `:maybe-one` annotation
  (`(None, nil)` on the driver's no-rows error), and doc-20 nullable
  value params. Presence guards moved OFF Option to
  `sqletch.Omittable[T]` in doc 20 (see below). NO pointer fallback, no
  config knob (owner decision 2026-08-09); the generated `Ptr` helper
  is gone.
- **The driver boundary is deliberately unchanged**: bind `*T` via
  UnwrapAsPtr, scan via `*T` temporaries + `FromNillable`. Do not
  switch the generated scan path to Option's `sql.Scanner` — pgx
  routes unknown Scanners through a lossy `driver.Value` detour and
  `Option[T]`'s `[]T` shape is ambiguous to pgx's plan reflection —
  without pinning that behavior in the devdb suite first.
- config's `Override.Nullable` stays `*bool`: yaml.v3 decodes only
  via `yaml.Unmarshaler`, and go-optional should not take a yaml.v3
  dependency for one field.

## Known decisions: nullable value params (doc 20)

- One Go type per meaning (owner decision 2026-09-15, "split 2"):
  `optional.Option[T]` = SQL NULL everywhere; `@if-present` params are
  `sqletch.Omittable[T]` from the NEW module-root package
  (`omittable.go`; presence `IsPresent()`, bind `Ptr()`); guarded +
  nullable nests as `Omittable[Option[T]]` (bind
  `OrZero().UnwrapAsPtr()`) = PATCH tri-state. Every bind is still a
  `*T`. The root package must not import go-optional or
  `encoding/json` (no JSON methods, owner decision); moving
  `runtime.Tree`/`Err*` there is a separate, unscheduled design.
- Nullability of a param is DERIVED, never annotated:
  `rules.DeriveNullableParams` requires EVERY bind occurrence to be a
  `Tree.ValueTargets` position (bare or cast/paren-wrapped INSERT
  VALUES item with explicit column list, or single-column UPDATE SET)
  of a nullable column of a base table. Views, conflict arms,
  INSERT…SELECT/SET, tuple/subfield SET, MySQL multi-table UPDATE,
  policy/@when/@in/@filter-tree params, and occurrences absent from
  the maximal rendering all keep `T`. Occurrences map through
  `Rendering.Map.ToTemplate` (placeholders are synth segments anchored
  at their `:name`), never through ParamsSeq ordinals.
- Failure direction: wrongly-nullable surfaces only as a loud
  constraint error on `None`; facades are whitelists and must
  under-report. The derivation runs beside P5 in `pipeline.Run`, NOT in
  `cli.resolvedChecks` (it emits no diagnostics).

## Known decisions: committed-cache layout (doc 21)

- The cache tree is a REVIEW ARTIFACT: `catalog.json`, `env.json`,
  `oracle/<target-slug>/<query>/<shape>.json`. The schema fingerprint
  is in every file and in no file NAME (D1), so a DDL change modifies
  entries instead of re-keying all of them; one committed cache
  describes one schema state (branches with different DDL no longer
  share a cache — accepted).
- One database EPOCH per run (design 04 §4, owner decision
  2026-10-16): a connected run re-snapshots and reuses committed
  entries only if `catalog.json` is byte-identical to the live
  snapshot; otherwise it adopts the snapshot and re-describes EVERY
  rendering. SrcRel / user-type OIDs are meaningless across epochs (a
  configured PG DSN is reset → new OIDs every run). Never "optimize" a
  connected run back to snapshot-only-when-missing.
- The path is a NAME, never a key. `LoadOracle` still compares the
  stored `(schema_fp, rendered_sql)` byte-wise, so an entry found at a
  ref's path that does not match is a miss and gets rewritten. Never
  let anything treat "found at this path" as evidence.
- Shape names come from the CONSTRUCT (`case-<param>-<case>`,
  `order-default-<param>`, `in-empty-<param>`, `tree-empty-<param>`),
  not from enumeration position, and `ast.Renderings` disambiguates a
  colliding group by block index. `cli.oracleRef` is the single seam
  pipeline.Run and the LSP share — do not build a path anywhere else.
- `generate` (and ONLY generate, D3) prunes every entry the run
  neither wrote nor hit. The MECHANISM is `cache.Store.Sweep(live)` —
  the store owns its layout, and `Store.Walk` is the one traversal
  anything discovering entries uses (corpus included). `cli.pruneCache`
  adds only the policy: an out-of-project cache dir is refused with
  SQLETCH306 (via `cli.outsideProject`, shared with
  `removeStaleGenerated`). Files sqletch does not write — non-JSON,
  foreign subdirectories, symlinks — are never touched.
- `cache.FormatVersion` = 2 is the migration (D4): v1 files miss, one
  cold `generate` rewrites and sweeps. A layout change means
  regenerating examples/ AND `internal/corpus/testdata` (captured cases
  use the synthetic `_corpus/<name>/maximal` naming; `examples-mysql`
  is a copy of examples/mysql's tree).

## Known decisions: performance lints (doc 24)

- Owner decisions 2026-10-02: SQLETCHL001–L005 are WARNINGS, a separate
  axis from soundness — never fail a run, never touch renderings,
  shapes, cache, or fingerprint. `-- @nolint CODE[, CODE…] (reason)`
  suppresses per query; it may name ONLY `diagnostics.PerfLintCodes`
  (anything else / malformed = SQLETCH016 error, all-or-nothing). An
  @nolint that suppresses nothing = SQLETCHL006 warning. Renamed from
  `@allow` (same day, owner decision); deliberately NOT golangci grammar:
  no bare suppress-all form, no `:CODE` spelling (both SQLETCH016).
- Owner decisions 2026-10-03: lints are OPT-IN — `lint: true` in
  sqletch.yaml, or `--lint` / `--lint=false` on generate/check (flag
  overrides config; `RunOptions.Lint *bool`, nil = config). The LSP
  follows the config. `scanChecks`/`resolvedChecks` take the effective
  switch — gate there, never in the rules. `@nolint` is parsed and
  validated (SQLETCH016) with lints OFF too: template validity must not
  depend on config. Lint codes live in their own `SQLETCHLnnn` space
  (L001–L006); the old SQLETCH128–133 spellings are SQLETCH016.
- Lexical WHITELIST over every verification rendering
  (`lint.Check` in `cli.scanChecks`; `lint.CheckTypes` last
  in `cli.resolvedChecks` — both shared with the LSP). Under-report,
  never noise; findings in synthesized (woven) text are dropped. Each
  pass judges unused @nolint only for the codes it owns (L005 belongs to
  the resolved pass, so an LSP cache miss never calls it stale).
- HAVING and aggregate `FILTER (WHERE …)` are not SQLETCHL001/L002
  positions; SQLETCHL005 inspects only the
  top-level statement's WHERE/ON, skips set operations, and has NO
  SQLite pairs (a bound param takes the column's affinity). Its
  whitelist is per-dialect (PG int vs numeric/float; MySQL string vs
  number) — add a pair only with evidence the index is lost.
- Lint ADVICE is evidence-backed like the whitelist: every "flagged form
  loses the index / recommended rewrite keeps it" claim in manual 14 is
  pinned against the real planners (`perf_rewrite_devdb_test.go`; a
  parameterized `LIKE :q || '%'` is NOT indexed on PG or SQLite). Change
  a hint or the chapter's table only with a matching row there. Editor
  and CLI lint findings must agree after a real generate
  (`perf_lsp_parity_devdb_test.go`); the examples are lint-clean
  offline (`cli.TestExamplesAreLintClean`).
- Tests that enable lints need `:many` fixtures with a LIMIT (or
  `@nolint SQLETCHL003`); examples/ sets `lint: true` and is kept
  warning-free.

## Server environment drift (SQLETCH203, doc 04 §3.1)

- `.sqletch/cache/env.json` records the server a run actually
  connected to. It is a SIDECAR, never a key: the fingerprint must
  stay offline-computable, and catalog/oracle bytes are pinned
  byte-identical across oracle backends by the corpus gates — nothing
  connection-derived may enter either. Do not "simplify" it into the
  catalog.
- Compared value = leading dotted-numeric run
  (`cache.NumericVersionPrefix`): `16.4` and `16.4 (Debian …)` are the
  same server; a base-image change must not read as drift.
- Checked inside `cli.acquireOracle` BEFORE the first miss is filled,
  so a refusal leaves the committed tree untouched. Warm offline runs
  never get there (by design); `check --exhaustive` always connects
  and is the CI drift lane. `explain --analyze` passes no sink.
- `oracle_backend` is recorded but NEVER compared — server and native
  must produce identical bytes, so a backend difference is a corpus-
  gate bug, not a user-facing failure.
- Escape hatch is `--allow-server-drift` (flag, deliberately not a
  config key): warning + adopt. Absent record = adopt silently, so
  pre-existing committed caches keep working.

## Known decisions: committed-cache re-verification (SQLETCH205, design 04 §4.1)

- `check --exhaustive` is the ONE command that compares the committed
  cache's content with the database: catalog vs a live snapshot, every
  hit vs a fresh Describe, as store bytes (`cli.verifyCommittedCache`).
  It runs before the epoch flow can adopt a snapshot or fill a miss and
  writes nothing: a mismatch must leave the committed tree as it was,
  a missing `env.json` included (`acquireOracle` adopts the server
  record only after the verification passed; SQLETCH203 stays on connect).
  Plain `check`, the LSP and `generate` do not verify.
- PostgreSQL compares through `postgres.EpochNeutral` (the driver's
  `epochNeutral` hook): relation and user-defined type OIDs differ in
  every reset database. The rewritten values resolve in no catalog —
  never feed them to anything but this comparison, and never "fix" a
  false mismatch by dropping a field from the comparison.
- The hint says "delete the named file, run `sqletch generate`": a
  present, rightly keyed file is a hit a warm generate never rewrites.
  An entry whose source RELATION differs on PostgreSQL names
  `catalog.json` too: the neutral form hides an edited `tables[].oid`.

## Known decisions: multi-target output (doc 19)

- `sqletch.yaml` carries `targets:` — a LIST of (queries, output)
  pairs. The pre-v0.0.2 top-level `queries:`/`output:` are removed
  (breaking, v0.x; the legacy keys still decode ONLY to raise a
  SQLETCH301 carrying the rewrite).
- Patterns are `internal/pathpat`: `**` is a whole-segment, zero-or-
  more-segment wildcard (`filepath.Glob` never had one — its `**` was
  just `*`), and `(`…`)` captures whole segments for `$1`…`$9`
  substitution into `output.path`/`output.package`. `(` not `{`:
  `{` opens a YAML flow mapping, so the braced spelling would need
  quoting. Captures align to segment boundaries by design.
- **The grouping key is the substituted output, not the config
  entry**: several patterns landing on one `(package, path)` merge,
  and a capture fans one entry out into one package per directory.
- `config.ResolveTargets` is the single resolution seam — pipeline.Run
  and the LSP's OfflineChecker both call it, the way both already
  share cli.scanChecks/resolvedChecks. Do not re-glob anywhere else.
- Scope: a query NAME is unique per TARGET (SQLETCH004), everything
  else in the config is global to the run — one schema fingerprint,
  one cache, one dev DB, one policy set for all targets. Splitting
  packages must never dodge a policy.
- Zero-match patterns WARN (SQLETCH316); `schema.files` keeps the
  error (an empty schema fingerprints nothing). `generate` sweeps
  `*.gen.go` files it did not write from each target directory, never
  anything else, and never outside the project.
- Derived output mirrors the target path
  (`.sqletch/explain/<target>/…`, `.sqletch/expanded/<target>/…`)
  because a query name alone is no longer unique.
- The LSP memoizes resolution on the stat signature of every directory
  the walk consulted (a directory's mtime moves when an entry is
  added/removed) plus the config file, so a keystroke does not re-walk
  a `**` subtree.

## Known decisions: query timeout (doc 23)

- `-- @timeout <duration>|none` per query + `query_timeout.default` in
  sqletch.yaml (owner decisions 2026-10-02). Client-side ONLY:
  generated code does `ctx, cancel := context.WithTimeout(ctx, d)` /
  `defer cancel()` after composition + the OnQuery hook, before the
  exec clock — never server-side SQL (that would change renderings).
- It is a CODEGEN input: never in the cache fingerprint, never in a
  rendering decision. A method with no effective deadline emits no new
  bytes (examples regenerate byte-identically without the knobs).
- Malformed/non-positive/duplicate directive = SQLETCH017; bad config
  value (incl. `""`, `0s`, `none`) = SQLETCH318 — never a silent
  "no deadline". The directive comment stays in the skeleton, so
  editing it re-keys oracle entries; the config default re-keys nothing.
- Literal spelling `N*time.Unit` (largest exact unit) — pinned by
  `TestDurationLiteral`.
- Driver errors are returned UNCHANGED (owner decision 2026-10-02; a
  `runtime.CtxErr` normalization was reverted — doc 17 keeps the
  driver boundary, normalization can't be complete, and `ctx.Err()`
  would misattribute racing errors). Expiry per driver, pinned in
  `TestQueryTimeout*` (doc 23 §5): pgx default → DeadlineExceeded +
  conn CLOSED (use pgxpool); pgx `CancelRequestContextWatcherHandler`
  → `*PgError` 57014, conn SURVIVES; MySQL → DeadlineExceeded; SQLite
  → `sqlite3.INTERRUPT` and NOT the ctx error (asserted both ways so a
  driver upgrade is noticed). Portable check: `ctx.Err() != nil`.

## Known decisions: line endings (audit F11/F12, design 01 §1)

- Owner decision 2026-10-21: lexer profiles end line comments where
  their ENGINE does — PostgreSQL at `\n` or `\r`, MySQL/TiDB and
  SQLite/rqlite ONLY at `\n`. MySQL `--` opens a comment before
  `\t`–`\r`/space/EOF (server and TiDB agree); bytes they disagree on
  (other control bytes, 0x7F, 0x85, 0xA0) are a lex error — fail closed.
- A lone CR (not followed by LF) outside strings/quoted identifiers is
  SQLETCH024 on EVERY dialect (`fileScan.checkLoneCR`); CRLF stays
  legal. This replaced the 2026-08 "CR ends comments so CR-only files
  scan" behavior — a policy conjunct after `-- note<CR>` was live SQL
  to the weaver/Enforce but comment text to the engine. Never make a
  profile end a comment anywhere its engine does not.

## Known decisions: @nullable directive (doc 25)

- Owner decisions 2026-10-14: `-- @nullable <column>: true|false` is the
  in-template spelling of a sqletch.yaml `overrides` entry (separate
  directive, NOT an `@column` extension — types vs nullability). The
  same (query, column) in both places is SQLETCH319 EVEN WHEN THEY
  AGREE (one declaration per column, no precedence rule). `overrides`
  stays, not deprecated.
- Malformed / non-boolean / repeated-column = SQLETCH018 (records
  nothing; first stands). Directive dead/ambiguous columns reuse
  SQLETCH312/313 (warnings) at the directive span, computed in
  `cli.resolvedChecks` (so the LSP shows them); config hygiene stays in
  pipeline.Run at the config path. SQLETCH319 is catalog-free and runs
  in BOTH pipeline.Run and OfflineChecker (`nullOverrideConflictDiags`).
- `cli.effectiveNullOverrides` is the one merge seam; `nullability`
  takes `map[string]Verdict` and adopts it verbatim, so `explain` names
  the source. A forced verdict is an author ASSERTION (outside the
  soundness argument, like the config); a wrong `false` fails loudly
  at scan time on every driver — pinned in `TestNullableDirective*`
  (devdb). Never let it narrow anything but the named result column
  (param nullability, doc 20, is untouched).

## Known decisions: runtime EXPLAIN (doc 22)

- Owner decisions 2026-10-02: explicit `Explain<Query>(…, opts
  runtime.ExplainOptions) (runtime.Plan, error)` per query (no
  auto-explain hook); text|JSON closed choice; ANALYZE supported;
  always generated (no knob). Not in `Querier` (mock compatibility).
- `codegen.writePreamble` is the ONE writer of shape-key derivation,
  composition and bind resolution for BOTH the query method and its
  Explain sibling — that is the byte-identity guarantee for
  `Plan.SQL`. Never fork it; `TestGenerate_ExplainPreambleIdentity`
  pins it per preamble kind.
- The EXPLAIN prefix is a constant from `runtime.ExplainStatement`'s
  closed table — never caller text. ANALYZE wraps EVERY statement (not
  just DML; a SELECT can call side-effecting functions) in a
  rolled-back tx, a savepoint inside a caller's tx (`pgx.Tx` and
  `*sql.Tx`: the statements of `runtime.ExplainSavepoint`, rollback
  then release); no tx ⇒ `ErrExplainNoTx`. The savepoint name is new
  per call (reserved prefix `sqletch_explain_` + 32 random hex digits):
  MySQL REPLACES a savepoint whose name is set again and PostgreSQL
  hides the older one, so never emit a fixed name, never build one
  from caller text, and never use pgx `Tx.Begin` on a caller's
  `pgx.Tx` (its `sp_<n>` savepoint stays set after the rollback).
  SQLite: ANALYZE ⇒ `ErrExplainUnsupported` before any DB work.
- Every ANALYZE scope ends through `runtime.ExplainRollback` (design 22
  §6.2): the rollback runs under `WithTimeout(WithoutCancel(ctx),
  runtime.ExplainRollbackTimeout)` (30s), called on the CALLER's
  goroutine and waited for — never run a caller's `pgx.Tx`/`*sql.Tx`
  rollback on another goroutine (a `pgx.Tx` allows no concurrent
  calls, and the caller rolls back next). Only sqletch's OWN
  database/sql transaction, whose `sql.Tx.Rollback` takes no context,
  goes through `runtime.ExplainDetachedRollback` and can be left
  running at the deadline (`ErrExplainRollbackAbandoned` beside
  `ErrExplainRollback`; wrap it nowhere else). A rollback that fails or
  times out is ALWAYS reported as `ErrExplainRollback`, joined with
  the EXPLAIN's error when there is one. Never go back to reporting it
  only when the EXPLAIN succeeded: inside a caller's transaction the
  caller would commit the explained statement. A successful rollback
  leaves the driver's error unchanged. `sql.ErrTxDone` is NOT exempt:
  it does not say whether a caller's `*sql.Tx` was committed or rolled
  back. sqletch's own database/sql transaction is begun through
  `runtime.ExplainOwnTx`, under a context the call's cancellation does
  not end once `BeginTx` has returned: database/sql would otherwise
  roll it back itself and drop the rollback's error. Never begin it
  under the call's context. Both sentinels
  are no pre-SQL rejections: no observer event, no otel label.
- `codegen.Options.Explain` must be set for StyleQuestion (MySQL and
  SQLite share it); zero is only inferred as PostgreSQL for
  StyleDollar. `opts` is reserved in `argIdent`; `explain`/`explainTx`
  in `queriesMethodNames`; `Foo`+`ExplainFoo` queries ⇒ SQLETCH310.
- MySQL 8.4 server behaviors are passed through, not second-guessed:
  TREE prints `<not executable by iterator executor>` for single-table
  UPDATE/DELETE; `EXPLAIN ANALYZE FORMAT=JSON` is ERROR 1235 by default.

## Known decisions: generated-code currency (design 07 §2.1)

- Owner decision 2026-12-29: `check` (and `--exhaustive`) compares the
  files `generate` would write with the files on disk: SQLETCH323, an
  ERROR, once per out-of-date, missing or leftover `*.gen.go` file, at
  that file. A policy added to sqletch.yaml without a re-run of
  `generate` used to leave unscoped code under a green check. A project
  that never generated fails; tests that only want "the pipeline, no
  writes" generate first.
- `cli.staleGenerated` reads the SAME `codegen.Generate` result the
  write loop in `pipeline.Run` uses: never produce the compared bytes
  another way, and keep it in step with `removeStaleGenerated`
  (in a target's directory, leftovers are reported
  exactly where generate sweeps). Byte equality
  of whole files, no normalization.
- Generated files in directories of no target are SQLETCH323 too
  (`cli.leftoverPackages`); `generate` only warns and never deletes them.
  Every generated file starts with `codegen.Header`, which the search
  looks for.
- Containment (SQLETCH306): a path that does not resolve is refused
  unless it is absent (`config.resolveExistingPrefix`). Derived output
  goes only through `cli.openDerivedRoot`; a new write in `pipeline.Run`
  goes after `createOutputDirs`.
- Read-only, no database: a warm check stays offline. Reported only
  when no target has an error. The LSP does not run it.

## Known decisions: MySQL sql_mode check (design 06 §2.1, 04 §2.3)

- sqletch reads MySQL statements under the default `sql_mode`.
  `runtime.MySQLParseModes` is the CLOSED list of modes that change the
  parse: ANSI_QUOTES, NO_BACKSLASH_ESCAPES, PIPES_AS_CONCAT,
  HIGH_NOT_PRECEDENCE, IGNORE_SPACE, REAL_AS_FLOAT. A mode joins it
  when the server's lexer or parser reads the same bytes as another
  token, tree, function or type (REAL_AS_FLOAT: the type name REAL),
  shown by an executed statement whose result differs
  (`TestMySQLSQLModeChangesMeaning`, devdb, which also classifies every
  8.4 mode); modes that act after the parse (values, errors) stay
  out. Whole comma-separated names are matched, never substrings.
- Generated MySQL packages carry `(*Queries).CheckSQLMode(ctx)`
  (wraps `runtime.ErrMySQLSQLMode`). It is opt-in: never call it from
  `New` or a query method, never add it to `Querier`. It proves one
  session at one moment; the docs must not claim more (the pool rule is
  "sql_mode in the DSN + check at startup"). `CheckSQLMode` is in
  `queriesMethodNames` (SQLETCH307) for every dialect.
- The dev database is held to the same list: `devdb.acquireMySQL`
  refuses such a session before the reset AND after the schema
  statements, which run on the oracle's session
  (`*devdb.SQLModeError` → SQLETCH206 via `cli.sqlModeDiag`).

- SQLETCH208 covers further session settings (`devdb/session.go`): one
  joins the list only with an executed statement whose result differs.
  Never add `search_path`.
- `devdb.dialMySQL` is the one place that applies a MySQL DSN's transport
  settings. DSN errors never repeat the DSN.

## Known decisions: server_version_file (design 07 §1.1)

- Owner decision 2026-12-11: `server_version_file` reads the version
  from a project file, exclusive with `server_version` (SQLETCH301).
  Not `${VAR}` expansion: the value comes from the repository, never the
  environment. The file must stay inside the project (absolute / `..` /
  symlink escape = SQLETCH306 ERROR, absolute included); 256-byte cap;
  surrounding ASCII whitespace trimmed.
- `config.resolveServerVersion` is the one place both keys settle into
  `Config.ServerVersion`; nothing downstream reads `ServerVersionFile`,
  so the fingerprint, image tag and version pin see the resolved value
  (`TestServerVersionFile_SameCacheAsLiteral` pins the cache identity).
- Both sources are held to the image-tag alphabet (1-64 ASCII
  `[A-Za-z0-9._-]`, alphanumeric first, SQLETCH301): the value is
  spliced into the container image reference.

## Known decisions: dev-database container exposure (design 04 §2.2)

- Containers sqletch starts publish their ports on 127.0.0.1 and get a
  random password per container (128 bits, hex); `devdb/container.go`
  is the one place for both. Never bring back a fixed password in
  production code; a test helper may keep one only with the
  `devdb.LoopbackPublish` customizer.
- The loopback binding applies only when testcontainers' own
  `DaemonHost` is `localhost` or a loopback address. Any other host
  (remote daemon, docker-in-docker) keeps all interfaces: a loopback
  port there is unreachable from the sqletch process. Do not bind
  unconditionally.
- The password must not reach an error, a diagnostic, the cache or
  generated code (`TestDevContainer_PasswordNeverPrinted`); never wrap
  a container DSN into an error text. Ryuk's port is testcontainers'
  and stays as it is (documented limit).

## Known decisions: PostgreSQL dev-database DSN policy (design 07, audit F4)

- Owner decision 2026-10-21 ("loopback only"): a user-supplied PG
  `database.dsn` is repo-controlled, but pgx completes it from the
  developer's environment. `postgres.DevConnConfig` is the ONE place it
  becomes a connection config (devdb.Acquire, before any dial):
  allow-listed keys only (host, port, dbname, user, password, sslmode,
  connect_timeout, application_name — via pgconn
  `ConnStringAllowedKeys`, before any file/network access) and exactly
  one host, else SQLETCH321 at the config path (`cli.acquireDiag`).
- Ambient passwords (PGPASSWORD/.pgpass/service file) only for a
  loopback effective host (localhost — ASCII case-insensitive only,
  `localhoſt` is remote — 127/8, ::1, unix socket — judged
  even when the host came from PGHOST). Elsewhere: only a non-empty
  DSN-stated password (a stated EMPTY one would be passfile-filled, so
  the value is re-read with passfile pinned to os.DevNull) plus forced
  `require_auth=scram-sha-256`. Never widen the allow-list without
  evidence the key reads no file, cannot redirect, cannot relax auth.
  The fake-server wire tests (`TestDevConnConfig_Wire*`) are the
  independent oracle; keep them.

## Known decisions: PostgreSQL enums (doc 26)

- Owner decisions 2026-10-15: an enum param/column maps to a generated
  named string type + one constant per label, declared once per package
  in `enums.gen.go` (D1); labels without distinct Go identifiers ⇒ type
  without constants + SQLETCH320 WARNING (D2); NO `Valid()` — the
  server (22P02) owns the value set, and `ADD VALUE` must work without
  regenerating (D3); arrays of enums (so PG `@in` on enums), domains,
  composites, enum `@param` hints stay SQLETCH311 (D5); same `typname`
  in two schemas = SQLETCH310 (D6).
- The oracle, not the catalog, carries the facts: `TypeRef.Ext`
  (schema, `typtype`, labels in `enumsortorder`) is set for EVERY
  user-defined OID (>= 16384) and no built-in — keyed on the OID range,
  never on TypeMap membership, so cold Describe bytes don't depend on
  the static table. Entry fields are omitempty: built-in-only entries
  (all MySQL/SQLite) are byte-identical to before.
- D4: an entry with a user-defined OID but no kind predates doc 26 and
  is a MISS (`postgres.StaleEntry` via `cli.loadOracleEntry`, the one
  committed oracle read for pipeline.Run AND the OfflineChecker) — never
  a FormatVersion bump, never a hit misread as SQLETCH311.
- Codegen resolves types ONLY through `queryGen.resolveType` (static
  TypeMap, then enum); never call `tm.GoType` directly at a new site.
  Enum names are claimed package-wide in `checkEnumNames`, including
  against @choose/@order-by constants (`pkgConsts`).
- Driver boundary pinned (`TestPgEnumDriverBoundary`): pgx falls back to
  the Go value's codec for an unregistered enum OID, through the
  underlying type of `type T string`.

## Known decisions: typed @order-by key chains (doc 27)

- Owner decisions 2026-12-28: each `@order-by` block also generates a
  key chain — `New<Q><P>Order()`, one `<Q><P>By<Key>` FUNCTION per
  key, `Keys()` — whose type has one `runtime.OrderKeyFree` /
  `OrderKeyUsed` argument per key, so a key selected twice does not
  compile. Additive: the `[]<Q><P>Key` params field, the constants and
  `runtime.OrderSeq` stay (run-time selections, and the authority).
- **Never turn the key functions into methods.** The compiler
  instantiates every method of an instantiated type; a method returning
  another instantiation makes it build all 2^n states of an n-key block
  (measured: 12 keys = 26s, 14 keys > 2min, for the generated package
  alone). `TestGenerate_OrderChainDeclarations` pins "`Keys` is the only
  method"; `TestGenerate_OrderChainMatchesSlice` builds a 64-key block
  under a deadline.
- The chain struct's zero-size first field (`_ [0]struct{ _ K0; … }`)
  is what makes each state a distinct underlying type. Without it
  `Order[Free, Free](chain)` converts a used key back to free. Keep it
  first (a trailing zero-size field pads the struct).
- The claim is judged by the Go toolchain
  (`TestGenerate_OrderChainDuplicateDoesNotCompile`, conversions
  included), not by reading the emitted text. Chain names are claimed with `claimType`; a name that is
  both a `@choose`/`@order-by` constant and a generated type/function
  is SQLETCH310 (cross-check in `codegen.Generate`).

## Known decisions: column encryption (doc 28)

- `encryption.columns` in sqletch.yaml, per table column, never per query:
  a forgotten annotation must not store plaintext. `internal/encryption`
  judges EVERY rendering (`Set.Check` in `cli.resolvedChecks`) and fails
  closed: a reference to an encrypted column that is not placed is
  SQLETCH137. `raw_queries` is the one way around; never add a second.
- A new SQL form is added to `dialect.ColumnFlows` and to the shared case
  tables (`dialecttest.ColumnFlowCases`, `cli.encryptionCases`) first. A
  facade reports only what the text proves; `WriteOther` is the safe answer.
- Inside a set operation never resolve a name with `Relations()`:
  `checker.read` counts every name that spells an encrypted column.
- **The `runtime.Record*` forms are stored data** (`TestRecordValueForms`):
  a changed form makes every stored value unreadable. The same holds for
  the order of `record`, the purpose and the key name.
- `runtime` must not import go-reseal (only `encryption.gen.go` and tests
  do), and a package without an encrypted value in its queries must
  regenerate byte-identically.
- Sealing lives in `writePreamble` (Explain binds the same values);
  opening runs after the last `Next`, because a key provider may need a
  connection of the same pool (`TestEncryptionRoundTrip*` use a pool of one).

## Known decisions: identifier comparison keys (design 01)

- Owner decision 2026-11-17 ("fail closed for both"): every engine-side
  name comparison goes through `dialect.IdentFolds` — `ColumnFold` and
  `RelationFolds` (may, must) — never a Go Unicode fold. MySQL columns
  use the server's utf8mb3_general_ci lower-case table
  (`mysql/identfold_table.go`, re-derived by the devdb
  `TestMySQLIdentFoldTableMatchesServer`; `SQLETCH_UPDATE_IDENTFOLD=1`
  rewrites it). MySQL relation names depend on lower_case_table_names
  (exact under 0, folded under 1/2), invisible offline: "may" = folded,
  "must" = exact. SQLite: ASCII-only for all keys. PostgreSQL: identity.
- Checks resolve through "may" (R3/R2 `byMay` is a MULTIMAP: a guard on
  ANY candidate must cover the reference — never collapse it back to
  one slot, that is how an unguarded `a` overwrote a guarded `A`);
  anything that SKIPS a check (subquery shadowing, doc-20 param
  nullability, the L005 `ColumnResolver`) uses "must". The native MySQL
  oracle accepts only what every lower_case_table_names runs: exact
  qualifiers, "may"-keyed alias uniqueness, server-fold columns.
- Policies too (doc 14 §11.10, 2026-11-19): `Policy.designates` and the
  hidden-read/overread counts key on "may" (`strings.EqualFold` missed
  MySQL `İTEMS` ≡ `items` under lower_case_table_names=1 — an unscoped
  read). Keywords are recognized with `dialect.ASCIIUpper` everywhere —
  never `strings.ToUpper` (`lımıt`/`offſet`/`caſe` are identifiers to
  every engine).
- Nullability too (design 05 §2b): `nullability.nameKeys` is the one
  place the analyzer compares names; the profile is a required argument
  of every entry point. Hazards (null extension, inheritance, poison,
  views, instance count, bare-name ambiguity) apply to EVERY table and
  CTE sharing the "may" key — never collapse them to one; grants
  (`presence.granted`, `instance.table`) and hiding a table behind a CTE
  need "must", and so does a visible CTE hiding a LATER one
  (`nameKeys.later`). Engine side: `TestNullabilityNameFold_*` (devdb; the
  lower_case_table_names=1 server always runs in its own container).
- Builtin function names (`TargetItem.FuncName`, the nullability
  whitelist key, 2026-11-19): PostgreSQL EXACT as parsed (quoted
  `"COUNT"` / unquoted `mİn` are user functions — lowering them narrowed
  NULL results on a real server), MySQL/SQLite `dialect.ASCIILower`
  (MySQL 8.4 matches builtins ASCII-only). Never TiDB's `FnName.L`.
- A builtin name grants only while no user function carries it (design
  05 §2b): on PostgreSQL `count(bigint)` beats `count("any")` for an
  unqualified call. The snapshot records the collisions
  (`cache.Catalog.ShadowedBuiltins`, omitempty: catalogs without one
  keep their bytes; `cache.NullabilityVersion` 2 says the snapshot looked) for the names in `dialect.NullabilityBuiltins`; a
  name added to `funcWhitelist`/`strictAggs` must be added there too
  (`TestNullabilityBuiltinsCoverEveryGrantingName`). MySQL needs no
  record (`TestMySQLStoredFunctionNeverShadowsBuiltin`). The snapshot
  finds user functions by `pg_proc.oid >= 16384`, never by schema (a
  superuser can create one in `pg_catalog`) and never by `prokind`.
- PostgreSQL reads `f(x)` as the field `x.f` when no function `f` takes
  a row `x` (`now(s)`, `max(b.p)` over a composite column): a
  `TargetItem.FieldCall` grants under a builtin name only over a catalog
  column of a built-in type (`instanceResolver.scalarColumn`); `count`
  takes "any" and is exempt. A name added to the whitelists needs the
  same question: which argument types does the builtin take?
- Type names (2026-11-21): `TypeByName` on all three dialects and SQLite
  `AffinityRef` (engine decltypes) fold with `dialect.ASCIILower` /
  `ASCIIUpper` — `İnt4`/`bİgint` are unknown types (SQLETCH311), and
  `ıntext` is TEXT affinity as in sqlite3AffinityType
  (`TestAffinityRef_MatchesEngine` uses the bundled engine as oracle).
  The perf lint's CTE-shadow check keys CTE names like the engine
  (`lint.cteNames`: PG unquoted ASCII-lowered / quoted exact, then the
  "may" relation key) — never `strings.EqualFold`.
- Whitespace and case outside the engines too (2026-11-21): type-hint /
  decltype trimming and splitting use `dialect.ASCIITrimSpace` /
  `ASCIIFields` (U+00A0 is an identifier byte to MySQL/SQLite, unknown to
  PG); `dialect.ASCIIEqualFold` for the PG DSN loopback check; the LSP
  header parser compares `Content-Length` over ASCII with OWS-only
  trimming. Go's Unicode case/space tables remain only where Go's own
  rules apply (generated Go identifiers in internal/codegen).

## Known v0.1 decisions and limits (documented, revisit deliberately)

- `EXPLAIN (GENERIC_PLAN)` requires PostgreSQL 16+.
- R3 resolves QUALIFIED column refs innermost-first: a qualifier
  introduced by an enclosing subquery scope (`dialect.ColRef.ScopeAliases`,
  populated by all three facades) shadows a same-named top-level
  relation, so its guard is not re-derived; a correlated qualified ref
  (qualifier absent from every enclosing subquery FROM) is still
  checked. UNqualified refs inside a subquery are judged by
  `resolver.outerCandidates`: SQLETCH115 only when nothing in the
  enclosing subqueries can define the name and every relation of the
  statement that can have it is an uncovered optional join.
  `TestReachableShapes_*` lets the engines judge the boundary cases: add
  a new form there first.
- R3 also judges references to a relation that name no column (design 03
  §6): the facades report `alias.*` (`ColRef.Star`) and the statement's
  own locking list (`ColRef.Relation`, PG and MySQL), and a bare name
  that is no catalog column is the relation's row where
  `dialect.RowReferences` says so (PostgreSQL only: SQLite reads `"o"`
  as a string). The engine reads a column first: a relation whose columns
  the catalog does not give (derived table, CTE, column alias list) and
  that is in every shape keeps the name unreported. An output alias takes
  a bare name from R3 ONLY at a position a facade reports
  (`Tree.OrderByNameLocs` / `GroupByNameLocs`: a statement-level item
  that is the name and nothing else): WHERE, HAVING, the select list and
  ORDER BY/GROUP BY expressions read the FROM clause on every engine.
  Never exempt by alias name alone, or by a clause-wide location. A
  relation of unknown columns suppresses the row reading only when it can
  define the name (`resolver.mayDefine`: not a derived table whose select
  list states other names, not the table function holding the reference)
  and is in every shape; a schema-qualified star in a subquery is the
  scope's only when `DeepTables` shows a further table of that name
  (`resolver.starInScope`: it passes by an alias of that spelling). Never report the row reading without that
  check (false SQLETCH115), and never drop the top-level `alias.*` skip
  (R2 owns it).
- Indeterminate-parameter detection covers SQLSTATE 42P18 and 42725;
  bare `SELECT $1` is NOT an error on modern PostgreSQL.
- The numeric OID maps to float64 (lossy, documented in typemap.go).
- Dev databases are disposable: schema application drops and recreates
  the public schema.
