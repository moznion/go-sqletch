# sqletch Design — 10: LSP Server (v0.4 editor support)

The editor-support milestone from 08 §"Editor support (LSP)":
a language server that wraps `check` incrementally so template
mistakes surface as you type, with the same `SQLETCHnnn` diagnostics
the CLI prints. (Doc 09 is reserved for the embedded-oracle spike
outcome; this doc takes the next number.)

## 1. Goals and non-goals

Goals:

- **Diagnostics on open/change/save** for template files, produced by
  the same scanner/rules/oracle-cache machinery as `sqletch check` —
  never a reimplementation, so LSP and CLI can not disagree.
- **Strictly offline**: the server NEVER opens a database connection
  or starts a container. Oracle-dependent checks (R3 resolution, type
  agreement, `@param` hint validation) run only when the committed
  cache already holds the catalog and every rendering of the query;
  otherwise they are silently skipped for that query. This is the
  editor-latency version of the cache contract in 04 §4: a cold cache
  degrades coverage, never correctness of what IS reported.
- **Incremental**: per-file scan/lexical/R1 results are memoized by
  content hash; an edit re-analyzes one file, cross-file checks
  (duplicate query names) recompute from memoized scans. The committed
  catalog is memoized too, behind a cheap stat signature of the schema
  files plus the catalog file: an unchanged keystroke no longer
  re-globs, re-reads, and re-hashes every schema file (nor re-parses
  the catalog JSON). A schema edit or a `generate` run (which rewrites
  the catalog) invalidates the memo, and a cold→warm cache transition
  is detected because the catalog file appears; the per-query oracle
  `Desc`s are still read fresh each check, so nothing goes stale. (The
  per-query catalog-dependent pass itself is deliberately still
  recomputed every check: memoizing it correctly would have to track
  every oracle-entry file, and a stale diagnostic is worse than the
  recompute cost — revisit if profiling shows it dominating.)
- **Go-to-definition for parameters** (spec: "go-to-definition for
  params/predicates"): a `:param` occurrence jumps to its
  `-- @param name: type` annotation when present, else to the
  parameter's first occurrence; the annotation jumps to the first
  occurrence. Predicates (`@predicate name:`) are themselves the
  definition sites and have no in-template references (they are
  referenced from Go code), so nothing to resolve there; cross-language
  navigation is out of scope.

Non-goals (deliberate, revisit with their own doc sections):

- No completion, hover, rename, formatting-on-save (fmt exists as a
  CLI; wiring it to `textDocument/formatting` is a later mechanical
  addition).
- No codegen-phase diagnostics (SQLETCH310 name collisions, and the
  SQLETCH311 of a database type without a Go type): those need resolved
  param/column types for every query and are inherently generate-time;
  the CLI reports them. The SQLETCH311 of a missing or unknown type
  annotation is part of phase 3 (§4).
- No nullability analysis (it feeds codegen, produces no diagnostics).
- No watching of schema/config files (`workspace/didChangeWatchedFiles`).
  The schema files and the cache are looked at in every check cycle, so an
  external `sqletch generate` run is picked up on the next edit without a
  server restart. The config is loaded once at startup; a change to it
  needs a restart.
- The tree-sitter/TextMate grammars from 08 are a separate deliverable
  (no Go code); not part of this doc.

## 2. Placement

```
internal/lsp     protocol layer: JSON-RPC 2.0 framing (stdio), LSP
                 types subset, UTF-16 position mapping, server loop,
                 definition provider. Imports diagnostics + template;
                 otherwise stdlib only — no new module dependencies.
internal/cli     the analysis seam: OfflineChecker (this doc §4) —
                 the offline prefix of pipeline.Run, factored for
                 per-file memoization. cli.LSP(...) glues config
                 loading + OfflineChecker + lsp.Serve.
cmd/sqletch      `sqletch lsp` — cobra wiring only, stdio transport.
```

Dependency direction: `cli → lsp` (cli constructs the server and
injects the checker as an `lsp.Workspace` implementation). `lsp` never
imports dialect drivers directly; per-dialect dispatch stays in cli's
`driver` table.

## 3. Protocol subset

JSON-RPC 2.0 over stdio with `Content-Length` framing (the only
mandatory header; unknown headers are skipped). Hand-rolled in
`internal/lsp/jsonrpc.go` — the message vocabulary is small enough
that a dependency is not worth its transitive weight.

`Content-Length` sizes an allocation from a number the peer chose, so
it is bounded (`maxContentLength`, 64 MiB — far above any document an
editor sends, far below a size that threatens the process). Over the
bound is a framing error; unbounded, a malformed frame is an
out-of-memory abort, which takes the server down with nothing to
report. The header block itself carries the same risk one step
earlier — a peer that never sends the terminating newline would grow
the read buffer without limit — so it is bounded too
(`maxHeaderBytes`, 8 KiB, and `maxHeaderLines`, 64); real LSP headers are
two short lines, and over either bound is the same clean framing
error.

Inbound bodies and params decode with `encoding/json/v2` (still
stdlib): duplicate members and invalid UTF-8 are rejected, and member
names match case-sensitively, as JSON-RPC requires. Outbound
marshaling stays on the v1 API so the wire output is byte-unchanged.
A body that fails to decode inside an intact `Content-Length` frame
is answered with a spec-mandated `-32700` Parse Error (null id) and
the server keeps reading — only transport and framing failures tear
the connection down (exit 1).

Handled methods:

| method | behavior |
| --- | --- |
| `initialize` | capabilities: full-document sync, `definitionProvider`, `positionEncoding: "utf-16"` |
| `initialized` | if config loading failed at startup, send one `window/showMessage` (Error) with the rendered diagnostics (§6) |
| `textDocument/didOpen` | overlay content, run check cycle, publish |
| `textDocument/didChange` | full sync (`TextDocumentSyncKind.Full`); same |
| `textDocument/didSave` | re-run (cache/catalog may have changed on disk) |
| `textDocument/didClose` | drop overlay and, if the document was tracked, re-run, clear diagnostics for the closed doc if it left the workspace |
| `textDocument/definition` | §5 |
| `shutdown` / `exit` | LSP lifecycle; `exit` returns from Serve (exit code 0 after shutdown, 1 otherwise) |
| `$/cancelRequest`, `$/setTrace` | ignored (all responses are fast) |
| other requests | `MethodNotFound` error response |
| other notifications | ignored |

The session's state decides first (`server.accepts`, in front of the
table above). Before the `initialize` request a request is answered with
`-32002` (server not initialized); after `shutdown`, and for a second
`initialize`, with `-32600` (invalid request). A notification in those
states is dropped, so nothing is analyzed outside a session. `exit` ends
the process in every state. The start-up message is sent for the first
`initialized` only. Within the session the document messages are taken
as they come: a second `didOpen` replaces the text, a `didChange` of an
unopened document tracks it, and a `didClose` of an untracked document
runs no check.

Two message shapes are dropped rather than answered, since replying
would be malformed: a **response-shaped** message (no `method`, an `id`
— a reply to a request, but this server issues none) and a **request
method sent as a notification** (e.g. `textDocument/definition` with no
`id`). Replying to a notification is illegal, and an error response
whose `id` member is omitted (the field is `omitempty`) is not a valid
JSON-RPC message — so both are ignored.

Two more bounds: past `maxOpenDocuments` (4096) a newly opened document is
not tracked and its content on disk is checked instead, and one publish
carries at most `maxPublishedDiagnostics` (2000) diagnostics per file. A
panic while a message is handled is logged with its stack; a request is
then answered with `-32603`, and the server keeps running.

Requests are answered in arrival order on a single goroutine: every
operation is an in-memory recompute over a small workspace, so
concurrency buys nothing and ordering bugs cost correctness
(determinism convention).

Positions: LSP `Position` is (line, UTF-16 code unit); spans are byte
offsets. `internal/lsp/position.go` builds a per-content line index
and converts both directions; multibyte (CJK + surrogate pairs) is
covered by tests per the adversarial-input convention. Span `End` is
exclusive and clamped to the file; a zero-length or out-of-range span
renders as a one-character range (mirrors `RenderExcerpt`'s caret
fallback).

## 4. The offline checker (cli seam)

```go
type OfflineChecker struct { /* cfg, driver, per-path memo */ }
func NewOfflineChecker(cfg config.Config) *OfflineChecker

type WorkspaceCheck struct {
    Diags   map[string][]diagnostics.Diagnostic // abs path → sorted diags
    Files   map[string]*template.QueryFile      // abs path → scan result
    Sources map[string][]byte                   // content actually analyzed
}
func (c *OfflineChecker) Check(overlay map[string][]byte) (WorkspaceCheck, error)
```

One `Check` call is one consistent snapshot; the server runs it per
didOpen/didChange/didSave/didClose and publishes per file. The file
set is every resolved target's files (`cfg.ResolveTargets()`, design
19 — the same seam the pipeline resolves through) ∪ overlay keys (an
open unsaved buffer participates even before it matches a pattern on
disk). Overlay content wins over disk. The resolution is memoized
against the stat signature of every directory its walk consulted plus
the config file, so a keystroke never re-walks a `**` subtree.

The glob and overlay sides are deduped by **symlink-resolved identity**,
not by string equality: a file reached one way as `/tmp/ws/q.sql` (an
editor opened under a symlinked workspace root) and the other as
`/private/tmp/ws/q.sql` (the glob's resolved spelling) is one file, and
counting it twice would flag every query as a false duplicate and check
the stale disk copy instead of the buffer. Resolution keys the dedup
only; each path keeps its own spelling for reading and for the published
diagnostic URI (an editor matches diagnostics to the document by the URI
it opened, so the server must never rewrite it). `uriToPath` cleans the
URI path (so `..`/`//` spellings collapse) but does not resolve it.

An **unreadable** glob-matched file (permission denied, a broken
symlink) degrades to a per-file `SQLETCH308` diagnostic on that file and
the rest of the workspace still checks — one bad file must not abort the
snapshot and freeze every file's diagnostics for the session. (The
one-shot `generate`/`check` pipeline still fails hard on such a file;
only the long-lived server degrades.) The `Check` error return is thus
retained only for the interface and is currently always nil.

Phases, mirroring pipeline.Run's order:

1. **Per file, memoized by SHA-256 of content**: `ScanFile`, then per
   query `cli.scanChecks`, the sequence the pipeline runs too:
   `CheckLexical`, policy weaving, `ast.Renderings`, `CheckR1` and, when
   the config turns them on, the lints. The memo also keeps the woven
   query and its renderings for phase 3. Scan errors that abort rendering
   for a query keep the scan diagnostics only (same short-circuit as
   the pipeline).
2. **Workspace**: duplicate query names (`SQLETCH004`), first
   definition wins in sorted-path order — same ordering the pipeline
   gets from the resolution, so the CLI and the LSP flag the same
   duplicate. The scope is the TARGET, not the workspace (design 19
   §4): two generated packages may each define `GetUser`, and a buffer
   belonging to no target is its own scope. Overlay-only paths sort in
   the same collation. A column whose nullability both the template and
   the config declare is `SQLETCH319` here. Resolution diagnostics
   (SQLETCH301/306/314/315/316) publish against the config file, like
   the policy ones (SQLETCH303).
3. **Oracle-cached, per query, only if phases 1–2 left no errors for
   that file**: recompute the schema fingerprint from disk, load the
   catalog. Two findings concern the whole workspace: a policy's unknown
   table (`SQLETCH136`, at the config file) and a catalog of an older
   nullability record (`SQLETCH207`, at `catalog.json`). Then, for a query
   whose every rendering hits the oracle cache, run `cli.resolvedChecks`,
   shared with the pipeline: `CheckResolved` (parsing the maximal
   rendering through the dialect frontend — in-process, offline), policy
   enforcement, Tier 1 type agreement/param resolution, `@param` hint
   validation, Tier 2 missing-annotation checks. Any cache miss ⇒ skip the
   query's phase-3 checks entirely (partial oracle data could produce
   half-true agreement diagnostics).

Determinism: `Diags` per file are `diagnostics.Sort`ed; map iteration
never leaks into output (the server publishes per-URI, and tests
compare per-file slices).

## 5. Definition provider

Hit-testing uses the memoized scan of the requested file (no extra
parse). Given the byte offset of the cursor:

- inside a bind `Occurrence` of param `p` → `TypeHints[p].Span` if the
  query has an annotation for `p`, else `p`'s first occurrence;
- inside `TypeHints[p].Span` (the `-- @param` line) → `p`'s first
  occurrence;
- anything else → `null` (no error).

Spans of guard-list names inside construct headers
(`@if-present(a, b)`) are not recorded by the scanner (GuardAtom
carries no span); adding them is a scanner-model change and is
deferred until a feature actually needs sub-header navigation.

## 6. Startup and degraded mode

`sqletch lsp` honors the global `--config`. Config load failures
(any diagnostic of `config.Load`) do not kill the server (clients
auto-restart in a loop and the user gets no message): the server starts,
answers `initialize`, reports the config diagnostics once via
`window/showMessage` after `initialized`, and then answers every request
with empty results until restarted. A panic while the config loads or its
policies are compiled (`cli.openWorkspace`) ends in the same degraded
mode, with the stack on stderr.
An unreadable glob-matched file mid-session no longer freezes the
snapshot: it surfaces as a per-file `SQLETCH308` diagnostic (§4) while
the rest of the workspace keeps checking. Genuine transport/framing
failures still tear the connection down (exit 1) and are logged to
stderr.

## 7. Testing

- Framing: round-trip, multi-header parse, missing Content-Length,
  oversized Content-Length (and a 1 MiB body that must still pass),
  EOF mid-message.
- Positions: offset↔UTF-16 both directions over ASCII, CJK, emoji
  (surrogate pair), CRLF; out-of-range clamps.
- Server: in-memory duplex pipe, scripted client. Lifecycle
  (initialize → capabilities; shutdown/exit codes); didOpen with a
  broken template → `publishDiagnostics` carrying the `SQLETCHnnn`
  code and the expected range; didChange fixing it → empty publish;
  definition round-trips (occurrence → hint, hint → first occurrence,
  miss → null). Server tests run against the real OfflineChecker over
  a temp project (postgres profile; scanner/R1 only — no DB).
- OfflineChecker: cold cache reports scanner/lexical/R1 and duplicate
  names but no 1xx resolution/2xx agreement diagnostics; a warm cache
  (catalog + oracle entries written through `internal/cache.Store`)
  enables phase 3 and reports a resolution error; overlay content
  overrides disk; memoization observed via a scan counter hook is NOT
  asserted (implementation detail) — only snapshot equivalence.
- OfflineChecker, against a *real* cache (`-tags devdb`): the unit
  tests above hand-build the catalog and the `Desc`s, so they cannot
  catch the checker and the pipeline drifting apart in how they read
  what a real server wrote. `TestLSPWarmCacheAgreesWithPipeline` runs a
  cold `cli.Run` against a live PostgreSQL, then points the
  OfflineChecker at the resulting committed cache with an unreachable
  DSN, and asserts the two produce the **same diagnostic codes** on the
  same workspace — the executable form of "`resolvedChecks` is the
  single shared catalog-dependent pass; extend it, don't fork it". It
  then evicts one oracle entry and asserts the query's catalog-
  dependent pass is skipped wholesale (all-or-nothing).
