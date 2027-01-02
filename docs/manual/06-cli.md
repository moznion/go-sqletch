# CLI reference

Global flags: `--config sqletch.yaml` (path), `--json` (diagnostics as
JSON lines on stderr; only `generate` and `check` follow it),
`--version` (print the version and exit).

| Command | What it does |
| --- | --- |
| `sqletch generate` | Full pipeline: scan → rules → oracle (cache-aware) → nullability → emit Go into each target's `output.path`. Unchanged files keep their mtime; `*.gen.go` files the run did not write are removed. |
| `sqletch check` | Everything except writing generated code, and a comparison of the generated files on disk with what `generate` would write ([below](#generated-code-must-be-current)). When the committed cache lacks an answer, it asks the dev database and adds the answer to the cache. `--exhaustive` first compares the committed cache with the dev database — the catalog with a fresh snapshot, every committed entry the run uses with a fresh describe — and reports a difference as SQLETCH205 without rewriting anything; it then prepares AND plans **every enumerable shape** against the dev database and compares its parameter and column types with the verified ones (the compositional-verification claim, checked mechanically; needs the database), up to `verification.max_shapes` per query — a query reaching more fails (SQLETCH304) rather than being verified partway. With `database.oracle: native` it needs no database, and no shape is planned ([dialects](04-dialects.md)). |
| `sqletch explain` | Per-query summary: guard bits, cases, shape count, parameter and column types, [policy coverage](12-policies.md) (woven / opted out with reason), maximal SQL (reads the data written by the last generate; a name defined in several targets prints once per target, under a `# target <path>` heading). `--enumerate` prints every shape's SQL (cap 4096). `--analyze` runs the dialect's plan explainer on every shape against the dev database (cap 64). It reports errors in the templates and policies before it connects to the database and resets it. When one of the names you pass does not exist, every mode prints no report, lists the missing names and exits 1, and `--analyze` leaves the database as it is. Errors in the queries that you named and that exist are shown with them; a template file that cannot be scanned or an invalid policy (SQLETCH303) is reported alone, so fix it first to see the missing names. `--max-shapes N` raises either cap; stopping at one is SQLETCH304 — a warning under `--enumerate`, an error (exit 1) under `--analyze`. |
| `sqletch fmt` | Canonicalizes construct layout and inserts missing `TRUE` anchors. Skeleton SQL is preserved byte-for-byte; fmt∘fmt = fmt. `--check` lists files that would change (exit 1) instead of writing. Templates in `.go` files are skipped. |
| `sqletch lsp` | The language server over stdio ([editors](09-editors.md)). Strictly offline. |
| `sqletch version` | Prints the version — the same line as `sqletch --version`. Build-time `-ldflags="-X main.version=…"` wins; otherwise it comes from the module build info, so `go install …@vX.Y.Z` reports the right version with no release tooling. |

Control characters and bidirectional controls in file names, SQL,
database errors and query plans are printed visibly (`\x1b`, `\u202e`),
also when the output goes to a file. So are the texts that a CI runner
takes for a command: a `::name::` at the start of a line is printed as
`\x3a:name::`, `##[` as `\x23#[`. In printed SQL, a line that starts with
two casts gets an empty comment in front (`/**/::text::bigint`) and can
still be executed. Under `--json` the same characters are JSON escapes
(`\u001b`, `\u202e`, `\u0023`), so a JSON parser returns the original
text.

`generate` and `check` also take `--lint`: run the
[performance lints](14-performance-lints.md) (`SQLETCHLnnn` warnings)
for this invocation, overriding `lint:` in sqletch.yaml; `--lint=false`
turns them off. Lint findings are warnings and never change the exit
code.

`generate` and `check` also take `--allow-server-drift`: accept a
committed cache generated against a different server version than the
one this run connects to, downgrading SQLETCH203 to a warning. See
[server environment drift](05-config.md#server-environment-drift).

`generate`, `check` and `explain --analyze` take `--allow-destructive`:
state that the database at your `database.dsn` is a disposable dev
database, so that sqletch may reset it. Without the flag, a run that
needs that database stops with SQLETCH204. See
[`database.dsn`](05-config.md#field-notes).

## Generated code must be current

`check` passes only when each target's output directory holds exactly
what `generate` writes for the current templates, schema and config.
It reports SQLETCH323 (an error, exit 1), once per file, for:

- a generated file whose content differs, byte for byte;
- a generated file that is missing — a project that has never run
  `generate` fails this way;
- a `*.gen.go` file that `generate` would remove (a deleted or renamed
  query's);
- a generated file in a directory that no target writes into any more (a
  removed or moved target's). `generate` warns about it and leaves it in
  place.

The fix for the first three is `sqletch generate`, then committing the
result. For the last one, delete the reported files, or restore the
target. Other files in that directory may still be in use. A
change that alters generated code without touching a template counts
too: a policy or `query_timeout.default` in `sqletch.yaml`, a schema
change, a new sqletch version.

A PostgreSQL `catalog.json` written under older nullability rules is
reported as SQLETCH207 instead (see [offline behavior](#offline-behavior)):
the fix is the same.

The search for packages of no target covers the project directory, except
hidden directories, `vendor`, `node_modules`, `testdata`, the cache,
directories with their own `go.mod` or `sqletch.yaml`, directories whose
name is not valid UTF-8, and links. With several configs in one project,
each one's output is recognised as long as the config's name ends in
`.yaml` or `.yml` and it lies inside the project directory, or directly
in a directory above it, up to the one with `.git`. When one of them is
broken, or a YAML file inside the project cannot be read, the run warns
and skips this search.
A config with a syntax error that is written in flow style on one line
(`{dialect: …, targets: …`) is not recognised, and its output is reported.
A copy of generated files kept elsewhere in the project, for example as a
fixture, is reported too: keep it under `testdata` or a hidden directory,
or outside the project.

The comparison reads files only and needs no database: with a complete
committed cache `check` stays offline. It runs after every other check
has passed; when the run has an error, only that error is reported.
Files that are not `*.gen.go` are never looked at, and in an output
directory outside the project only the files `generate` writes are
compared. The comparison is byte-exact, so the generated files must
reach CI as `generate` wrote them (no line-ending conversion on
checkout).

## Exit codes

| Code | Meaning |
| --- | --- |
| 0 | Success. |
| 1 | Diagnostics — something in YOUR files (templates, config) needs fixing. This includes a missing or unreadable `sqletch.yaml` (SQLETCH300), a server that does not match `server_version` (SQLETCH200), and server drift (SQLETCH203). |
| 2 | Environment — database unreachable, unreadable template or schema files, a `schema.files` pattern without a match, a cache or output file that cannot be written. Fix the surroundings, not the templates. An unknown command or flag also exits 2. |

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

On PostgreSQL, `generate` also connects once when the committed
`catalog.json` was written by a sqletch release that read the schema
snapshot under older nullability rules (its `nullability` version is
lower than the current one, or absent, or the catalog has no
`inheritance` record). The schema did not change, but
a column the old snapshot calls `NOT NULL` may be nullable under the
current rules, so the run takes the snapshot again and rewrites the
cache and the generated code. Commit the result; the next run is
offline. `check` and the editor do not connect for this: they report
such a catalog as SQLETCH207, one error at `catalog.json`, and
`check` reports nothing else for the run (the generated files on disk
were written from that catalog, so comparing them proves nothing).
`check --exhaustive` reports it as SQLETCH205 on `catalog.json`,
naming both versions. Run `generate` after upgrading sqletch.

With policies, `generate` connects once on every dialect when the
committed `catalog.json` was written by a release that recorded fewer
relations, or did not record which of them return rows of another (its
`inheritance` version is absent or lower than the current one). `check`
and the editor do not connect: they report SQLETCH134 for each query that
names a table no policy designates, and on SQLite SQLETCH125 for a plain
`INSERT` or `UPDATE` of a designated one. Without policies nothing reads the
record, and the committed cache stays in use.
