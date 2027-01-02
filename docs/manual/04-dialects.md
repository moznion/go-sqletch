# Dialects

One dialect per generation target (`dialect:` in sqletch.yaml).
Templates use `:name` parameters everywhere; the compiler owns
placeholder emission per dialect. The soundness model is identical
across dialects — what differs is how much the database tells the
compiler for free, and the generated driver flavor.

| | PostgreSQL | MySQL | SQLite |
| --- | --- | --- | --- |
| Tier | 1 (oracle infers everything) | 2 (annotation-assisted) | 2 (annotation-assisted) |
| Dev database | container or DSN | container or DSN; **or none** (`database.oracle: native`) | **in-process; nothing external** |
| `server_version` pin | dotted prefix (e.g. `"16"`, `"16.15"`) | dotted prefix (e.g. `"8.4"`, `"8.4.11"`) | dotted prefix (e.g. `"3"`, `"3.50"`) |
| Parameter types | inferred (Describe) | `-- @param` mandatory | `-- @param` mandatory |
| Result types | wire protocol | wire protocol | declared types / affinity; `-- @column` for expressions |
| Placeholders | `$n` (shared params reuse a number) | `?` per occurrence | `?` per occurrence |
| `@in` | `= ANY($n)`, one shape | `IN (?, …)`, arity in the shape key | `IN (?, …)`, arity in the shape key |
| Generated driver | pgx v5 | database/sql | database/sql |
| Plan check | `EXPLAIN (GENERIC_PLAN)` | prepared `EXPLAIN`, all params NULL | prepare is the plan check |

## PostgreSQL

- Requires server 16+ (`EXPLAIN (GENERIC_PLAN)`).
- Generated code speaks pgx v5; `DBTX` matches sqlc's pgx flavor, so a
  `pgx.Conn`, `pgxpool.Pool`, or `pgx.Tx` — including one shared with
  sqlc-generated code — satisfies it.
- `numeric` maps to `float64` (documented lossy choice); cast in SQL
  for exact decimals.
- Enums (`CREATE TYPE … AS ENUM`) bind and scan with no cast: each
  enum a package uses becomes a named string type in `enums.gen.go`,
  with one constant per label (`AuditSeverityWarning AuditSeverity =
  "warning"`). Nullable and guarded positions wrap it as usual
  (`optional.Option[AuditSeverity]`, `sqletch.Omittable[…]`). The type
  does not close the value set: the server rejects an unknown label at
  execution time (SQLSTATE 22P02), and a label added later with
  `ALTER TYPE … ADD VALUE` works without regenerating. Arrays of
  enums (including `@in` on an enum column), domains, and composite
  types are not mapped (SQLETCH311).
- When the oracle cannot type a parameter (SQLETCH201), add a cast:
  `:v::text`.

## MySQL

- Grammar frontend is the TiDB parser; templates must parse under it.
- A parenthesized query with a `WITH` of its own directly behind another
  `WITH` (`WITH a AS (…) (WITH b AS (…) SELECT …)`) is refused: that
  parser loses the inner clause. Put its entries into the outer list.
- `database.dsn` uses the go-sql-driver format
  (`user:pass@tcp(host:port)/db`). Empty = testcontainers.
- `-- @param` on every bind parameter (SQLETCH311 names the missing
  one). `TEXT` vs `BLOB` and signedness map to `string`/`[]byte` and
  `int*`/`uint*` faithfully.
- The plan check prepares `EXPLAIN <query>` and executes it with all
  parameters NULL — EXPLAIN plans without touching data.
- Generated code uses `database/sql`; bring any MySQL driver
  (`go-sql-driver/mysql` is the tested one; add `parseTime=true` for
  `time.Time` scans).
- Templates are read under the default `sql_mode`. The effective
  session `sql_mode` of every connection that executes generated
  queries must exclude the six modes that change how the server parses
  a statement; with one of them the server executes a statement sqletch
  did not verify:

  | Mode | What the server reads differently |
  |---|---|
  | `ANSI_QUOTES` | `"…"` is an identifier, not a string |
  | `NO_BACKSLASH_ESCAPES` | a backslash does not escape the next character, so a string ends at another quote |
  | `PIPES_AS_CONCAT` | `\|\|` is string concatenation, not `OR` |
  | `HIGH_NOT_PRECEDENCE` | `NOT a BETWEEN b AND c` is `(NOT a) BETWEEN b AND c` |
  | `IGNORE_SPACE` | `count (x)`, with a space, is the built-in function even when a stored function of that name exists |
  | `REAL_AS_FLOAT` | the type name `REAL` (`CAST(x AS REAL)`, a column type) is `FLOAT`, not `DOUBLE` |

  The combination mode `ANSI` contains four of them. The session value
  is what counts: a connection pool's initializer or the DSN can
  override the server default. The generated `CheckSQLMode` method
  refuses a session that has one
  ([Checking the MySQL sql_mode](07-runtime-and-generated-code.md#checking-the-mysql-sql_mode)).
- The dev database is held to the same rule. Its connection takes the
  session `sql_mode` from the server's global value (session variables
  in `database.dsn` are not applied); when that value has one of the
  six modes, or a schema file sets one, nothing is described and the
  run fails with SQLETCH206.
  The container sqletch starts for an empty `dsn` runs the default
  mode.

### The native oracle backend (`database.oracle: native`)

MySQL is the one dialect with no embeddable real engine, so it is the
one dialect sqletch offers a **native-inference** oracle for: type
answers come from sqletch's own name resolution over a catalog built
from your schema DDL, and a cold `generate`/`check` needs **no Docker
and no DSN at all**. Every answer it gives is continuously proven
byte-identical to a real MySQL server's over a committed corpus — and
anything it cannot prove, it refuses:

```yaml
dialect: mysql
server_version: "8.4"        # the semantics being modeled (>= 8.0.19)
database:
  oracle: native             # no dsn — there is no server to point at
```

The discipline, relative to the server backend:

- **Schema files must be plain DDL**: `CREATE TABLE`, `DROP TABLE`,
  and `SET` statements only. `ALTER TABLE`, views, generated columns,
  spatial columns, and tables of a second database (`archive.users` beside `users`) are
  refused (`SQLETCH215`), and so is a `SET sql_mode` that changes how MySQL
  parses (`ANSI_QUOTES`, `NO_BACKSLASH_ESCAPES`, …) or that is computed or taken from a variable other than a saved `@@sql_mode` — consolidate migrations into a
  dump, or use the server backend.
  A comment `/*!NNNNN … */` takes effect
  when `server_version` has reached that version; when a short
  `server_version` leaves it open (`80410` against `"8.4"`), it is
  refused too.
- **Expression result columns** (`count(*)`, arithmetic, `concat`)
  need an `AS` alias *and* a `-- @column alias: type` annotation
  (`SQLETCH214` otherwise). Direct column references are typed from
  the catalog with no annotation. `-- @param` stays mandatory exactly
  as on the server backend.
- **Subqueries, derived tables, and `ENUM`/`SET` projections are
  outside the modeled subset** and refused with `SQLETCH214`; the
  diagnostic names the rewrite or the escape hatch. Refusing more
  than the server is the design: the native backend never guesses.
- **Only the built-in functions of MySQL 8.4 are known.** A call of any
  other function is refused with `SQLETCH214`, and so is a spelling that
  MySQL reads as a stored function (`` `now`() ``, `count (x)`); a wrong number of arguments is `SQLETCH202`.
- **`check --exhaustive` proves preparation, not planning**: there is
  no planner, so the `EXPLAIN` leg needs a server-backed run (the
  summary says so). `explain --analyze` likewise requires the server
  backend.
- A wrong `-- @column` annotation is reported (`SQLETCH216`) whenever
  an oracle answer exists to check it against; the oracle wins.

The cache is backend-agnostic: entries written natively and entries
written by a server are byte-identical for the same inputs, so teams
can mix backends (native on laptops and CI, a server run for the
EXPLAIN-grade exhaustive pass) against one committed cache.

## SQLite

- **No Docker, no server**: the oracle runs the real SQLite (compiled
  to WASM, executed in-process). `database.dsn` is a database file
  path, resolved relative to sqletch.yaml; empty = a temp file.
- The dev database file is disposable: sqletch drops every table and
  view before applying the schema.
- Because the engine runs in-process with filesystem access, schema
  files and queries may not name other database files: `ATTACH`/
  `DETACH`, `VACUUM` (including `VACUUM INTO`), and the
  `temp_store_directory`/`data_store_directory` pragmas are refused
  (SQLETCH322 in a schema file; SQLETCH202 in a query). Declare every
  table in the main database: a schema file may not create anything in
  the temp schema either (`CREATE TEMP TABLE`, `CREATE VIEW temp.x`;
  SQLETCH322). Such a relation exists only on the connection that
  created it, and it hides a table or table function of the same name.
  The restriction applies when the schema files run. In a project
  without policies, `generate` and plain `check` do not run them again
  for a cache that an older version wrote from such a schema; `check
  --exhaustive` does and reports the statement.
- Prepare compiles through SQLite's planner, so prepare alone is the
  full validity check; errors carry exact byte offsets.
- Types follow the declared-type affinity rules with two deliberate
  carve-outs, which match the **whole** declared type (length arguments
  aside), unlike the affinity rules themselves: `BOOL`/`BOOLEAN` →
  `bool`, and `DATE`/`DATETIME`/`TIMESTAMP`/`TIMESTAMPTZ`/`TIME` →
  `time.Time`. A declaration that merely contains one of those words
  (`LIFETIME`, `CANDIDATE`) keeps SQLite's own NUMERIC affinity.
  `NUMERIC`/`DECIMAL` → `float64` (lossy, as elsewhere).
  Expression columns need `-- @column` ([annotations](03-annotations.md)).
- Grammar frontend is rqlite/sql. Known gaps versus the newest SQLite
  grammar surface as parse diagnostics: `RIGHT`/`FULL JOIN` (3.39+)
  are unsupported, and a few non-reserved keywords (e.g. `ACTION`)
  must be quoted (`"action"`) to use as identifiers, except as a
  column name after a dot (`a.action`).
- Generated code uses `database/sql`; the tested driver is
  `github.com/ncruces/go-sqlite3/driver` (pure Go), but any SQLite
  driver works.
