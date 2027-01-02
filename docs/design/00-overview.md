# sqletch Design — 00: Overview

Status: implemented
Companion to: `../spec.md` (the concept/spec document; this
series is the implementation design). Where the two disagree,
`../spec.md` wins and this series must be updated.

## Reading order

| Doc | Implementation phase | Ships in |
|-----|----------------------|----------|
| 00-overview (this) | — | — |
| 01-template-scanner | P1: construct scanner + lexer profile | v0.1 |
| 02-rendering | P2: renderings, pg_query frontend, source maps, R1 | v0.1 |
| 03-structural-rules | P3: rules R2–R9, guard/scope analysis | v0.1 |
| 04-type-oracle | P4: dev DB, Describe oracle, catalog snapshot, cache | v0.1 |
| 05-nullability | P5: nullability analysis | v0.1 |
| 06-codegen-runtime | P6: code generation + runtime package | v0.1 |
| 07-cli-config | P7: CLI, configuration, diagnostics output | v0.1 |
| 08-later-phases | P8+: v0.2–v0.4 implementation deltas | v0.2+ |

The documents after 08 each cover one later subject:

| Doc | Subject |
|-----|---------|
| 09-embedded-oracle | PostgreSQL as WASM for the oracle (not shipped) |
| 10-lsp | language server |
| 11-editor-grammars | TextMate and tree-sitter grammars |
| 12-v1 | v1.0 stability audit |
| 13-go-source-input | templates in `//sqletch:query` consts |
| 14-policy-weaving | cross-query policies |
| 15-native-inference-oracle | MySQL oracle without a server |
| 16-http-scoped-executors | executors scoped by an HTTP request (proposed, not implemented) |
| 17-go-optional-adoption | `Option[T]` in generated code |
| 18-runtime-metrics | runtime observation and metrics |
| 19-multi-target-output | several output packages per config |
| 20-nullable-value-params | parameters that can be SQL NULL |
| 21-cache-layout | paths and pruning of the committed cache |
| 22-runtime-explain | `Explain<Query>` methods |
| 23-query-timeout | `-- @timeout` |
| 24-performance-lints | opt-in lints |
| 25-nullable-directive | `-- @nullable` |
| 26-postgres-enum-types | enums as Go types |
| 27-typed-order-by-chains | typed `@order-by` key chains |

Phases P1–P7 are ordered by dependency and each ends in a testable,
mergeable state. P1–P3 run without any database; P4 introduces the
oracle; P5–P7 complete the pipeline.

## Toolchain and dependencies

- Go ≥ 1.27.3, module `github.com/moznion/go-sqletch`.
- `github.com/pganalyze/pg_query_go/v6` — PostgreSQL parser (parse +
  scan/lexer APIs). Used by the postgres dialect driver only.
- `github.com/jackc/pgx/v5` — PostgreSQL protocol (Prepare/Describe
  gives `StatementDescription{ParamOIDs, Fields}`), and the driver
  interface generated PostgreSQL code binds against.
- `github.com/pingcap/tidb/pkg/parser` — MySQL parser;
  `github.com/go-mysql-org/go-mysql` — the MySQL oracle's connection;
  `github.com/go-sql-driver/mysql` — reading MySQL DSNs.
- `github.com/rqlite/sql` — SQLite parser;
  `github.com/ncruces/go-sqlite3` — SQLite in the sqletch process, run
  as WASM by `github.com/tetratelabs/wazero`.
- `github.com/testcontainers/testcontainers-go` — auto-managed dev DB
  (only when no DSN is configured).
- `github.com/spf13/cobra` — CLI subcommands.
- `github.com/goccy/go-yaml` — configuration.
- `github.com/moznion/go-optional` — `Option[T]`, SQL NULL in
  generated code.
- No ORM, no code-generation frameworks; generated Go is written
  as text and formatted with `go/format`.

## Repository layout (implementation view)

```
cmd/sqletch/            main; wires cobra commands to internal/cli
internal/
    cli/                command implementations (generate/check/explain/…)
    config/             sqletch.yaml schema, loading, validation, targets
    pathpat/            query-file patterns (`**`, captures)
    gosrc/              template text from `//sqletch:query` consts
    template/           P1: scanner, construct grammar, fragment model
    ast/                P2: rendering, source maps, dialect-AST view
    rules/              P3: R1–R9 checks (R1 lives here but runs in P2's
                        pipeline position; see 02/03)
    policy/             cross-query policies: weaving and enforcement
    lint/               opt-in performance lints
    shape/              shape keys, enumeration
    dialect/            driver interfaces (LexerProfile, Frontend, Oracle,
                        TypeMap) and optional per-dialect ones
        postgres/       pg_query frontend + pgx Describe oracle
        mysql/          TiDB parser frontend + prepare oracle, native oracle
        sqlite/         rqlite/sql frontend + in-process oracle
    devdb/              dev-DB lifecycle (DSN passthrough / container)
    cache/              committed oracle+catalog cache
    nullability/        P5: skeleton-based propagation
    codegen/            P6: Go emission
    diagnostics/        Diagnostic type, codes, rendering
    lsp/                language server
    corpus/             recorded oracle results, replayed in tests
    e2e/                real-database test suites
runtime/                public package imported by generated code
editors/                TextMate and tree-sitter grammars
examples/               one sample project per dialect (also used in CI)
docs/design/            this series
```

Package dependency direction (arrows = imports):

```
cli → config, gosrc, template, ast, rules, policy, lint, shape, cache,
      devdb, nullability, codegen, lsp, diagnostics, runtime,
      dialect, dialect/{postgres,mysql,sqlite}
codegen → shape, template, runtime, diagnostics, dialect (interfaces)
lint → rules, ast, template, diagnostics, cache, dialect (interfaces)
rules, policy → ast, template, diagnostics, cache (catalog model),
                dialect (interfaces)
nullability → ast, template, cache, dialect (interfaces)
shape → ast, template
ast → template, dialect (interfaces)
template → dialect (interfaces), diagnostics
gosrc → diagnostics
dialect → cache (catalog model)
runtime → (stdlib only; see 06)
```

`internal/dialect` defines interfaces; `postgres`, `mysql` and `sqlite`
below it implement them. Nothing outside `dialect/postgres`
may import pg_query or pgx directly (enforced by a depguard lint rule),
except `internal/devdb`, which opens the dev-database connection it
hands to that driver, tests, which use pgx as an independent client,
and generated code, which binds pgx per the driver choice.

## Core data model (shared vocabulary)

Defined in `internal/template` and `internal/shape`; used everywhere.

```go
// Positions are byte offsets into the original template file.
// (Implementation note: Span lives in internal/diagnostics so every
// package can attach spans to diagnostics without import cycles.)
type Span struct{ File string; Start, End int }

type Annotation int // One, MaybeOne, Many, Exec, ExecRows

type QueryFile struct {
    Path    string
    Queries []*QueryTemplate
}

type QueryTemplate struct {
    Name       string
    Annotation Annotation
    Items      []Item            // document order
    ParamOrder []string          // first-appearance order
    Params     map[string]*Param // by template name (snake_case)
    GuardAtoms []GuardAtom       // GuardAtoms[i] has bit i
    // … directives, INSERT guards, weave offsets
}

// Item is a sum type: *Skeleton | *IfPresent (also @when) | *Choose |
// *OrderBy | *InExpr | *FilterTree
type Skeleton struct {
    Text string // verbatim bytes, params still :name
    Span Span
}

type IfPresent struct {
    Guards []GuardAtom
    Sep    Sep         // lifted separator: SepNone|SepAnd|SepComma
    Body   string      // verbatim bytes, separator removed
    Slot   Slot        // from the clause position: SlotWhereConjunct|…
    Span   Span
}

type Choose struct {
    Param   string
    Cases   []ChooseCase // declaration order
    Default *ChooseCase  // nil = required parameter
    Slot    Slot         // SlotOrderBy|SlotGroupBy|SlotProjExpr
    Span    Span
}

type ChooseCase struct{ Name, Body string; Span Span }

// GuardAtom is a presence atom (@if-present, Op == "") or a value atom
// (@when, Op "=" or "!=").
type GuardAtom struct {
    Param string
    Op    string
    Value string // the literal, unquoted
    Kind  ValueKind
}

type Param struct {
    Name        string
    Occurrences []Occurrence // every :name bind
    Optional    bool         // per R9 classification (P3)
    GuardBit    int          // -1 unless this param is a guard
}
```

```go
// internal/shape
type Key struct {
    Guards  uint64    // bit i = guard with GuardBit i active
    Choices []uint8   // one ordinal per Choose, document order
    Orders  [][]uint8 // one key sequence per OrderBy
    Ins     []uint8   // one arity per InExpr (not on PostgreSQL)
}
// Canonical encoding (for logs and debugging):
// "g=<hex>[;c=<n0>,<n1>,...][;o=...][;n=...]" — stable,
// human-readable. runtime.ShapeKey adds ";t=" for a filter tree.
```

Hard limit: ≤ 64 guard atoms per query (`Guards uint64`). Exceeding it
is compile error `SQLETCH010` (nobody sane has 65 independent optional
fragments in one query; revisit if proven wrong).

## Pipeline

```
config load
  → for each query file: P1 scan → QueryTemplate (slots, R5)
  → P3 catalog-free rules (R6, R7, R9)
  → policy weaving (14)
  → P2 render the verified set; parse via frontend;
       build source maps; R1 node-completeness checks
  → P4 oracle: catalog snapshot + Describe per rendering (cache-aware)
  → P3 catalog-dependent rules (R2, R3), policy enforcement,
       type agreement (P1)
  → P5 nullability
  → P6 codegen → gofmt → write
```

Note the P3/P4 interleave: rule checks that need the catalog (star
expansion, reference resolution) run after the oracle phase even though
they are "phase 3" deliverables. The `rules` package exposes two entry
points, `CheckLexical(...)` and `CheckResolved(...)`, so the pipeline
ordering is explicit in code.

`check` runs the same pipeline without writing generated code: it
compares what codegen produces with the files on disk (07 §2.1), and
still writes cache misses. Offline operation: if
every oracle lookup hits the cache, P4 never opens a connection.

## Cross-cutting conventions

**Diagnostics.** Every user-facing error is a
`diagnostics.Diagnostic{Code, Span, Message, Hint}`. Codes are stable
(`SQLETCH0xx` lexical/structural, `SQLETCH1xx` rules, `SQLETCH2xx`
oracle, `SQLETCH3xx` codegen/config). Messages must state the rule
*and its rationale*; `Hint` carries the compliant rewrite. Rendering
(source excerpt with caret) lives in `diagnostics` and is used by all
commands. Never return bare `fmt.Errorf` for user mistakes; reserve Go
errors for environmental failures (I/O, connection).

**Determinism.** Byte-identical inputs must produce byte-identical
outputs everywhere: renderings, cache files (canonical JSON: sorted
keys, no timestamps), generated Go (stable iteration order — never
range over maps without sorting), composed SQL. The CLI E2E test
runs `generate` twice and compares the output.

**Premises P1/P2 ownership.** P2 (verbatim fragments + fixed
connective vocabulary) is implemented once in `internal/ast/render.go`
and mirrored in `runtime/runtime.go`; `TestComposeConformance`
(`internal/codegen`) asserts the two produce identical bytes for
identical shape selections — "what is verified is byte-wise what is
composed" is enforced by test, not by convention. P1 (pinned parameter
types) is owned by codegen + runtime binding (06).

**Testing.** Each phase doc defines acceptance criteria;
`../development/testing.md` is the policy. Templates and expected
outcomes stand in the test files. The property test (enumerate shapes →
PREPARE + EXPLAIN each) grows with every construct.
