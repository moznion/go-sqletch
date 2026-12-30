# CLI reference

Global flags: `--config sqletch.yaml` (path), `--json` (diagnostics as
JSON lines on stderr), `--version` (print the version and exit).

| Command | What it does |
| --- | --- |
| `sqletch generate` | Full pipeline: scan → rules → oracle (cache-aware) → nullability → emit Go into each target's `output.path`. Unchanged files keep their mtime; `*.gen.go` files the run did not write are removed. |
| `sqletch check` | Everything except writing output. `--exhaustive` additionally prepares AND plans **every enumerable shape** against the dev database and compares its parameter and column types with the verified ones (the compositional-verification claim, checked mechanically; needs the database), up to `verification.max_shapes` per query — a query reaching more fails (SQLETCH304) rather than being verified partway. |
| `sqletch explain` | Per-query summary: guard bits, cases, shape count, parameter and column types, [policy coverage](12-policies.md) (woven / opted out with reason), maximal SQL (reads the data written by the last generate; a name defined in several targets prints once per target, under a `# target <path>` heading). `--enumerate` prints every shape's SQL (cap 4096). `--analyze` runs the dialect's plan explainer on every shape against the dev database (cap 64). `--max-shapes N` raises either cap; stopping at one is SQLETCH304 — a warning under `--enumerate`, an error (exit 1) under `--analyze`. |
| `sqletch fmt` | Canonicalizes construct layout and inserts missing `TRUE` anchors. Skeleton SQL is preserved byte-for-byte; fmt∘fmt = fmt. `--check` lists files that would change (exit 1) instead of writing. |
| `sqletch lsp` | The language server over stdio ([editors](09-editors.md)). Strictly offline. |
| `sqletch version` | Prints the version — the same line as `sqletch --version`. Build-time `-ldflags="-X main.version=…"` wins; otherwise it comes from the module build info, so `go install …@vX.Y.Z` reports the right version with no release tooling. |

`generate` and `check` also take `--lint`: run the
[performance lints](14-performance-lints.md) (`SQLETCHLnnn` warnings)
for this invocation, overriding `lint:` in sqletch.yaml; `--lint=false`
turns them off. Lint findings are warnings and never change the exit
code.

`generate` and `check` also take `--allow-server-drift`: accept a
committed cache generated against a different server version than the
one this run connects to, downgrading SQLETCH203 to a warning. See
[server environment drift](05-config.md#server-environment-drift).

## Exit codes

| Code | Meaning |
| --- | --- |
| 0 | Success. |
| 1 | Diagnostics — something in YOUR files (templates, config) needs fixing. |
| 2 | Environment — database unreachable, version mismatch, unreadable files. Fix the surroundings, not the templates. |

The split is deliberate for CI: a red `1` is a review comment, a red
`2` is an infrastructure page.

## Offline behavior

`generate` and `check` print their cache posture:

```
sqletch: 6 queries ok (oracle cache: 10 hits, 0 misses; offline: yes)
```

`offline: yes` means no database was contacted — guaranteed when the
committed cache covers every rendering and the schema fingerprint
matches. `check --exhaustive` and `explain --analyze` always need the
database.

On PostgreSQL, `generate` also connects once when the committed
`catalog.json` was written by a sqletch release that read the schema
snapshot under older nullability rules (its `nullability` version is
lower than the current one, or absent). The schema did not change, but
a column the old snapshot calls `NOT NULL` may be nullable under the
current rules, so the run takes the snapshot again and rewrites the
cache and the generated code. Commit the result; the next run is
offline. `check` keeps running offline on such a cache and does not
report it, so run `generate` after upgrading sqletch.
