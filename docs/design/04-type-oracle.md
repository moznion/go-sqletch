# sqletch Design — 04: Type Oracle, Dev DB, Catalog, Cache (Phase P4)

Deliverable: `internal/dialect` (Oracle interface),
`internal/dialect/postgres` (oracle half), `internal/devdb`,
`internal/cache`. After this phase the pipeline produces typed
queries, works offline on cache hits, and the shape property test
exists.

Prerequisites: P1–P3 (renderings; catalog-dependent rules run after
this phase per the interleave in 00).

## 1. Interfaces

```go
// internal/dialect
type Oracle interface {
    // Describe prepares (never executes) the SQL and reports types.
    Describe(ctx context.Context, sql string) (Desc, error)
    // Snapshot dumps the catalog for offline analysis.
    Snapshot(ctx context.Context) (*cache.Catalog, error)
    // Plan runs EXPLAIN (used by check --exhaustive / property test).
    Plan(ctx context.Context, sql string) error
    ServerVersion(ctx context.Context) (string, error)
}
```

Postgres implementation: one `pgx.Conn`;
`Describe` = `conn.Prepare(ctx, name, sql)` →
`pgconn.StatementDescription{ParamOIDs []uint32, Fields
[]pgconn.FieldDescription}`. `FieldDescription` carries `Name`,
`TableOID`, `TableAttributeNumber`, `DataTypeOID` — the
`TableOID`/`TableAttributeNumber` pair is the input P5's nullability
analysis keys on. Prepared statements are closed (DEALLOCATE) after
describe.

```go
type Desc struct {
    Params  []TypeRef            // by placeholder position
    Columns []ColumnDesc         // Name, Type, SrcRel/SrcAtt (oid, attnum) or zero
}
type TypeRef struct {
    OID  uint32
    Name string
    Ext  *TypeExt // user-defined types on PostgreSQL only (doc 26)
}
```

**Oracle backends** (spec: staged de-dependency): `Oracle` is the
backend seam, and nothing above it knows which backend answers.
PostgreSQL and MySQL have a server backend, and `devdb` decides what it
connects to. SQLite runs the real engine in-process. MySQL also has a
native backend that contacts no server (`database.oracle: native`,
doc 15). An in-process PostgreSQL is not shipped (doc 09). Backend
selection is config, not code.

## 2. `internal/devdb`

```go
func Acquire(ctx context.Context, cfg Config) (*pgx.Conn, func(), error)
```

`AcquireMySQL` and `AcquireSQLite` are the same for the other dialects.

- `cfg.DSN` set → needs `--allow-destructive` (§2.1); connect, verify
  pinned `server_version` matches
  (`SQLETCH200` on mismatch — the pin is authoritative, not the
  server), apply schema, return.
- else → testcontainers `postgres:<server_version>-alpine` (MySQL:
  `mysql:<server_version>`, SQLite: a temp file), apply schema, return;
  `cleanup` terminates the container.
- Schema application: the plain `.sql` files that `schema.files`
  matches, in path order, one file after the other. `schema_setup_cmd`
  (spec, Future Roadmap) is not implemented.

`Acquire` is called lazily: only when a cache miss occurs or the
committed catalog is missing or out of date (see §4 flow), and always
by `check --exhaustive`. Plain `check` on a warm cache never calls it.

### 2.0 SQLite schema restrictions: files and temp (`SQLETCH322`)

The SQLite engine runs in-process over the host filesystem, so a
repo-controlled schema statement naming a database file (`ATTACH`,
`VACUUM INTO`) would create or overwrite it outside the project —
the SQLETCH306 path-escape policy covers only the DSN (security audit
F15). `sqlite.Restrict` (internal/dialect/sqlite/restrict.go) is the one
seam: `SQLITE_LIMIT_ATTACHED = 0` plus an authorizer denying
ATTACH/DETACH (an ATTACH authorized while *stepping* is VACUUM's
internal attach, so all VACUUMs are refused) and the
`temp_store_directory`/`data_store_directory` pragmas. `AcquireSQLite`
installs it before any repo SQL runs and applies schema inputs through
`Guard.Exec` (statement-at-a-time, so a refusal carries its offset) →
`devdb.SQLiteFileAccessError` → `SQLETCH322` at the statement
(`cli.sqliteFileAccessDiag`, pipeline.Run and explain --analyze).
`sqlite.NewOracle` re-installs it, so a template doing the same fails
its prepare as SQLETCH202. Loadable extensions and fileio functions do
not exist in the engine build (pinned by `TestRestrict_NoFileFunctions`).

`Guard.Exec`, which runs schema scripts only, also refuses every
statement that creates something in the temp schema, with the same code.
A temp relation hides a table, view or table function of its name from
every query on the connection, the catalog snapshot reads `main` alone,
and a policy would judge the hidden relation. The authorizer denies the
create actions of the temp schema (`SQLITE_CREATE_TEMP_*`, and the plain
ones with the schema name `temp`). SQLite reports `CREATE TRIGGER temp.x
ON t` as a trigger of `main`, and with `PRAGMA writable_schema` an
`INSERT INTO sqlite_temp_schema` creates a view without any create
action, so `sqlite_temp_master` must also be empty after each statement.
The check reads it only when `PRAGMA database_list` shows the temp
database as open: the read would open it, and SQLite then refuses
`PRAGMA temp_store` inside a transaction.
`ALTER TABLE` cannot move a relation to another schema.

A `file:` DSN's `_pragma` parameters are repo SQL too, and the driver
runs them inside `Open`. `AcquireSQLite` therefore takes them out of
the URI before it opens the database (`splitDSNPragmas`, reading the
query as the driver does) and runs each as exactly one `PRAGMA`
statement on the restricted connection, after the user-supplied
database guard (§2.1).

### 2.1 User-supplied database guard (`SQLETCH204`)

Applying the schema first **resets** it — `DROP SCHEMA public CASCADE`
on PostgreSQL, drop every table and view on MySQL and on
SQLite — so runs are idempotent. That is safe only for a *disposable*
database, but `database.dsn` comes from `sqletch.yaml`, which is
repo-controlled: a cloned project could aim it at a database the
developer cares about, and a cold `generate`/`check`/`explain --analyze`
would wipe it before printing anything. With schema files that hold no
statement nothing is reset, but the run describes queries against
whatever the database holds and writes its tables into the committed
`catalog.json`.

So the use of the database is gated, independent of the schema:

- **A database sqletch provisioned itself** (empty `dsn` → a fresh
  container, temp file, or `:memory:`) is disposable by construction and
  is never gated. This is the common path.
- **A user-supplied `dsn`** is NOT used by default: `devdb`'s
  `Acquire*` returns `*DestructiveResetError` (mapped to `SQLETCH204`
  against `config.Path` by `cli.destructiveResetDiag`, in both
  `pipeline.Run` and `explain --analyze`), whether or not the schema
  inputs hold a statement. Nothing is dropped and nothing is described.
- The escape hatch is **`--allow-destructive`** — a flag, deliberately
  not a config key (same reasoning as `--allow-server-drift` in §3.1: a
  repo-controlled key could disarm the guard invisibly). It threads
  through `RunOptions`/`ExplainOptions` → `devdb.Config.AllowDestructive`
  and states that the database is a disposable dev database: the
  operator accepts the reset and the recording of its tables.

`Config.guardReset` is the one expression all three `Acquire*` judge.
PostgreSQL and MySQL judge it before the DSN is parsed or dialed, so a
refused DSN receives no connection and no credentials. SQLite judges it
before opening the file, because opening a path that does not exist
creates it; `:memory:` holds nothing persistent and is exempt. A refusal
leaves the target's data untouched. `SQLETCH204` reaches `--json`/editors like any coded
diagnostic. The error carries only the engine name, never the DSN
(which may embed credentials).

The schema files run with every right of the DSN's account, which can
reach beyond the named database. `devdb/account.go` therefore reads the
account's rights after connecting and before the reset, and a powerful
account is a `SQLETCH204` **warning** (`cli.powerfulAccountDiag`), one
line per run, which never changes the exit code: a disposable server,
in CI for example, commonly has no lesser account.

- PostgreSQL: the session user is a superuser, or a direct or indirect
  member of a superuser role, `pg_execute_server_program`,
  `pg_read_server_files` or `pg_write_server_files`, inherited or not (a
  schema file can `SET ROLE`).
- MySQL: `SHOW GRANTS` states a privilege on `*.*` other than `USAGE`,
  or any right on another database than the DSN's. Granted roles count,
  active or not, and so do the server's `mandatory_roles`. A database
  pattern with an unescaped `%` counts as other databases; an unescaped
  `_` is read as part of the name.
- Rights that cannot be read, a row of an unknown form included, are
  reported as unreadable, without the server's error text.

The commands print it at once, so it is visible before the reset and
also when a schema file fails afterwards. SQLite has no accounts
(§2.0 limits its statements), a container sqletch starts is not
reported, and a run that applies no schema statement is not either.

### 2.2 Container exposure

A container sqletch starts (empty `dsn`, PostgreSQL and MySQL) holds
the project's schema for as long as the run lasts, and Docker publishes
a container port on every interface of its host unless told otherwise.
Two rules keep the database off the network; `devdb/container.go` is
the one place both live.

- **Loopback-only ports.** The container publishes one port, the one
  sqletch connects to (PostgreSQL 5432, MySQL 3306; not MySQL's X
  protocol port 33060), and `devdb.LoopbackPublish` binds it to
  `127.0.0.1`, with a host port Docker picks. It does so only when the
  host at which testcontainers reaches published ports
  (`DockerProvider.DaemonHost`, the value `Container.Host` returns) is
  this machine: `localhost` (ASCII case-insensitive) or a loopback
  address. Any other host — `DOCKER_HOST=tcp://…`, a process that runs
  in a container itself (docker-in-docker, where the host is the bridge
  gateway), `TESTCONTAINERS_HOST_OVERRIDE` — means the daemon publishes
  on another machine's interfaces, where a loopback binding cannot be
  reached from the sqletch process. There the port stays on all
  interfaces of the daemon's host and the password is the only
  protection.
- **Random password.** Each container gets its own password: 128 bits
  from `crypto/rand`, written as 32 lower-case hex characters, which
  need no escaping in a PostgreSQL URL, a go-sql-driver DSN or the
  image's environment. On MySQL the image gives `root` the same
  password. The password exists only in the connection config, in the
  container's environment (visible to whoever may ask the Docker
  daemon), and in the DSN that `AcquireDSN`/`AcquireMySQLDSN` return
  for tests that hand the database to a subprocess. No error,
  diagnostic, cache file or generated file carries it.

Test helpers that start their own container may keep a fixed password
when they pass the `LoopbackPublish` customizer.

Two limits:

- **The schema files are not confined inside the container.** On
  PostgreSQL they run as the image's bootstrap user, a superuser, so a
  schema file can run programs in the container (`COPY … FROM PROGRAM`).
  The container is on Docker's default network, which allows outbound
  connections. On MySQL they run as a user with rights on the `sqletch`
  database only.
- **The reaper's port is open.** testcontainers also starts its reaper
  container (Ryuk), which removes containers a crashed run left behind.
  It holds no project data, but it has access to the Docker daemon, and
  testcontainers publishes its port on all interfaces, outside sqletch's
  control. Ryuk takes filters from any client without authentication and
  removes the containers, networks and volumes that match them after the
  session has ended. `TESTCONTAINERS_RYUK_DISABLED=true` turns it off;
  containers of a run that was killed then stay.

Pinned by `TestDevContainer_*` (e2e, devdb), which ask Docker for the
bindings of the running container, try the former fixed password, and
search the output, the cache tree and the generated files of real runs
for the password.

### 2.3 MySQL session `sql_mode` (`SQLETCH206`)

The oracle's answers are about the statement the server parsed. sqletch
reads every MySQL statement under the default `sql_mode` (design 06
§2.1 lists the modes that change the parse), so a dev database session
with one of those modes would describe and plan other statements than
the templates', and apply the schema files under another reading.

`AcquireMySQL` therefore reads `@@SESSION.sql_mode` twice: directly
after connecting — before the version check, the reset and the schema —
and again after the last schema statement, because the schema files run
on the session the oracle then describes on and can `SET` the mode.
Either read returns `*devdb.SQLModeError` when
`runtime.MySQLParseModesIn` finds a listed mode. After that the session
mode cannot change: the oracle only prepares a rendering or executes
`EXPLAIN` of it, neither of which executes a `SET`, and the server
restores `sql_mode` when a stored routine returns. `cli.sqlModeDiag` maps it to `SQLETCH206` against
`config.Path`, in `pipeline.Run` and `explain --analyze`. The
connection (go-mysql) applies no session variables from the DSN, so the
session mode is the server's global one; the container sqletch starts
runs the default mode and always passes. The native oracle contacts no
server and models the default mode.

### 2.4 MySQL connection settings

`database.dsn` has go-sql-driver's format, and go-mysql makes the
connection. `devdb.dialMySQL` applies the settings of the DSN that
decide what crosses the network, with go-sql-driver's meaning:

- `tls=true` and `tls=skip-verify`: the login happens inside TLS, with
  and without a check of the server's certificate. A server that offers
  no TLS is refused before the login. A name for a registered TLS
  configuration is refused, because sqletch registers none.
- `tls=preferred`, or `tls=true`/`tls=skip-verify` together with
  `allowFallbackToPlaintext=true`: TLS when the server offers it,
  otherwise a connection without it. The server's handshake on the
  connection of the login decides; no error text does, and no second
  connection is made.
- `allowCleartextPasswords`: a server can answer a login with a request
  for the password itself (`mysql_clear_password`). On a TCP connection
  without TLS the login ends there unless the DSN sets this to `true`.

Without `tls` the connection is not encrypted. The other parameters of
the format act on go-sql-driver's own sessions and have no effect on
this connection.

#### Other session state (`SQLETCH208`)

The same holds for the rest of the session: the oracle describes on the
one that ran the schema files. `internal/devdb/session.go` reads it at
the same two moments, before the reset and after the last schema
statement, for a container and for a DSN, and returns
`*devdb.SessionError`, which `cli.sessionDiag` maps to `SQLETCH208`
against `config.Path`.

| Server | Must hold | Otherwise |
|---|---|---|
| PostgreSQL | `standard_conforming_strings` is `on` | a string can end at another quote |
| PostgreSQL | `transform_null_equals` is `off` | `x = NULL` is parsed as `x IS NULL` |
| PostgreSQL | `client_encoding` is `UTF8` or the `server_encoding` | the bytes sqletch sends are read as other characters |
| MySQL | `character_set_client` is none of `big5`, `cp932`, `gb18030`, `gbk`, `sjis` | a backslash can be the second byte of a character, so a string can end at another quote |
| MySQL | `DATABASE()` is the same after the schema files as before them | the snapshot and the queries are read in another database |

A PostgreSQL session starts in the encoding of its database, and every
server encoding keeps ASCII bytes ASCII; the same is true of the other
MySQL client character sets, `binary` included. A `SET NAMES` in a MySQL
schema file says how that file is encoded, while sqletch sends and reads
UTF-8: a session that passes the check is put back to `utf8mb4` with
`SET NAMES utf8mb4` (client, connection and results together), so the
snapshot and the descriptions carry names beyond ASCII unchanged. The
check itself reads in `utf8mb4` too, because `character_set_results` in
`utf16` would hide the values it compares. On PostgreSQL the
check uses no prepared statement of the session, which a `DISCARD ALL` or
`DEALLOCATE ALL` in a schema file removes. The check leaves
`client_encoding` as the schema files left it: a session that stays in
the encoding of a database that is not UTF-8 creates and finds a name
beyond ASCII with the same bytes, and a `SET` after the files would
separate the two. A schema file is sent as one query string, which the
server converts before it runs the first statement, so a `SET` takes
effect from the next file on. `search_path` is not
checked, because it resolves names and does not change the parse, and a
`pg_dump` file sets it; `backslash_quote` is not, because it only turns a
statement into an error. `TestSchemaFileSession_*` (e2e, devdb) execute a
statement per setting whose result differs, and try every character set
of the server.

## 3. `internal/cache` — committed cache

Layout (path from config, default `.sqletch/cache/`, committed to VCS).
**The layout below is v0.6's; `docs/design/21-cache-layout.md` is the
authority for it and for the `generate` sweep that keeps it exact:**

```
.sqletch/cache/
  catalog.json                                the schema snapshot
  oracle/<target-slug>/<query>/<shape>.json   one per rendering
  env.json                                    §3.1: generation-environment
                                              record (not a key)
```

The fingerprint is in every file and in no file *name* (doc 21 D1), so
one committed cache describes one schema state and a DDL change shows
up as a modification of the entries it actually affected.

**Schema fingerprint** `fp = sha256(dialect ‖ server_version ‖
concat(sorted schema inputs: path + content))` — offline-computable
(spec requirement).

**Oracle entry**, keyed by `(fp, rendering.SQL)` and *named* by
`(target slug, query name, shape name)` — the path is a lookup hint,
never evidence (doc 21 §3.1):

```json
{
  "format": 2,
  "schema_fp": "…", "rendered_sql": "…",       // full inputs stored
  "params": [{"oid":25,"name":"text"}, …],
  "columns": [{"name":"id","oid":20,"type_name":"int8",
               "src_rel":16385,"src_att":1}, …]
}
```

`src_rel` is the source table's OID in `catalog.json`. The fields of a
user-defined type are in doc 26 §4.2.

Store-and-compare (spec: "hashes are an index, not identity"): on
read, `rendered_sql` and `schema_fp` are compared byte-wise against
the current values; mismatch = treated as miss, entry rewritten.
Canonical JSON (fixed field order, LF, trailing newline) for clean diffs.
A dialect can also name entries that no current Describe writes
(`driver.staleEntry`, applied by `cli.loadOracleEntry` for the pipeline and
the editor): they are misses too. PostgreSQL names entries without a
user-defined type's kind (doc 26 D4). MySQL names entries that list the columns
of `SELECT *` in the order of a parse tree that exchanged the operands of a
`RIGHT JOIN` (`mysql.StaleEntry`); code generated from one scans values into
the wrong fields. Statements with a `NATURAL` or `USING` join are exempt: the
native oracle refuses them, and the server can list the right table first
there. Such a rule must never match an entry that a server writes:
an offline run could not replace it.
`generate` — and only `generate` — prunes every `.json` under the cache
directory that the run did not write or hit, which is what keeps the
committed tree equal to the live set rather than the union of every
revision the project ever had (doc 21 §4).

**Untrusted-tree hardening.** The cache tree is committed, so a cloned
repository can plant files at these paths — which since doc 21 are
name-derived and therefore *more* predictable than the old
fingerprint-derived ones, not less. Two defences (`internal/cache`):

- **Bounded reads** (`ReadFileCapped`, `MaxFileBytes` = 64 MiB): every
  cache read (`LoadCatalog`/`LoadOracle`/`LoadEnv`, and the `explain`
  reader) reads at most `MaxFileBytes+1` and rejects beyond it, so a
  giant file planted at a hit path is a miss, never an OOM — the bound
  holds even if the file grows after stat (no size TOCTOU).
- **Symlink-safe atomic writes** (`WriteFileAtomic`): writes go through
  `os.CreateTemp` (O_CREATE|O_EXCL + random suffix) then `Rename`, so a
  pre-planted symlink at the *predictable* old `<path>.tmp` name — or at
  the destination itself — is never followed; the rename replaces a
  destination symlink rather than writing through it. Generated `.go`
  files use it; the cache store and the `expanded/` and `explain/`
  writers do the same inside an `os.Root` (doc 21 §4.1).

### 3.1 Generation-environment record (`env.json`)

The fingerprint pins the *pinned* `server_version` (a major, e.g.
`"16"`), so two servers that satisfy the same pin — 16.4 and 16.9 —
produce entries the cache cannot tell apart. The sidecar records what
a run actually connected to, so a later run can:

```json
{
  "format": 2, "schema_fp": "…",
  "dialect": "postgres", "oracle_backend": "server",
  "server_version": "16.4",
  "server_version_raw": "16.4 (Debian 16.4-1.pgdg120+1)"
}
```

**It is not a cache key, and must never become one.** The fingerprint
has to stay offline-computable (spec requirement) and the version of a
server we have not contacted cannot enter it; putting it in would also
mean every patch bump invalidates the committed cache, destroying the
offline-CI property the cache exists for. It lives outside
`catalog.json` and the `oracle/` entries for a second reason: those
files are pinned byte-identical across oracle backends by
`internal/corpus` (design 15 §7.2), and a backend that contacts no
server cannot reproduce a connection-derived byte.

Rules:

- **Compared value = the leading dotted-numeric run** of what the
  server reported (`cache.NumericVersionPrefix`). PostgreSQL spells
  16.4 as `16.4` on Alpine and `16.4 (Debian …)` on Debian, MySQL
  appends `-log`; comparing raw strings would report a base-image
  change as drift. The raw string is recorded so the diagnostic can
  name the builds.
- **Checked only where a server is contacted** — inside
  `cli`'s `acquireOracle`, before the first miss is filled, so a
  refusal leaves the committed tree untouched. A warm offline `check`
  never gets there and never looks; `check --exhaustive` always
  connects and is therefore the drift-detection lane for CI.
  `explain --analyze` writes no entries and passes no sink.
- **Disagreement = SQLETCH203**, error by default,
  `--allow-server-drift` (a flag, never a config key) downgrades it to
  a warning and adopts the connected server.
- **Silence is the default for anything less than a confirmed
  disagreement**: no record (a cache committed before this file
  existed, or a first generate) means adopt. `oracle_backend` is
  recorded for forensics but never compared — server and native are
  required to produce identical bytes, so a backend difference is
  either a no-op or a sqletch bug for the corpus gates to catch.
- Accepting drift produces a cache no single environment produced
  (old entries from the old server, new ones from the new). Only the
  flag can create that state; per-entry provenance would be needed to
  distinguish it, and is deliberately not implemented.

**Catalog model** (consumed by rules/R3, R2 star expansion, P5):

```go
type Catalog struct {
    SchemaFP string
    Tables   []Table // schema, name, oid
}
type Table struct{ Schema, Name string; OID uint32; Cols []Column }
type Column struct{ Name string; Att int16; TypeOID uint32;
                    TypeName string; NotNull bool; HasDefault bool }
```

The sketch leaves out the fields that the following paragraphs describe
and a few flags of single tables; `internal/cache/catalog.go` has all.

PostgreSQL snapshot query: one SELECT over `pg_class` ⋈ `pg_attribute` ⋈
`pg_type` ⋈ `pg_namespace` (user schemas only, `attnum > 0`, not
dropped), plus one query per record below. Serialized to `catalog.json`.

`Column.NotNull` states that no row holds a NULL in the column.
PostgreSQL 18 sets `pg_attribute.attnotnull` also for a not-null
constraint added with `NOT VALID`, which leaves the NULLs of the rows that
were there. The snapshot therefore reads such a column as nullable until
the constraint is validated (`pg_constraint`, `contype = 'n'`,
`convalidated`). PostgreSQL 16 and 17 have no such constraint rows, and
`attnotnull` decides alone. `TestPostgres18NotValidNotNull`
(`internal/e2e`) starts a PostgreSQL 18 server of its own for this.

A relation that is a view is marked (`Table.IsView`), and the snapshot
records the relations it reads, directly or through other views
(`Table.Reads`; `Catalog.ViewReads` states that the record was made).
The policy pass uses it to refuse a read of a designated table through
a view (design 14 §16). These fields exist only in the catalog of a
schema that has a view.

On PostgreSQL the catalog lists every inheritance child and partition
with its direct parents (`Catalog.Inherits`, from `pg_inherits`:
ordinary, partitioned and foreign tables, not indexes), and on MySQL
the members of every MERGE table (design 14 §11.27). The policy pass uses
the edges to refuse a read of a designated table's rows under another
relation's name (design 14 §17), and on PostgreSQL the nullability
analysis reads them to find the tables with a foreign descendant (design
05 §2a).

Every catalog states under which rules the snapshot listed the relations
and these edges (`Catalog.Inheritance`, a version per dialect;
`dialect.RelationsRecord` gives the current one), also when the schema has
no edge. Such a rule can change what a correct snapshot of the same schema
holds and leaves the schema fingerprint as it is; nothing in a catalog
without a relation shows that the relation is missing. The policy pass
therefore trusts only the current version (design 14 §17.2). The native
MySQL backend states the same version as the server backend.

The PostgreSQL catalog also lists the builtin function names of the
nullability analyzer that a user-defined function carries
(`Catalog.ShadowedBuiltins`, from `pg_proc`; design 05 §2b). The field
exists only in the catalog of a schema that has such a function. That
the snapshot looked for them is stated by the version below (2 and
later): a catalog of a lower version without the field says nothing
about such functions.

The PostgreSQL catalog states under which rules the snapshot read the
facts the nullability analyzer narrows from (`Catalog.Nullability`, a
version; `cache.NullabilityVersion` is the current one). A change of
such a rule changes what a correct snapshot of the same schema holds
and leaves the schema fingerprint as it is, so the version is the only
thing that tells a catalog taken under the older rule from a current
one. Version 1 is the rule for `Column.NotNull` above, version 2 adds
`ShadowedBuiltins`, version 3 adds `ForeignTables`: the names of the
foreign tables (`pg_class.relkind = 'f'`), for which the catalog holds
no table (design 05 §2a). The field exists only in the catalog of a
schema that has one. The version
rises whenever the snapshot reads such a fact differently or records a
new one. MySQL and SQLite catalogs do not carry the field
(`dialect.NullabilityRecord`).

For `generate`, two kinds of committed catalog count as missing in the
flow below, so that the run connects and takes the snapshot again:

- one that lacks a record the declared policies read (`ViewReads` with
  views present, `Inheritance`, each in the version of the dialect's
  current rules; design 14 §17.3);
- a PostgreSQL catalog whose `Nullability` is below the current version,
  or that has no inheritance record of any version, which the nullability
  analysis reads too (`cli.catalogPredatesNullabilityRecord`).
  The byte comparison of the flow then finds another catalog, every
  rendering is described again, and the generated code is written from
  the new snapshot. The next run finds the current version and stays
  offline.

`check` and the language server never connect because of such a
catalog. For a missing policy record they keep running on the committed
catalog and report the refusal it causes. For a catalog of a lower
`Nullability` version, or one without the inheritance record on
PostgreSQL, they report `SQLETCH207`, one error at
`catalog.json` with the hint to run `generate`
(`cli.staleCatalogDiag`), and plain `check` stops there: the generated
files on disk were written from that catalog, so the comparison of
design 07 §2.1 would find them current although a field can be narrowed
under the older rule. `check --exhaustive` connects and reports the
version difference as `SQLETCH205` (§4.1).

## 4. Pipeline flow (cache-aware)

```
fp := Fingerprint(cfg)
cat, ok := cache.LoadCatalog(fp)
descs := map[rendering]Desc{}
misses := renderings whose oracle entry misses/mismatches
if !ok || len(misses) > 0 {
    conn := devdb.Acquire(...)          // the only DB touchpoint
    live := oracle.Snapshot()
    if !ok || bytes(live) != bytes(cat) {  // another database epoch
        cat = live; cache.SaveCatalog(cat)
        misses = every rendering          // re-describe all
    }
    for r := range misses { descs[r] = oracle.Describe(r.SQL); save }
}
load remaining descs from cache
```

**One epoch per run.** Entries and the catalog share object
identities: provenance (`SrcRel`) and user-defined type OIDs only mean
something against the catalog they were described with. A reset dev
database — every connected run against a configured PostgreSQL DSN
(the reset drops and recreates `public`) — assigns fresh OIDs, so a
connected run snapshots the live database and reuses committed entries
only when the committed catalog is byte-identical to that snapshot.
Otherwise it adopts the snapshot and re-describes every rendering.
Before this rule (fixed 2026-10-16) a run that added one query
described it under new OIDs against the old catalog: provenance missed
and its NOT NULL columns silently widened to `Option`; a hit and a miss
of one query could also disagree on a user-defined type's OID
(SQLETCH210/211). A fresh container per run (empty DSN), MySQL, and
SQLite produce identical identities for identical DDL, so they keep
their hits; a configured PostgreSQL DSN rewrites the cache's OIDs on
every connected run — the price of correctness, accepted (owner
decision 2026-10-16) over translating identities across epochs inside
the provenance check. Pinned by `TestCatalogEpoch_*` (cli, devdb).

### 4.1 Re-verification of the committed cache (`check --exhaustive`)

The flow above trusts a committed file whose keys match: an entry is a
hit on `(schema_fp, rendered_sql)`, the catalog on `schema_fp`. The
rest of the file — a column's type, its provenance, a catalog column's
`not_null`, a view's reads — decides the generated types and the
policy checks, and no key covers it. An edit of those bytes (a hand
change, a badly resolved merge conflict) therefore passes every offline
run. `check --exhaustive` is the command that asks the database:

```
if mode == exhaustive && catalog loaded {
    conn := devdb.Acquire(...)
    live := oracle.Snapshot()
    if form(cat) != form(live)            -> SQLETCH205 at the config
    for each hit h {
        desc := oracle.Describe(h.rendering.SQL)
        if form(h.entry) != form(entry(desc))  -> SQLETCH205 at the query
    }
}
```

- **What is compared**: the committed catalog with a live snapshot, and
  every committed entry the run uses (every hit, interaction renderings
  included) with a fresh `Describe` of its rendering. Both sides are
  compared as the bytes the store writes (`cache.EncodeCatalog`,
  `cache.EncodeOracle`), so every recorded field takes part.
- **It writes nothing and runs first**: before the flow above adopts a
  snapshot or fills a miss. A mismatch stops the run with the committed
  tree as it was. The server record of §3.1, which a connected run adopts
  when the tree has none, is written only after the verification has
  passed; the drift check (SQLETCH203) still runs on connecting. With no
  committed catalog there is nothing to verify,
  and the flow above describes every rendering itself.
- **Entries are not compared under a catalog that differs**: their
  provenance only means something against the catalog, so the catalog
  mismatch is the one diagnostic.
- **Attribution**: the catalog belongs to no query, so its mismatch is
  reported at the config path; an entry's mismatch at the query's
  header. The message names the cache file and the first difference.
- **A source relation that differs names two files** (PostgreSQL): the
  epoch-neutral form below hides a relation id in the catalog itself,
  so an id edited in `catalog.json` shows only in the entries that name
  the relation by it. The message says that the source relation differs
  and that it is read through `catalog.json`; the hint has both files
  deleted.
- **The fix the hint gives is "delete the named file, run `sqletch
  generate`"**: `generate` reads a missing file from the database, but
  a file that is present and keyed right is a hit that a warm
  `generate` never rewrites.
- `check` without the flag, the LSP and `generate` do not verify:
  the first two never connect, and `generate` follows the flow above.

**Epoch-neutral form (PostgreSQL).** A reset database gives relations
and user-defined types new OIDs, so on PostgreSQL the committed bytes
and the live ones differ although nobody edited anything. Both sides
are therefore rewritten the same way before the comparison
(`postgres.EpochNeutral`, the driver's `epochNeutral` hook):

| field | rewritten to |
| --- | --- |
| `Table.OID`; an entry column's `SrcRel` naming a snapshot relation | the relation's position in its own snapshot (ordered by schema, name), offset into the user OID range |
| `SrcRel` in the user OID range that the snapshot does not list | one fixed value |
| a user-defined type OID (catalog column, entry parameter, entry column) | one fixed value; the type's name, schema, kind and labels stay and are compared |
| built-in type OIDs, system relation OIDs, everything else | unchanged |

Each side resolves `SrcRel` through its own catalog, so a committed
entry is read against the committed catalog and a live one against the
live snapshot. The rewritten values resolve in no catalog; nothing but
this comparison uses them. MySQL and SQLite assign identical identities
for identical DDL and are compared without a rewrite.

Pinned by `TestCacheVerify_*` (cli on SQLite; e2e devdb on a reset
PostgreSQL database) and `TestEpochNeutral_*`.

Describe errors are mapped through the rendering's source map; the
postgres driver recognizes an undetermined parameter type by SQLSTATE
42P18 or 42725, and the CLI attaches the `:param::type` hint
(`SQLETCH201`).

`Plan` wraps the rendering in an engine `EXPLAIN` prefix
(`EXPLAIN (GENERIC_PLAN) ` on PostgreSQL, `EXPLAIN QUERY PLAN ` on
SQLite), so a plan-stage error position is measured against that
prefixed string. Both drivers strip the prefix length via
`dialect.ShiftOracleErrPos` before returning, so a plan-stage `Pos` is
rendering-relative exactly like a `Describe` `Pos` (an error landing
inside the prefix is reported unpositioned rather than mis-attributed).
Without the strip, planner-only diagnostics land 23/19 columns to the
right of their true template span. (PostgreSQL's `Position` counts
characters, not bytes, so a multibyte rendering can still drift the span
by the count of multibyte runes left of the error — right span shape,
right verdict; the all-ASCII prefix contributes none of it.)

A rendering is planned, never run. `EXPLAIN (GENERIC_PLAN)` needs
PostgreSQL's simple query protocol, which runs every statement of its
text while the prefix covers the first one only. So the bare rendering
is prepared first, by `Describe` in `check --exhaustive` and by
`PlanText` itself in `explain --analyze`: the server refuses to prepare
more than one statement.

## 5. Cross-rendering agreement (the R2/R9 type half)

After all `Desc`s are in hand (from cache or live):

- **Result columns**: every rendering must agree on column names,
  order, and type OIDs with the maximal rendering → `SQLETCH210`
  (spec: `@choose` case type agreement; nullability union is P5).
- **Params**: for each template param, collect the OID at every
  (rendering, position) it occupies via `ParamsSeq`; all must agree →
  `SQLETCH211` (names both types; e.g. a param typed text in one
  ORDER BY case and int8 in another).
- The agreed OID per param is the **pinned type** (premise P1) that
  codegen bakes into the bind path (06).
- **Interactions** (02 §1) are compared with the pinned types and never
  decide one: `SQLETCH210`/`SQLETCH211` with the shape described in
  words. The generated pgx code does not send OIDs, so PostgreSQL infers
  the types again for each shape; this comparison is what makes P1 hold
  there. The fix is an explicit cast at every occurrence. An interaction
  that the server rejects outright is `SQLETCH201`/`SQLETCH202`, and
  only the first one per query is reported.
- **`@when` literals** (`rules.CheckWhenLiterals`, in
  `cli.resolvedChecks`): a parameter that is compared in `@when` and
  also has a resolved SQL type — the pinned type on Tier 1, the
  `-- @param` annotation on Tier 2 — is generated with the Go type the
  dialect's TypeMap gives that SQL type, and the guard compares that
  field with the literal. The literal must therefore agree with the Go
  type → `SQLETCH211` at the parameter's first occurrence:

  | Literal | Go type of the parameter |
  |---------|--------------------------|
  | string  | `string` |
  | boolean | `bool` |
  | integer | an integer type that can hold the value, or a float type |

  Every other Go type (`[]byte`, `time.Time`, a slice, a generated
  enum type) and a SQL type without a TypeMap entry agree with no
  literal. On the dialects that expand `@in` lists the list parameter
  is a slice of its annotated element type. The rule reads the TypeMap
  result and no per-dialect type list, so it cannot disagree with the
  field type code generation emits; `TestWhenLiteralAgreement_MatchesGoBuild`
  compares it with the Go compiler for every parameter type of the
  three dialects. A `-- @param` annotation types a parameter that
  never binds in SQL too; the diagnostic is then at the annotation, and
  removing it is the other fix. A parameter without a resolved SQL type
  (not bound, not annotated) is typed by its literal. A parameter bound
  only inside `@predicate` bodies has no params-struct field, so a guard
  on it is refused before this check (`SQLETCH112`, 03).
- **Items that decide a type without binding the parameter**
  (`SQLETCH135`, PostgreSQL). The shapes above follow the parts that
  bind a parameter. An `ORDER BY` or `GROUP BY` item that reads a
  result column which is nothing but a parameter (`SELECT $1 AS v …
  ORDER BY v`, also by position) binds nothing and still makes the
  server type the parameter as text, before it analyzes `LIMIT` and
  `OFFSET`. In an `@order-by` or `@choose` block the item is not in
  every shape, so it is rejected. The check needs no catalog and runs
  with R1 over every rendering (`rules.checkUntypedOutputRefs`): the
  facade reports the items (`dialect.UntypedOutputReader`, PostgreSQL
  only, the query of an `INSERT … SELECT` included), and the rule keeps
  those that lie in such a block's emission. Skeleton items are in
  every shape and stay legal. The facade reports an item whenever the
  tree does not settle what it reads: a `GROUP BY` name that is also a
  column of the `FROM` clause, and a position behind a star. The rule
  does not ask whether the parameter occurs again: the cast in the
  select list is always a fix.

  What counts as reading the column follows the server: an item that is
  one unqualified name or an integer constant, parenthesized or not. A
  parameter without an alias has the name `"?column?"`; a cast alone
  gives the column another name, so for an item that reads this name
  the hint shows the cast with that name as the alias
  (`:q::text AS "?column?"`), never a name made from the parameter,
  which can be a reserved word. The facade supplies the alias
  (`OutputRef.ImplicitName`): an item can spell the name as a
  Unicode-escaped identifier, which is more than one token. For the
  same reason the facade also reports where the item ends
  (`OutputRef.End`, from the server's scanner), so the diagnostic
  covers the item as the template spells it. `GROUP BY`
  also takes its items out of grouping sets and out of rows written
  without `ROW`, at any depth (`GROUP BY (v, u.id)`); a row in
  `ORDER BY` and an explicit `ROW(…)` are expressions over the `FROM`
  clause. The server is the judge of this reading:
  `TestUntypedOutputRefs_AgreeWithServer` (devdb) builds every item of
  a small grammar up to two levels deep, in both clauses and under
  several select lists, and prepares each with a `LIMIT $1::bigint`
  behind it. The statement prepares only if the item typed the
  parameter, so each one tells whether the facade must report it. An
  unreported item that types the parameter fails the test, and so does
  a reported one that does not, outside the two over-reports above. A
  form the server accepts in these clauses is added to that grammar
  before the facade handles it.

## 6. Property test (soundness harness)

`TestPropertyAllShapesPrepareAndPlan` (`internal/e2e`) over the corpus
in the same file: for every template, `shape.Enumerate` (a template with
more than 4096 shapes fails the test) → compose via the P2
renderer → `Describe` **and** `Plan` each shape against the dev DB
(spec: prepare + EXPLAIN; EXPLAIN catches planner-stage failures).
The described types must also equal those of the verification
renderings: result columns → `SQLETCH210`, parameters → `SQLETCH211`
(`rules.ShapeTypes`). PostgreSQL infers a parameter's type from the
fragments that are present, so a shape can prepare and plan and still
compare under another type than the one §5 pinned. The renderings are
described again on the same connection, because a reset database gives
user-defined types new OIDs. On Tier 2 only a different Go type is a
disagreement; an untyped result (OID 0) is not. Shapes whose `@when`
conditions contradict each other (`f = true` and `f = false` both off)
are enumerated but skipped here (`ast.GuardsPossible`): no call composes
them, and their types may differ.
Runs under a build tag (`-tags devdb`) in CI with a real container.
Any failure is, by definition, a compiler bug: the failing (template,
shape) pair becomes a test case.

`sqletch check --exhaustive` is the same harness exposed to users over
their own queries (07).

## 7. Testing & acceptance criteria

- Unit: fingerprint stability (path ordering, content change, version
  change each flip it); store-and-compare miss on doctored hash
  collision; canonical-JSON byte stability.
- Integration (`-tags devdb`): describe Use Case 1's four renderings →
  expected OIDs (incl. `LIMIT` param = int8, per spec example);
  undetermined-param template yields `SQLETCH201` with hint; version
  pin mismatch yields `SQLETCH200`.
- Cache round-trip: cold `generate` (container) → delete container →
  warm `check` fully offline succeeds; touch schema file → `check`
  correctly demands a DB.
- Acceptance: property test green over the v0.1 corpus on PostgreSQL
  {pinned version}; CI wall time for warm path < 5s (no container).
