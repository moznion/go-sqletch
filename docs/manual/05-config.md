# sqletch.yaml reference

Strict decoding: unknown keys are errors (SQLETCH300). Values are
literal — there is **no** `${VAR}` environment expansion (it was
removed as a secret-exfiltration / SSRF vector: a cloned repo must not
be able to splice your environment into `database.dsn`). Relative
paths resolve against the file's directory.

```yaml
version: 1                     # required, must be 1
dialect: postgres              # required: postgres | mysql | sqlite
server_version: "16"           # required: pins the oracle AND keys the cache
# server_version_file: .postgres-version   # or: read it from a project file (exclusive)

database:
  # dsn: postgres://…          # optional, LITERAL (see below); empty = disposable

schema:
  files: [db/schema.sql]       # required: ordered globs of plain DDL

targets:                       # required: one entry per output package
  - queries: [queries/*.sql]   # required: patterns of template files;
                               # `.go` paths are read for //sqletch:query consts
    output:
      package: gen             # required: generated package name
      path: gen                # required: output directory

cache:
  path: .sqletch/cache         # default shown; COMMIT this directory

overrides:                     # per-column nullability overrides
  - query: SearchUsers
    column: nickname
    nullable: false

static_expansion:              # strict static expansion (opt-in per query)
  queries: [SearchUsers]
  max_shapes: 256              # default

verification:                  # budget for `check --exhaustive`
  max_shapes: 4096             # default

filter_tree_caps:              # @filter-tree limits, baked into generated code
  max_nodes: 32                # default
  max_depth: 8                 # default

query_timeout:                 # optional, baked into generated code
  default: 5s                  # deadline for methods without `-- @timeout`;
                               # absent = no default deadline

lint: false                    # default; true runs the SQLETCHLnnn performance
                               # lints (warnings); --lint / --lint=false override

policies:                      # cross-query policies (see the policies chapter)
  - name: tenant_scope
    tables: [orders]
    predicate: "{}.tenant_id = :tenant_id"
    param:
      name: tenant_id
      type: bigint             # required on MySQL/SQLite
    applies_to: [select, update, delete]   # default: all three
    require_annotation: false    # default; true demands @policy-apply/@policy-optout

encryption:                    # encrypted columns (see the encryption chapter)
  columns:
    - column: users.email      # [schema.]table.column
      purpose: account.email.v1
      key_name: pii
      record: [tenant_id, id]  # columns that identify the row
      type: string             # default; or bytes
  raw_queries: [RotateEmail]   # queries that see the stored bytes
```

## Field notes

- **`server_version`** does three jobs: selects the auto-managed dev
  database image, is validated against whatever DSN you point at
  (mismatch = SQLETCH200), and is part of the cache fingerprint — the
  oracle's answers are pinned to a version. The pin is a dotted
  prefix of the server's version (`"16"` matches 16.x, `"3.50"`
  matches 3.50.x). For a committed cache, pin the patch release
  (`"16.15"`, `"8.4.11"`): the dev image is `postgres:<pin>-alpine` /
  `mysql:<pin>`, so a major-only pin floats with the image tag and
  the next cache miss after an upstream patch release stops with
  SQLETCH203. Changing the pin re-keys the cache (one cold
  `generate`). The value must be a plain image-tag word: ASCII
  letters, digits, `.`, `_`, `-`, starting with a letter or digit,
  at most 64 bytes (SQLETCH301 otherwise).
- **`server_version_file`** gives the same value through a file, for
  repositories where several configs (or other tooling: a compose
  file, test containers) must pin one engine version. It is a
  project-relative path; the file holds the version alone, and
  surrounding whitespace (the trailing newline) is ignored. Exactly
  one of `server_version` and `server_version_file` may be set
  (SQLETCH301). The file must be inside the project directory —
  an absolute path, a `..` climb, or a symlink leading out is
  SQLETCH306 — and is capped at 256 bytes. The resolved version is
  what keys the cache, so moving from the literal to a file holding
  the same version re-keys nothing.
- **`lint`** opts the run into the [performance lints](14-performance-lints.md)
  (SQLETCHL001–L006). Off by default. `generate --lint` / `check
  --lint` turn them on for one run and `--lint=false` turns them off,
  whatever the file says. The editor (LSP) follows this key. Lints only
  add warnings: the key never changes renderings, the cache, or its
  fingerprint, and `-- @nolint` directives are validated (SQLETCH016)
  even when lints are off.
- **`database.dsn`** is per-dialect: a PostgreSQL URL, a go-sql-driver
  MySQL DSN, or a SQLite file path. It is a **literal** string — no
  `${VAR}` expansion — so to take settings from the environment, write
  a minimal DSN and let the driver fill what it omits (PostgreSQL:
  `dsn: "dbname=dev"` picks up `PGHOST`, `PGUSER`, … from your shell),
  or template the file before sqletch reads it. Empty means
  auto-managed: a disposable container (PostgreSQL/MySQL) or a temp
  file (SQLite) — never "use the environment".
  The container is reachable from your machine only: its ports are
  published on `127.0.0.1`, and its password is random per container
  and never printed. When the Docker daemon is not on your machine
  (`DOCKER_HOST=tcp://…`, sqletch itself running in a container,
  `TESTCONTAINERS_HOST_OVERRIDE`), the ports are published on all
  interfaces of the daemon's host, because a loopback port there could
  not be reached; the random password still applies. The cleanup
  container that testcontainers starts beside it (Ryuk) publishes its
  own port on all interfaces while sqletch runs. It holds no project
  data, but it asks for no password, and whoever reaches the port can
  make it remove containers, networks and volumes of your Docker daemon.
  `TESTCONTAINERS_RYUK_DISABLED=true` turns it off; a run that is killed
  then leaves its container behind.
  In the PostgreSQL container the schema files run as a superuser: they
  can run programs inside the container, and those can open outbound
  connections, to the internet for example. Any command that needs the
  database runs them, so read the schema files of a project you do not
  trust first.
  Because the DSN is committed with the repository while the driver
  would complete it from *your* environment, a PostgreSQL DSN is held
  to a policy (SQLETCH321): only the keys `host`, `port`, `dbname`,
  `user`, `password`, `sslmode`, `connect_timeout` and
  `application_name`, and exactly one host. A password you did not
  write into the DSN (`PGPASSWORD`, `~/.pgpass`, a service file) is used
  only when that host is loopback (`localhost`, `127.0.0.0/8`, `::1`, a
  unix socket); any other host gets only the DSN's own password, and
  only over SCRAM-SHA-256 (cleartext and MD5 requests are refused).
  A MySQL DSN is encrypted only when it says so: `tls=true` (the
  server's certificate is verified), `tls=skip-verify` (it is not) or
  `tls=preferred` (TLS when the server offers it). With the first two, a
  server without TLS is refused, unless the DSN also has
  `allowFallbackToPlaintext=true`: the login is then not encrypted there,
  as with `preferred`. A server that asks for the password in
  clear text gets it only inside TLS, over a unix socket, or when the
  DSN has `allowCleartextPasswords=true`. Other parameters, such as
  `parseTime`, have no effect on this connection.
  A SQLite `file:` DSN may carry `_pragma=` parameters. They run under
  the same rule as the reset: on a database you supplied, only with
  `--allow-destructive` (SQLETCH204 otherwise, and nothing is written),
  each as one `PRAGMA` statement. The directory pragmas a schema file
  may not use are refused in the DSN too.
  Whatever it points at is treated as **disposable** — sqletch resets
  it (drops the public schema / all tables) before applying
  `schema.files`, and records the tables it holds in the committed
  cache. Never point it at data you care about. Every run that needs
  the database at a `dsn` you set is refused (SQLETCH204) until you
  pass `--allow-destructive`, which states that the database is a
  disposable dev database; the refusal does not depend on what
  `schema.files` contain. The schema files run with all rights of the
  DSN's account, not only on the named database: as a PostgreSQL
  superuser they can run programs and read or write files on the
  server's machine, and as a MySQL account with global privileges they
  can change other databases and accounts. sqletch warns about such an
  account before the reset (SQLETCH204 as a warning; the exit code stays
  the same). For a project you do not trust, use an account that owns
  nothing but the dev database, or a server that holds nothing else. On
  PostgreSQL that reset hands out new object identities (OIDs), which
  the committed cache records; so with a configured DSN, any run that
  has to reach the database re-describes every query and rewrites the
  cache's OIDs, not only the entries it was missing. The empty
  (container) default reproduces identical OIDs and keeps its hits.
- The schema files run on the session that sqletch then describes the
  queries on. A file that leaves the session with a setting that changes
  how statements are read, or on another MySQL database, is refused
  ([SQLETCH208](08-diagnostics.md)). Of the statements that dump tools
  write, two are: the `USE` of `mysqldump --databases` (dump without
  `--databases`, or remove the line), and a `SET client_encoding` of
  `pg_dump` to another encoding than `UTF8` and the database's own (dump
  with `--encoding=UTF8`). `SET NAMES utf8mb4` and `SET NAMES binary` are
  accepted. So are single-byte character sets such as `latin1`, but the
  file must really be in that encoding: sqletch describes the queries in
  `utf8mb4`, so a UTF-8 file that declares `latin1` creates a column `é`
  that the queries cannot find. Executable comments (`/*!40101 … */`),
  which `mysqldump` and `mydumper` write around such statements, are not
  supported in a MySQL schema file: remove them, or their `/*!` and `*/`.
- A PostgreSQL database in another encoding than UTF-8, such as `LATIN1`,
  needs care when the schema has names beyond ASCII. The server converts a
  whole schema file with the `client_encoding` in effect when the file
  starts, and a query with the one the last file left. If the two differ,
  a column `é` is stored under a name that the queries cannot find
  ("column … does not exist", [SQLETCH202](08-diagnostics.md)). This
  happens when a `SET client_encoding = 'UTF8'` stands in the file that
  creates the column, as in a `pg_dump` file, and when it stands in an
  earlier file and a later `RESET` ends it. Use a UTF-8 database, or put
  the `SET` into a schema file of its own before the others and do not
  reset it. Without any `SET` the queries find the column, but the
  database stores its name as `Ã©`.
- **`database.oracle`** selects the type-oracle backend: `server`
  (default) or `native` — sqletch's own corpus-validated inference,
  MySQL only, no server anywhere (setting a `dsn` alongside it is a
  config error). See [Dialects](04-dialects.md#the-native-oracle-backend-databaseoracle-native)
  for the discipline it demands and what `check --exhaustive` proves
  under it.
- **`schema.files`** are plain SQL, applied in glob order. A pattern
  outside the project directory is refused (SQLETCH306). The
  concatenation (plus dialect and server_version) fingerprints the
  cache: any change re-verifies affected queries.
- **`cache.path`** is the only part of `.sqletch/` you commit — it is
  what makes `check`, warm `generate`, and the LSP work with no
  database. The sibling directories are derived output that an offline
  `generate` rewrites from that cache (`.sqletch/explain/`, consumed by
  `sqletch explain`; `.sqletch/expanded/`, the static-expansion audit
  surface), so they belong in `.gitignore`. Alongside the catalog and
  the oracle entries, the cache directory holds one `env-<fp>.json`
  per fingerprint recording the server a run actually connected to —
  see [environment drift](#server-environment-drift) below.
- **`targets`** is a list: each entry pairs query patterns with the Go
  package they generate into. See [Targets](#targets-one-config-many-packages)
  below. A target's `queries` patterns may list `.sql` template files,
  `.go` files holding `//sqletch:query` consts, or both; the input form
  follows the extension (see [the template language](02-template-language.md)).
  Query names are unique **within a target** — two generated packages
  may each define `GetUser`.
- **`overrides`** force a result column's nullability where the
  analysis is conservative (the analyzer never narrows from optional
  fragments by design — see [Nullability](15-nullability.md#overriding-a-verdict)).
  The same declaration can live in the template instead, as
  [`-- @nullable column: true|false`](03-annotations.md); a column
  declared in both places is SQLETCH319, and two entries that
  force one column to opposite values are SQLETCH301.
- **`static_expansion`**: listed queries are materialized
  shape-by-shape into `.sqletch/expanded/<query>/*.sql` (an audit
  surface) and dispatch via a precomposed table instead of composing
  at runtime. Refused for unbounded shape spaces (`@filter-tree`
  anywhere; `@in` on MySQL/SQLite) with SQLETCH302, and for a query that
  reaches more than `static_expansion.max_shapes` shapes. Without the
  key, or with `0`, the limit is 256; a negative number is SQLETCH301.
- **`verification.max_shapes`** is how many shapes of one query
  `check --exhaustive` will prepare and plan. A query that reaches more
  fails the check (SQLETCH304, exit 1) rather than being verified
  partway — raise the key to give it the budget it needs. It lives in
  the config, not on the command line, because it decides whether a CI
  gate passes: every machine running the check must spend the same
  budget.
- **`filter_tree_caps`** bound caller-built trees; exceeding them
  returns `runtime.ErrTreeTooLarge` before any SQL is composed.
- **`query_timeout.default`** is a positive Go duration (`2s`,
  `500ms`) that every generated method applies as a context deadline
  unless its query carries `-- @timeout <duration>` (which overrides
  it) or `-- @timeout none` (which opts out) — see
  [annotations](03-annotations.md#---timeout-duration). Anything else,
  including `0s` or an empty string, is SQLETCH318; remove the key for
  no default. Like `filter_tree_caps` it is baked into generated code
  and is not part of the cache fingerprint: changing it regenerates Go
  code without re-verifying anything.
- **`policies`** declare predicates woven at compile time into every
  query touching the designated tables, with per-query opt-outs and
  an enforcement check — the whole story is
  [Cross-query policies](12-policies.md). Malformed declarations are
  SQLETCH303. A config using `policies:` is rejected by pre-policy
  sqletch binaries (strict decoding) — the desired failure direction.
  `require_annotation: true` additionally demands that every query the
  policy applies to carry `-- @policy-apply` or `-- @policy-optout`
  (SQLETCH127 otherwise). It never changes what is woven — an
  unannotated query is scoped and *then* reported — so it buys review
  legibility, not safety.
- **`encryption`** declares columns whose values generated code encrypts
  and decrypts with go-reseal, and the queries that are exempt from it —
  see [Column encryption](16-column-encryption.md). Malformed entries are
  SQLETCH301, entries that do not fit the schema SQLETCH139. It is not part
  of the cache fingerprint. Do not change `purpose`, `key_name`, or the
  names and order in `record`, of a column that has data.

## Targets: one config, many packages

Each `targets` entry is a set of query patterns plus the package they
generate into. A project that wants its generated code next to the
code that uses it lists several entries — or lets ONE entry fan out
with a capture group:

```yaml
targets:
  # Generated code beside each app that owns the queries.
  - queries:
      - "(api/internal/app/*/db/queries)/*.sql"
      - "(api/internal/app/*/db/queries)/*.go"
    output:
      package: gen
      path: $1/gen

  # A shared package, written the plain way.
  - queries: [shared/queries/*.sql]
    output: {package: shared, path: internal/db/shared}
```

**Patterns.** `*`, `?` and `[…]` match within one path segment. A
segment that is exactly `**` matches **zero or more** segments, so
`queries/**/*.sql` finds templates at any depth. Patterns are
project-relative; an absolute or `..`-climbing pattern is refused
(SQLETCH306). A pattern that matches nothing is a **warning**
(SQLETCH316), not an error — in a monorepo an app may not exist yet.

**Captures.** `(` … `)` around whole path segments captures the text
they matched; `$1`…`$9` (or `${1}`) substitute it into `output.path`
and `output.package`, and `$$` is a literal `$`. Every `$n` the output
uses must exist in *every* pattern of that entry. `output.path` is
relative to the directory of `sqletch.yaml` and stays inside it: an
absolute path, a `..` climb, or a symlink leading out is an error
(SQLETCH306).

**Grouping.** The key is the *substituted output*, not the config
entry: patterns that land on the same `(package, path)` merge into one
package, and a capture fans one entry out into one package per matched
directory. Two entries that resolve to one path with different package
names are an error (SQLETCH315), and a template file claimed by two
different outputs is an error too (SQLETCH314).

**What stays global.** `schema`, `database`, `dialect`,
`server_version`, `cache`, `verification`, `filter_tree_caps`,
`overrides`, `static_expansion`, `lint`, and `policies` apply to the whole
run. That is the point of one config: however many packages you
generate, there is **one** schema fingerprint, **one** committed
cache, and **one** dev-database startup. Policies in particular weave
into every target alike — splitting output packages is not a way to
escape a tenant-scoping policy. `overrides` and
`static_expansion.queries` key on a query NAME, which is unique only
within a target, so an entry that matches queries in several targets
applies to all of them and says so (SQLETCH317).

**Stale output.** `generate` removes the `*.gen.go` files in a
target's directory that the run did not write, so a deleted or renamed
query leaves nothing behind. Only `*.gen.go` is removed — hand-written
neighbours and subdirectories are untouched. `check` never deletes
anything. When you remove or move a target, delete its generated
files yourself: `generate` warns about each of them and `check` fails
(SQLETCH323, see
[generated code must be current](06-cli.md#generated-code-must-be-current)).

**Derived output** (`.sqletch/explain/`, `.sqletch/expanded/`) is
namespaced by target path, so two packages' same-named queries cannot
overwrite each other. `sqletch explain NAME` prints every target that
defines the name, each under its own heading.

## Server environment drift

`server_version` pins a *major*, so 16.4 and 16.9 both satisfy
`"16"` — and the committed cache cannot tell entries typed by one
from entries typed by the other. Every run that contacts a server
therefore records what it connected to in `env-<fp>.json`, beside the
cache it produced, and refuses to extend a cache that came from a
different server:

```console
$ sqletch check --exhaustive
sqletch.yaml:1:1: error[SQLETCH203]: the committed oracle cache was generated against server version 16.4 (16.4 (Debian 16.4-1.pgdg120+1)) but this run connected to 16.9
help: regenerate the whole cache against one server (delete .sqletch/cache and re-run), or pass --allow-server-drift to accept a cache built from both
```

Notes:

- **The comparison is the numeric version only.** `16.4` on Alpine and
  `16.4 (Debian …)` are the same server as far as this check is
  concerned; changing base images is not drift.
- **Only runs that connect can see it.** A warm `check` is offline by
  design and stays that way. `generate` on a cache miss and
  `check --exhaustive` always connect — if you want a CI lane that
  catches drift, that is the one to run against a database.
- **`--allow-server-drift`** (on `generate` and `check`) downgrades it
  to a warning and adopts the connected server. The result is a cache
  no single environment produced; that is why it is a flag you type,
  not a setting you can leave on.
- **Caches committed before this existed have no record**, so the next
  connecting run simply adopts its server. Deleting the file is always
  safe and means the same thing.
