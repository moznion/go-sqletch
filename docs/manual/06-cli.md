# CLI reference

Global flags: `--config sqletch.yaml` (path), `--json` (diagnostics as
JSON lines on stderr), `--version` (print the version and exit).

| Command | What it does |
| --- | --- |
| `sqletch generate` | Full pipeline: scan → rules → oracle (cache-aware) → nullability → emit Go into each target's `output.path`. Unchanged files keep their mtime; `*.gen.go` files the run did not write are removed. |
| `sqletch check` | Everything except writing output. `--exhaustive` first compares the committed cache with the dev database — the catalog with a fresh snapshot, every committed entry the run uses with a fresh describe — and reports a difference as SQLETCH205 without rewriting anything; it then prepares AND plans **every enumerable shape** against the dev database and compares its parameter and column types with the verified ones (the compositional-verification claim, checked mechanically; needs the database), up to `verification.max_shapes` per query — a query reaching more fails (SQLETCH304) rather than being verified partway. |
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

An offline run trusts the committed cache: `check` and `generate`
compare a cache file's keys (schema fingerprint, rendered SQL), not the
rest of its content. `check --exhaustive` is the command that compares
the content with the database (SQLETCH205), so run it in a CI lane that
has a database when cache files can change without a `generate` — a
hand edit or a merge conflict resolved by hand.
