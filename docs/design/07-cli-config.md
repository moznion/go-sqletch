# sqletch Design — 07: CLI, Configuration, Diagnostics Output (Phase P7)

Deliverable: `cmd/sqletch`, `internal/cli`, `internal/config`,
diagnostics rendering — the v0.1 user surface. After this phase v0.1
is feature-complete and releasable.

Prerequisites: P1–P6.

## 1. Configuration (`sqletch.yaml`)

```yaml
version: 1
dialect: postgres            # required: postgres | mysql | sqlite
server_version: "16.4"       # required; cache-key + container tag + pin
# server_version_file: .pg-version  # or the same, read from a file (§1.1)
database:
  # dsn: postgres://…        # optional, LITERAL only (no ${VAR} expansion);
                             # PG: allow-listed keys, one host, ambient
                             # passwords only for loopback (DSN policy below)
                             # empty = auto-managed disposable container.
                             # SQLite: a FILE PATH, resolved against the
                             # config dir like every other path; a
                             # relative "file:…" URI too (":memory:" and
                             # absolute or in-memory URIs pass through)
  # oracle: native           # server (default) | native (MySQL, design 15)
schema:
  files:                     # required
    - db/migrations/*.sql    # ordered by sorted path
targets:                     # one entry per generated package;
  - queries:                 # captures fan one entry out (design 19)
      - queries/**/*.sql
    output:
      package: gen
      path: internal/gen
cache:
  path: .sqletch/cache       # committed to VCS
overrides:                   # per-query escape hatches
  - query: SearchUsers
    column: status
    nullable: true
static_expansion:            # design 08
  queries: [SearchUsers]
  max_shapes: 256            # default
verification:
  max_shapes: 4096           # default (§2)
filter_tree_caps:
  max_nodes: 32              # default
  max_depth: 8               # default
query_timeout:
  default: 5s                # design 23; absent = no default deadline
lint: false                  # design 24
policies: []                 # design 14
```

(`overrides` entries may instead be written in the template as
`-- @nullable column: true|false` directives — design 25.)

`internal/config.Load` performs strict decoding (unknown keys and
duplicate keys are `SQLETCH300`; goccy/go-yaml with
`DisallowUnknownField` — migrated off the archived gopkg.in/yaml.v3,
2026-08) and validation (`SQLETCH301`: mutually exclusive/required
combinations named in the message). Config values are **literal**:
there is deliberately no `${VAR}` environment expansion (removed
2026-08 as a secret-exfiltration / SSRF vector — a cloned repo could
otherwise splice the caller's environment, including secrets, into
`database.dsn` and point it at an attacker host). An empty
`database.dsn` means an auto-managed disposable container/temp file,
NOT "take the DSN from the environment". An operator who wants
environment-supplied settings writes a minimal DSN and lets the
driver fill the keys it omits (on PostgreSQL `dsn: "dbname=dev"` takes
PGHOST/PGPORT/PGUSER/… from the shell — subject to the DSN policy
below), or templates the config file outside sqletch.

### 1.1 `server_version_file` (owner decision 2026-12-11)

Several configs in one repository (one per output component, sharing a
schema) and the repository's other tooling (compose file, test
containers) often must pin the SAME engine version; with only the
literal key, that value is copied into every config. `server_version_file`
names a file holding it instead. This is NOT a return of `${VAR}`
expansion: the value still comes from the repository, never from the
caller's environment, and the read is fenced so a cloned repository
cannot point it elsewhere.

- Exactly one of `server_version` / `server_version_file` (both or
  neither: SQLETCH301). No precedence rule — one declaration per value.
- Path: config-relative and INSIDE the project directory. Absolute,
  `..`-escaping, or symlink-escaping paths are SQLETCH306 errors (the
  write-path policy applied to this read; absolute is an error here,
  not a warning, because no workflow needs it).
- Content: at most 256 bytes; surrounding ASCII whitespace (space, tab,
  CR, LF) is trimmed. Unreadable/oversized: SQLETCH301.
- After `Load`, `Config.ServerVersion` holds the value whichever key
  gave it, and it is the only field downstream code reads. The
  fingerprint therefore sees the resolved version: a file holding
  `16.4` keys the cache exactly like `server_version: "16.4"`.
- Both sources are held to the image-tag alphabet: 1-64 ASCII
  `[A-Za-z0-9._-]`, first byte alphanumeric (SQLETCH301). The value is
  spliced into `postgres:<v>-alpine` / `mysql:<v>`, and a space, `:`,
  `@` or `/` would select a different image, not a different tag.
  This also tightened the literal key, which was unchecked before.
- The LSP loads the config once at startup, like the literal key; a
  changed version file is picked up by restarting the server.

### Dev-database DSN policy (PostgreSQL; security audit F4, owner decision 2026-10-21 "loopback only")

`database.dsn` is repo-controlled, but pgx fills every key it omits
from the *running developer's* environment (PGPASSWORD, PGPASSFILE /
`~/.pgpass`, PGSERVICE / `~/.pg_service.conf`, client TLS files),
honours `passfile`/`service`/`servicefile`/`sslkey`/`sslcert` keys in
the DSN itself, offers one password to every host of a multi-host
DSN, and by default answers a cleartext-password request. Removing
`${VAR}` expansion did not close this: `dsn:
postgres://attacker.example/x` still shipped PGPASSWORD to the
attacker. `postgres.DevConnConfig` (internal/dialect/postgres/devdsn.go
— the only package allowed to import pgx/pgconn) is the one place a
user-supplied PostgreSQL DSN becomes a connection config, used by
`devdb.Acquire` before anything is dialed:

1. **Allow-listed keys only** (`pgconn.ParseConfigOptions.ConnStringAllowedKeys`,
   checked before pgx touches the filesystem or the network): `host`,
   `port`, `dbname`, `user`, `password`, `sslmode` (with the URI
   `ssl=true` alias), `connect_timeout`, `application_name`. Anything
   else — `passfile`, `service`, `servicefile`, `sslkey`, `sslcert`,
   `sslrootcert`, `sslpassword`, `hostaddr`, `require_auth`,
   `target_session_attrs`, arbitrary runtime parameters — is
   **SQLETCH321**. Additions need evidence the key reads no file,
   cannot redirect the connection and cannot relax authentication.
2. **Exactly one host/port** (the effective one, after environment
   defaults): a host list is **SQLETCH321**. The plaintext retry of the
   same host that `sslmode=prefer` adds is not a second host.
3. **Loopback host** (`localhost`, 127.0.0.0/8, `::1`, a unix-socket
   directory): libpq's ordinary behavior — an ambient password from
   PGPASSWORD/`.pgpass`/a service file is used. `localhost` is matched
   ASCII-case-insensitively ONLY (2026-11-21): `strings.EqualFold` folds
   the long s, so `localhoſt` used to pass as loopback although the
   pure-Go resolver sends it to DNS.
4. **Any other host** (judged on the effective host, even when it came
   from PGHOST — the rule is about where the password goes): only a
   password the DSN itself states, non-empty, is used; anything ambient
   is discarded (and a resulting connect failure says so). A stated
   *empty* password does not count — pgx would fill it from the
   passfile — so the stated value is read from a re-parse with the
   passfile pinned to the null device. `require_auth=scram-sha-256` is
   forced, so cleartext and MD5 requests are refused and trust auth is
   refused too.

Two kinds of refusal repeat no part of `database.dsn`, on PostgreSQL or
MySQL, other than a key that sqletch knows: a DSN that does not parse,
and one that this policy refuses. Both drivers quote the text they cannot
read, which in a malformed DSN can be the password, and pgx masks only
the spellings it recognizes. A DSN that does not parse is reported by the
setting at fault (`postgres.DSNParseError`) or by the expected form; a
refused key is named only when it is a known one
(`postgres.knownDSNKeys`), because an unquoted password with a blank and
a `=` reads as a key. A failed connection is another matter: its error is
the driver's or the server's and can name the host, the user and the
database.

Ambient settings that are not credentials (PGUSER, PGSSLMODE, a client
certificate from `~/.postgresql`, which proves possession without
disclosing the key) still apply. sqletch's own container DSN is not
repo-controlled and bypasses the policy. MySQL DSNs are outside this
decision: neither MySQL client sqletch uses (go-mysql for the dev
database, go-sql-driver in generated code) completes a DSN from the
environment or a password file.

`cache.path` and each target's `output.path` drive every write sqletch
performs, so they are validated (`SQLETCH306`) — at `Load` for a
`$`-free path, and at resolution for one built from a capture, which
is the first moment the written path exists (design 19 §4): a **relative** path escaping
the project directory via `..` is an **error** (a committed relative
path climbing out of the repo is the clone-and-run write-redirection
vector); in-tree relative paths are unaffected. An **absolute**
`output.path`, or one that starts with a path separator (which Go does
not call absolute on Windows), is an **error** too, also one inside the
project, with a capture in it, or absolute only because a leading
capture matched no directory: the committed config names it, not the
person who runs sqletch. An absolute `cache.path` only **warns**. Symlinks are
followed for this judgement, and only a component that does not exist is
taken as one the run will create. A component that exists and cannot be
resolved — a dangling link, a loop, a link the system would open but
whose resolved path is too long, a name with a NUL byte — is the same
**error**: a dangling link starts to lead outside as soon as the run
creates a directory it passes through. The rule covers the files read
through `schema.files`, `targets[].queries` and `server_version_file`
too, except that a dangling link matched by a pattern is no escape: it
leads to no file, so reading it fails (`SQLETCH308` in the editor).
Combined with the symlink-safe writes in design 04 §3, this closes the
arbitrary-overwrite surface for an untrusted cloned repository.

A SQLite `database.dsn` names a file the engine creates and opens, so
its relative forms are held to the same check (an absolute path is
accepted without a warning; `:memory:` is not a path). A plain path is
checked as `<config dir>/<path>` and handed to the engine as an absolute
path: the engine reads a path that starts with `file:` as a URI, and
`./file:..%2Fx.db` joined to a relative config directory would start so.
A `file:` URI is
classified by `config.ParseSQLiteFileURI`, which both `Load` (the
check) and `cli.sqliteDSNPath` (the path handed to the engine) use: a
relative path component is checked as `<config dir>/<path>` and opened
as `file:///<absolute path>`, rebuilt from the absolute form of the
config directory so the URI never carries an authority. A URI that
cannot be proven to name that path — an authority other than
`localhost`, an undecodable percent-escape, an encoded NUL (the engine
ends the file name there) — is `SQLETCH306` and is never opened.

The derived `explain/<target-slug>/<query>.json` tree (next to the
cache) is written through an `os.Root` anchored at the project
directory (or at the cache's parent for an absolute, out-of-project
`cache.path`), and every existing component of the destination
directory is `Lstat`ed first: a symlink anywhere on that path — even
one pointing back inside the project — refuses the write with a
`SQLETCH306` **error** rather than following it (security finding F5:
a committed `.sqletch/explain/r -> /` plus `output.path:
r/home/runner/.docker` would otherwise atomically replace a file
outside the repository). `cli.explainWriter` is that seam.

Every match of a `schema.files` pattern is held to the same boundary, for
reading. `Config.ExpandGlobs` first judges the pattern's text: when the
components before the first wildcard name a place that is neither inside
nor above the project directory, the pattern is refused with `SQLETCH306`
and never looked up, because listing a path can already contact another
host (a UNC path on Windows, an automounted directory). It then refuses
each match outside the project directory the same way, symlinks followed,
and returns the cleaned path that it checked. The list is sorted by path,
whatever the order of the patterns, and a path matched twice is in it
once. Both are settled on the paths as the patterns spell them, before
they are cleaned, because both are part of the schema fingerprint.

A config change that affects the cache keys (dialect, server_version,
schema) invalidates the cache through the fingerprint.

## 2. Commands

```
sqletch generate [--lint] [--allow-server-drift] [--allow-destructive]
sqletch check    [--exhaustive] [--lint] [--allow-server-drift]
                 [--allow-destructive]
sqletch explain  [query-name…] [--enumerate | --analyze] [--max-shapes N]
                 [--allow-destructive]
sqletch fmt      [--check]
sqletch lsp
sqletch version
```

`--config` (default `sqletch.yaml`) and `--json` (§3) are global flags.

**generate** — full pipeline (00 §Pipeline), writes generated package
+ explain data + cache updates. Exit 0 only if zero diagnostics of
severity error. Designed for `//go:generate sqletch generate`.

**check** — pipeline minus codegen writes (codegen still runs
in-memory to catch `SQLETCH3xx`, and its result is compared with the
files on disk, §2.1). Offline iff all cache lookups hit; a miss is
described on the dev database and written to the cache. The summary line
of both commands ends with `(oracle cache: n hits, n misses; offline:
yes|no)`, so CI logs show when a database was needed. `--exhaustive`:
compare the committed cache with the database (`SQLETCH205`, design 04
§4.1), then, after normal checks,
enumerate every query's shapes (config `verification.max_shapes`,
default 4096; exceeding it is `SQLETCH304` and leaves that query
unverified, with the key named in the hint), Describe+EXPLAIN each
against the dev DB and compare its types with the verification
renderings' (design 04 §6) — always requires the DB by definition.

### 2.1 Generated-code currency (`SQLETCH323`)

A passing `check` states that the generated code on disk is the code
that was verified. Without that, a template, schema or config change
that nobody followed with `generate` — a policy added to
`sqletch.yaml` — leaves the old, unscoped code in place while CI is
green.

`check` and `check --exhaustive` therefore compare, per target, the
files `codegen.Generate` returns with the target's output directory
and report one `SQLETCH323` error per file, at the file's path, with
the hint ``run `sqletch generate` ``:

| On disk | In the run's output | Result |
| --- | --- | --- |
| same bytes | present | nothing |
| different bytes | present | `SQLETCH323` (out of date) |
| absent | present | `SQLETCH323` (missing) |
| a `*.gen.go` file | absent | `SQLETCH323` (left over) |
| a generated file in a directory of no target | — | `SQLETCH323` (left over, see below) |
| any other file, any directory | absent | nothing |

Rules:

- **A catalog of an older nullability record is not a basis.** Plain
  `check` reports `SQLETCH207` for it and does not compare (design 04
  §3): bytes computed from that catalog equal the files written from it.
- **One producer.** The compared bytes are the map `generate` writes
  in the same place of `pipeline.Run`; the mode only decides between
  writing and comparing (`cli.staleGenerated` is the read-only
  counterpart of the write loop and `removeStaleGenerated`). Generated
  output is deterministic, so the comparison is byte equality of whole
  files.
- **Every file of a target**: query files, `db.gen.go`,
  `querier.gen.go`, `enums.gen.go`, `policy.gen.go` and whatever else
  codegen emits. The derived trees under `.sqletch/explain` and
  `.sqletch/expanded` are not compared: they are not committed.
- **Leftovers follow the sweep.** In a target's directory, a `*.gen.go`
  file is left over exactly where `generate` would remove it.
- **Missing counts.** A project that has never run `generate` has
  every file missing and fails.
- **After everything else.** The comparison is reported only when the
  run has no error in any target: a run that cannot produce the bytes
  reports why, and nothing more.
- **Read-only and offline.** It reads files and nothing else; a run
  whose cache lookups all hit still opens no database.
- The language server does not run it.

**Packages of no target.** A target that is removed, moved, or matches no
template any more leaves its package behind. The package compiles on with
the SQL of its last run, without a policy added later. `check` reports
each of its files as a `SQLETCH323` error. `generate` reports the same
as a warning and deletes nothing: it removes files in the directories of
its current targets only.

No list of former outputs is kept. `cli.leftoverPackages` walks the
project directory for `*.gen.go` files whose first line is sqletch's
header and whose directory no current target writes into.

- **Several configs.** A `*.yaml` or `*.yml` file found on the walk whose
  top level has the keys `dialect` and `targets` is another sqletch config
  (`config.IsConfig`). The config decoder decides this, so keys from a
  YAML merge (`<<`) count. Its targets are resolved, and their
  directories are not left over. When such a config cannot be loaded or
  resolved, or a YAML file cannot be read, the run warns at that file and
  reports no package of no target. The warning gives the diagnostic's code
  only, because its text can quote a file that the other config names. The
  other configs are read only when there is a file in question.
- **Configs above the project.** When a file is still in question, the
  `*.yaml` and `*.yml` files that lie directly in the directories above the
  project count the same way, up to the directory with `.git` (without
  one, up to the root of the filesystem). One that cannot be read is
  passed over: nothing says that it is a sqletch config.
- **Not searched:** hidden directories, `vendor`, `node_modules`,
  `testdata`, the cache directory, directories with a `go.mod` or a
  `sqletch.yaml` of their own, directories whose name is not valid UTF-8,
  anything behind a symlink, and what the user has no permission to read.
- **Bounds.** A YAML file larger than a config may be (256 KiB) is no
  config. Above 200,000 files and directories the search stops with a
  warning. A directory is listed whole before its entries are counted. All
  reads go through an `os.Root` of the project directory, except that
  another config is loaded like the run's own, and that the YAML files
  above the project are read where they lie.
- **Not found:** leftovers in the places above, and files whose name or
  first line was changed.
- **Found by mistake:**
  - The output of a config that this search does not see: one whose name
    does not end in `.yaml` or `.yml`, or one elsewhere in the repository
    (beside the project, not above it).
  - The output of a config with a syntax error that is written in flow
    style on one line (`{dialect: …, targets: …`).
  - A copy of generated files kept elsewhere in the project, for example
    as a fixture. Keep it under `testdata` or a hidden directory, or
    outside the project.

The **verification rendering set** every check builds up front (the
maximal rendering plus one per additional `@choose` ordinal, per
`@order-by` `@default`, per `@in` on expanding dialects, and per
`@filter-tree`, and the interactions of 02 §1) is bounded by the same `verification.max_shapes`
before it is materialised: each rendering is a full copy of the query,
so a template with thousands of `@choose` cases over a large skeleton
would otherwise exhaust memory in `scanChecks` — the shared seam for
both `pipeline.Run` and the LSP — before any cap downstream had a say.
`ast.RenderingCount` projects the count without rendering and stops
counting soon after the budget; over budget
is `SQLETCH302` (a plain error diagnostic, so the LSP degrades rather
than crashing) and the renderings are never built. The rendering count
never exceeds the shape space, so a template inside the verification
budget is never refused here.

The cap is a **config key, not a flag**, because it decides whether a
CI gate passes: the verification budget must be identical on every
machine that runs the check, not a property of who typed the command.
That is the same line `--max-shapes` sits on the other side of — it
only governs how much `explain` shows you right now, and builds
nothing. A query that outgrows the budget fails the check with the key
named in the hint, so raising it is a deliberate, reviewable edit to
`sqletch.yaml`; per-query shapes must stay verifiable, so the cap
exists to stop one query stalling the run, not to bound what may be
verified. (Earlier drafts of this doc called the key `explain_cap`.
That name was never implemented, and it was wrong twice over: it
belongs to `check`, not `explain`, and the quantity it caps is the one
`static_expansion.max_shapes` already names.)

**explain** — renders from `.sqletch/explain/<target-slug>/*.json`: per
query, its guards (param → bit), choose blocks/cases, shape count, param
and column types with nullability, maximal SQL. No DB, no recompilation.
`--enumerate` prints the SQL of every shape, and `--analyze` plans every
shape on the dev database.

`--analyze` checks everything that needs no database first: the targets,
the policies, whether every named query exists, and for every selected query
the same catalog-free sequence `generate` and `check` run
(`cli.scanChecks`). Any error there ends the command before the database
is acquired, because acquiring it resets its schema. `--enumerate`
connects to nothing and still prints the shapes of a query whose policy
could not be woven.

In every mode, a name on the command line that no query has ends the
command with exit 1 before anything is printed; the message lists the
missing names (`cli.allNamesFound`). Under `--enumerate` and `--analyze`,
the errors found in the named queries that do exist are reported with it:
policies that cannot be woven, and for `--analyze` those of
`cli.scanChecks`. A template that does not scan and a defective policy set
(`SQLETCH303`) end the command earlier, with exit 1 as well, and the
missing names are then not listed. `explain` without a flag looks for the
names in the data of the last `generate`.

Both enumerating modes are capped — `--enumerate` at 4096 shapes,
`--analyze` at 64 (it plans each shape against the DB) — and
`--max-shapes N` overrides either. Hitting a cap is **SQLETCH304, on
stderr through the diagnostic channel**, never an SQL comment on
stdout: stdout is the shape stream, and `explain > shapes.sql` must
stay clean. SQLETCH304 is the one code for "shape enumeration stopped
at its cap" wherever it happens — `check --exhaustive` reports the same
code against `verification.max_shapes`. Only the cap's owner and the
severity differ, and both are in the message.

The severity splits by what the mode claims. `--enumerate` is
inspection — it offered to print shapes, so a cap is a *warning* and
the exit code stays 0. `--analyze` reads as planner coverage over the
shape space, so a cap is an *error* (exit 1): `shape.Enumerate` walks
guard bitmasks in ascending order, so truncation does not yield a
smaller sample but a biased one — the high guard bits are never planned
at all, and "every shape plans acceptably" was never established. Other
queries are still analyzed before the command exits, so one oversized
query does not hide the rest.

Exit codes: 0 ok, 1 diagnostics reported (an unreadable config,
`SQLETCH300`, included), 2 environment failure (DB unreachable, template
or schema files unreadable, cache write failure) or an unknown command
or flag. CI can
distinguish "your SQL is wrong" from "infra flaked". A `server_version`
pin that does not match the connected engine is on the *diagnostic*
side of that line — it is a mistake in `sqletch.yaml`, so it surfaces
as SQLETCH200 against the config file (exit 1), not as an environment
failure.

## 3. Diagnostics rendering

Single renderer in `internal/diagnostics`:

```
queries/users.sql:12:7: error[SQLETCH115]: "organization_id" resolves to
column "ou.organization_id" of the optional join guarded by
`organization_id` (queries/users.sql:6), but this predicate is not
guarded by it.
   |
12 |   AND organization_id = :organization_id
   |       ^^^^^^^^^^^^^^^
help: move this predicate inside @if-present(organization_id)
```

- Format: `file:line:col` (computed from byte offset + a lazily built
  line index), stable code, message, source excerpt with caret span,
  `help:` from the Hint field.
- Text that sqletch did not write (file names, template lines, database
  errors, query plans, SQL, the strings of the committed explain data)
  can hold characters that a terminal obeys. `internal/diagnostics/terminal.go`
  is the one place that makes them visible, as `\x1b` or `\u202e`: the
  C0 and C1 controls, DEL, the line and paragraph separators, the
  bidirectional controls and bytes that are not UTF-8. `EscapeLine` is
  for a name, `EscapeText` for text with lines of its own, such as SQL
  (LF, CRLF and tabs stay), and `EscapeMessage` for messages and errors:
  their further lines start with `    | `. A CI runner reads commands
  from the same output, so the first character of these is escaped too
  (`\x3a`, `\x23`): a `::` that only blanks precede in the output line,
  and `##[` and `##vso[` anywhere. `EscapeText` leaves a `::` that no
  second one follows in the line, such as a cast. SQL is printed through
  `cli.printedSQL`: where code outside strings, quoted names and comments
  looks like such a command (a line that starts with
  `::text::bigint`), an empty comment `/**/` is put in front instead, so
  that the shape stream stays executable. A form feed or vertical tab
  there separates tokens and is printed as a space. What opens a comment
  stays as well: of MySQL's `##[note]` the second `#` is escaped, and a
  form feed right behind `--` is a space. Inside a string the escape
  changes the value, as it does for a control character. Everything else is
  shown as it is. The diagnostics renderer and every print of foreign
  text in `internal/cli/commands.go` use these functions, whether or not
  the output is a terminal. The caret is placed by the escaped text and
  covers whole characters, also for a span that begins or ends inside
  one.
  `TestTerminalOutput_IsEscaped` holds one case per output path.
- `--json` (a persistent root flag; earlier drafts of this doc called
  it `--format json`) emits one JSON object per line per diagnostic for
  editor/CI integration — this is also the LSP's data source, so it
  ships in v0.1. The key set is exactly `code`, `severity`, `file`,
  `line`, `col`, `message`, `hint`; `col` counts **bytes**, unlike the
  excerpt renderer's rune-aligned caret and the LSP's UTF-16 code
  units. The characters that the text output writes visibly are `\u`
  escapes here (`diagnostics.EscapeJSON`, the same definition of the
  set), so the decoded strings are the original text. It is a machine
  contract: `internal/cli/jsondiag_test.go` pins
  the key set field for field, so any change breaks a test rather than
  a downstream editor. `generate` and `check` honour the flag through
  both `PrintDiags` and `printBare`; `explain` does not take it.
- Diagnostics sorted by (file, offset, code) for stable output.

## 4. Command wiring rules

`cmd/sqletch/main.go` contains cobra boilerplate only; each command is
a function in `internal/cli` that takes the config path, its options and
the output writers and returns the exit code — fully testable without
process spawning. The output has no colors.

## 5. Example project (`examples/`)

One small project per dialect (`postgres`, `mysql`, `sqlite`): a schema,
templates, `sqletch.yaml`, the committed cache and generated code, and a
`main.go` that calls the generated API. They serve as living
documentation and as a CI fixture: CI runs `check` on each and requires
it to stay offline.

## 6. Testing & acceptance criteria

- Config: golden valid/invalid fixtures → exact `SQLETCH30x`
  diagnostics; literal-value handling (a `${VAR}` in the DSN is NOT
  expanded — `TestLoad_NoEnvExpansion`); unknown-key strictness.
- CLI: table-driven command tests over `examples/` using the in-proc
  entry points; the `--json` key set and value semantics pinned in
  `jsondiag_test.go`, including the exit-code mapping for SQLETCH200
  (a bad `server_version` pin is exit 1, not exit 2).
- Renderer: golden text output incl. the multibyte-column caret case.
- Generated-code currency: `generated_stale_test.go` (each row of
  the §2.1 table, a config-only change, a policy added after
  `generate`, the skipped comparison after an error).
- E2E (`-tags devdb`): cold `generate` → commit cache → warm `check`
  offline → add a query → `check` is `SQLETCH323` until `generate`
  runs → mutate a query → `check` fails with the right code →
  `--exhaustive` over examples passes.
- Acceptance: a new user can clone `examples/`, run
  `go generate ./... && go test ./...` with only Docker present, and
  read every failure message without consulting source code. That
  sentence is the v0.1 release bar.
