---
name: sqletch
description: Write, change, and debug sqletch templates - conditional SQL compiled to typed Go by github.com/moznion/go-sqletch. Use when a project has a sqletch.yaml or .sqletch/ directory, when a .sql file or a //sqletch:query const contains @if-present, @when, @choose, @order-by, @filter-tree or @in, when a SQLETCHnnn or SQLETCHLnnn diagnostic appears, when calling code that sqletch generated (sqletch.Present, Omittable, gen.And / gen.Or filter trees), or when adding sqletch to a Go project.
---

# sqletch

sqletch compiles SQL templates with optional fragments into typed Go. Every
SQL text the generated code can send is prepared against a real database at
compile time. There is no string interpolation and no escape hatch: dynamic
SQL is written only with the constructs below.

## Rules

- Never edit `*.gen.go` or files under `.sqletch/`. Change the template,
  schema, or `sqletch.yaml`, then run `sqletch generate`.
- Never build SQL with `fmt.Sprintf` or string concatenation to get around a
  diagnostic. If the constructs cannot express a query, write two queries and
  choose between them in Go.
- Commit `.sqletch/cache/` together with the generated code.
  Ignore `.sqletch/explain/` and `.sqletch/expanded/` in git.
- Ask the user before you do any of these. Each one removes a protection:
  - pass `--allow-destructive` (it states that the database at
    `database.dsn` is a disposable dev database: sqletch **drops its
    schema**, records its tables in the cache, and runs the schema files
    with all rights of the DSN's account) or `--allow-server-drift`
  - add `-- @policy-optout` (the query then reads across tenants, or whatever
    the policy scopes)
  - add `-- @nullable col: false` (an unchecked claim; a NULL then fails at
    scan time)

## Workflow

1. Read `sqletch.yaml`: `dialect`, `targets` (template patterns and output
   packages), `policies`, `lint`. Read the schema files it lists.
2. Edit the template.
3. Run `sqletch fmt`, then `sqletch generate`. Pass `--config <path>` if
   `sqletch.yaml` is not in the current directory.
4. Fix diagnostics from the code and the `help:` line. `--json` prints them
   as JSON lines on stderr.
5. Run `sqletch explain <Query> --enumerate` to read the SQL of every shape
   when the query has several constructs.
6. Update the callers, then run `go build ./...` and the project's tests.
7. Run `sqletch check`. After a successful `generate` it reports
   `offline: yes`. It also compares the generated files with what
   `generate` would write: after any later edit of a template, the
   schema or `sqletch.yaml`, run `generate` again before `check`
   (SQLETCH323 otherwise). Commit the generated files with the cache.

Exit code 1 means the templates or config need a fix. Exit code 2 means the
environment failed (no Docker, database unreachable): do not change templates
to fix it.

`generate` needs a database only when the committed cache lacks an answer.
With an empty `dsn`, PostgreSQL and MySQL start a Docker container; SQLite
runs in-process and needs nothing.

If `sqletch` is not installed:
`go install github.com/moznion/go-sqletch/cmd/sqletch@latest`. If the project
already requires `github.com/moznion/go-sqletch`, install that version
instead of `latest`, so that the generated code matches the runtime.

## Dialect differences

| | PostgreSQL (16+) | MySQL | SQLite |
|---|---|---|---|
| `-- @param name: type` | omit; types are inferred | **required for every `:param`** | **required for every `:param`** |
| `-- @column name: type` | omit | only with `database.oracle: native`, for expression columns | **required for expression columns** (`count(*)`, `CAST`, ...) |
| `@in` parameter type | array (`text[]`), normally omitted | element type (`varchar(32)`) | element type (`text`) |
| Generated driver | pgx v5 | database/sql | database/sql |

On MySQL, the session `sql_mode` of every connection that runs the generated
queries must exclude `ANSI_QUOTES`, `NO_BACKSLASH_ESCAPES`, `PIPES_AS_CONCAT`,
`HIGH_NOT_PRECEDENCE`, `IGNORE_SPACE` and `REAL_AS_FLOAT`: sqletch reads statements under the
default mode. `q.CheckSQLMode(ctx)` (MySQL packages only) returns an error
wrapping `runtime.ErrMySQLSQLMode` when the session it runs on has one. It
tests one connection: set `sql_mode` in the DSN and call it once at startup.
Do not name a query `CheckSQLMode` (SQLETCH307).

On MySQL, do not write `/*! ... */` or `/*T! ... */` in a template (SQLETCH001).

Annotations go directly after the `-- name:` line. Parameters that only
select a shape (`@when`, `@choose`, `@order-by`, `@filter-tree`) take none.

The examples below are written for PostgreSQL. On MySQL and SQLite, add the
annotations:

```sql
-- name: CountUsersByStatus :many
-- @param tenant_id: integer
-- @column n: integer
SELECT u.status, count(*) AS n
FROM users AS u
WHERE u.tenant_id = :tenant_id
GROUP BY u.status;
```

## Query header and parameters

Each statement starts with `-- name: QueryName :kind` and ends with `;`.

| Kind | Returns |
|---|---|
| `:one` | `(Row, error)`; the driver's no-rows error when absent |
| `:maybe-one` | `(optional.Option[Row], error)`; `None` when absent |
| `:many` | `([]Row, error)` |
| `:exec` | `error` |
| `:execrows` | `(int64, error)` |

Write parameters as `:snake_case`, never `$1` or `?`.

## Constructs

**Terminators differ:** `@if-present` closes with `@endif`; `@when`,
`@choose`, `@order-by` and `@filter-tree` close with `@end`.

| Need | Construct |
|---|---|
| Filter, join, `SET` item or `INSERT` column that the caller may omit | `@if-present(param)` |
| Fragment switched by a value, including `IS NULL` filters | `@when(param = literal)` |
| One of a fixed set of `ORDER BY`, `GROUP BY` or projection expressions | `@choose(param)` |
| Caller-chosen sort by several keys and directions | `@order-by(param)` |
| Caller-built AND/OR conditions | `@filter-tree(param)`; `@filter-tree!(param)` rejects a missing filter |
| Membership in a list | `expr @in(:param)` |

### Optional filters, optional join, fixed sort choices

```sql
-- name: SearchUsers :many
SELECT u.id, u.email, u.status
FROM users AS u

@if-present(organization_id)
JOIN organization_users AS ou
  ON ou.user_id = u.id
 AND ou.organization_id = :organization_id
@endif

WHERE TRUE

@if-present(status)
  AND u.status = :status
@endif

@if-present(created_from, created_to)
  AND u.created_at BETWEEN :created_from AND :created_to
@endif

@choose(sort)
@case(email_asc)
ORDER BY u.email ASC, u.id ASC
@default
ORDER BY u.id ASC
@end

LIMIT :limit;
```

- Each fragment is exactly one conjunct, join, or list item, and a conjunct
  starts with its own `AND`. Two conjuncts need two blocks.
- Put white space behind `@endif` and `@end`. On MySQL and SQLite `@endifAND`
  is one variable name, not the end of the fragment.
- A fragment ends at `@endif`/`@end`. Continue there with `AND`, a comma, the
  next join or the next clause. Text that extends the fragment, such as
  `@endif IS NOT TRUE` or `@endif + 10`, is SQLETCH008.
- If every conjunct is optional, write `WHERE TRUE`.
- Blocks do not nest. Use `@if-present(a, b)` to require both.
- An optional join starts with its whole join keyword inside the block
  (`@if-present(x) LEFT JOIN …`, never `LEFT @if-present(x) JOIN …`); the
  alias of the table before it stays before the block.
- An optional join is `INNER` or `LEFT` and only filters. Its columns may be
  used only in blocks with the same guard, never in the projection.
- The guard parameter must be bound inside its own block and nowhere outside.
- Without `@default`, a `@choose` value is required.
- The caller picks the cases of different `@choose`/`@order-by` blocks
  independently, so every combination must be valid SQL. A projection case
  that selects `u.email` beside a `GROUP BY` case that groups only by
  `u.status` is SQLETCH202.
- On PostgreSQL the type of a parameter is inferred from the fragments that
  are present. If `:at` is compared with a `date` column in the skeleton and
  with a `timestamptz` column in an optional fragment, the shapes disagree
  (SQLETCH211). Write the same cast at every occurrence: `:at::timestamptz`.
- On PostgreSQL an `@order-by` key or an `ORDER BY`/`GROUP BY` case of a
  `@choose` must not sort or group by a result column that is a bare
  parameter (`SELECT :q AS v` with the key `v` or `1`, SQLETCH135). Cast the
  parameter in the select list: `:q::text AS v`. An occurrence that needs
  another type then takes its own cast: `LIMIT :q::bigint`.

### Partial update

```sql
-- name: UpdateUserProfile :execrows
UPDATE users
SET
    updated_at = CURRENT_TIMESTAMP
@if-present(email)
  , email = :email
@endif
@if-present(nickname)
  , nickname = :nickname
@endif
WHERE id = :id;
```

Put the comma at the start of the optional item, and keep at least one
unconditional item.

### Optional INSERT column

Guard the column and its value identically, and put them last:

```sql
-- name: CreateUser :one
INSERT INTO users (
    tenant_id, email, status
@if-present(nickname)
  , nickname
@endif
) VALUES (
    :tenant_id, :email, :status
@if-present(nickname)
  , :nickname
@endif
)
RETURNING id;
```

### Value condition and multi-key sort

```sql
-- name: ListUsersSorted :many
SELECT u.id, u.email, u.created_at
FROM users AS u
WHERE TRUE
@when(include_banned = false)
  AND u.status != 'banned'
@end
@when(nickname_mode = 'unset')
  AND u.nickname IS NULL
@end
@order-by(sort)
@key(created_at)
u.created_at
@key(email)
u.email
@default
ORDER BY u.id ASC
@end
LIMIT :limit;
```

`@when` accepts `=` and `!=` against a string, integer, or boolean literal.
All literals compared with one parameter in a query must be of one kind
(SQLETCH025): the parameter has one Go type. A
parameter that neither binds in SQL nor has a `-- @param` annotation is typed
by the literal; one that binds in SQL or is annotated has that SQL type, and
the literal must be of that type (SQLETCH211). A parameter bound only inside
`@predicate` bodies cannot be a guard parameter (SQLETCH112). A
`@key` body has no `ORDER BY` and no `ASC`/`DESC`; the `@default` body has the
whole clause.

### Caller-built filter

```sql
-- name: FilterUsers :many
SELECT u.id, u.email
FROM users AS u
WHERE TRUE
  AND @filter-tree!(scope)
@predicate(tenant)
u.tenant_id = :scope_tenant_id
@predicate(status_eq)
u.status = :scope_status
@end
ORDER BY u.id
LIMIT :limit;
```

One per query, directly after an unconditional `AND`.

Callers combine the generated predicate constructors with `And` / `Or`.
Only the generated `<Query>Unscoped()` removes the filter. A combination
over an empty list (`gen.And(leaves...)`, `gen.Or(leaves...)` with
`leaves` a `[]gen.<Query><Param>`) does not: the `And` is the zero value
(`runtime.ErrFilterRequired` on `@filter-tree!`, `TRUE` on `@filter-tree`),
and the `Or` returns `runtime.ErrTreeEmptyOr` on both. When the operands
come from a list, return early for the empty list instead of running the
query.

### List membership

```sql
-- name: UsersInStatuses :many
SELECT u.id, u.email
FROM users AS u
WHERE u.tenant_id = :tenant_id
  AND u.status @in(:statuses)
ORDER BY u.id
LIMIT :limit;
```

`@in` is not allowed inside `@if-present` or `@when`. On PostgreSQL write
`= ANY(:param)` there. An empty list matches no rows.

### Where constructs are not allowed

Not inside parentheses, subqueries, CTEs, derived tables, or window clauses. A
guarded fragment may itself contain a subquery. In a `UNION`, `INTERSECT` or
`EXCEPT`, each unparenthesized operand may have optional `WHERE`/`HAVING`
conjuncts, but no optional join and no `@filter-tree`.

## Calling the generated code

```go
q := gen.New(db) // pgx conn, pool or tx; *sql.DB or *sql.Tx on MySQL and SQLite

users, err := q.SearchUsers(ctx, gen.SearchUsersParams{
	Status: sqletch.Present("active"), // zero value: the fragment is left out
	Sort:   gen.SearchUsersSortEmailAsc,
	Limit:  50,
})

n, err := q.UpdateUserProfile(ctx, gen.UpdateUserProfileParams{
	ID:       1,
	Nickname: sqletch.Present(optional.None[string]()), // writes NULL; zero value leaves the column alone
})

sorted, err := q.ListUsersSorted(ctx, gen.ListUsersSortedParams{
	// ORDER BY u.email, u.created_at DESC: first priority innermost
	Sort: gen.ListUsersSortedSortByCreatedAt(
		gen.ListUsersSortedSortByEmail(gen.NewListUsersSortedSortOrder(), runtime.Asc),
		runtime.Desc,
	).Keys(),
	Limit: 50,
})

filtered, err := q.FilterUsers(ctx,
	gen.And(gen.FilterUsersTenant(1), gen.FilterUsersStatusEq("active")),
	gen.FilterUsersParams{Limit: 50},
)
```

- A `@filter-tree` value has the query's own type, `gen.<Query><Param>`
  (`gen.FilterUsersScope`). Build it with that query's predicate constructors,
  `gen.And` / `gen.Or` and `gen.<Query>Unscoped()`. A tree of another query does
  not compile. Neither do `nil` and a bare `gen.And()` / `gen.Or()`: with no
  operand to take the type from, write `gen.Or[gen.FilterUsersScope]()` or
  spread a `[]gen.FilterUsersScope`.
- An `@order-by` selection written in the source uses the key chain above
  (`runtime` is `github.com/moznion/go-sqletch/runtime`): selecting a key
  twice does not compile. Build a selection that depends on run-time input
  as a `[]gen.ListUsersSortedSortKey` of the `…Asc`/`…Desc` constants
  instead; a repeated key there is `runtime.ErrOrderKey`.
- `sqletch.Omittable[T]` (`github.com/moznion/go-sqletch`) means "leave the
  fragment out". `optional.Option[T]` (`github.com/moznion/go-optional`) means
  SQL NULL. An omitted parameter never means `IS NULL`.
- A result column is `Option[T]` if it can be NULL in any shape. An optional
  join or filter never makes it non-null. `sqletch explain <Query>` names
  the reason for each column. A `NOT NULL` column often becomes `Option[T]`
  because of one of these:
  - a table alias used twice, or a bare column name that a `USING` or
    `NATURAL` join merges: give each table its own alias and qualify columns
  - a plain column beside an aggregate without `GROUP BY` (MySQL, SQLite):
    add the `GROUP BY`
  - `max(x)` and other aggregates over a table whose name exists in two
    schemas, unless `x` is `NOT NULL` in both (PostgreSQL): write
    `public.users`
  - `sum(x)` or `avg(x)` (SQLite): NULL when a group holds both `+Inf` and
    `-Inf`. Use `coalesce(sum(x), 0)`
  - a column renamed inside a derived table or CTE (MySQL), or by an alias
    list such as `members AS m(k, org)` (PostgreSQL): rename it in the
    outermost select list instead
  - a `UNION`/`INTERSECT`/`EXCEPT`, or `ROLLUP`/`CUBE`/`GROUPING SETS`
  - a `NOT NULL` constraint added with `NOT VALID` (PostgreSQL 18): add
    `ALTER TABLE … VALIDATE CONSTRAINT` to the schema once the rows comply
  - `RETURNING old.col` of an `INSERT` or `RETURNING new.col` of a `DELETE`
    (PostgreSQL 18): that row does not exist and is NULL. Name the columns
    instead of `old.*`/`new.*`, which makes every column `Option[T]`
  - a cast (PostgreSQL): only a literal, or a cast PostgreSQL ships, to a
    type spelled as a SQL keyword (`'0'::bigint`, `0::numeric`) or with
    `pg_catalog.` (`''::pg_catalog.text`) is non-null. `''::text`,
    `1::text` and `col::int` are not: use `coalesce(<cast>, <literal>)`
- A parameter from a `policies` entry is a separate method argument with its
  own type, such as `gen.TenantID(id)`. The compiler adds the predicate, so do
  not add it to the template. A policy for `select` also scopes a table that
  an `UPDATE` or `DELETE` only reads (`DELETE … USING orders`).
  An `UPDATE` or `DELETE` inside `WITH` that reads the table is `SQLETCH125`
  under a policy for its own kind, too: make it a statement of its own.
- A view over a table that a policy scopes cannot be read (`SQLETCH134`): the
  predicate cannot be added inside the view. Read the table itself. Adding the
  view to the policy's `tables:` or opting out changes what is scoped, so ask
  first. On PostgreSQL the same holds for a child table or partition of a
  scoped table, for its parent, and for a table that has a child in common
  with it: read the table the policy names. On SQLite it holds for an FTS5
  table with `content='<scoped table>'`: join the scoped table by rowid
  (`FROM docs AS d JOIN notes AS n ON n.id = d.rowid WHERE d.body MATCH :q`),
  in a `SELECT` without an outer join, CTE or `IN (SELECT …)`.
- `q.WithTx(tx)` runs queries in a transaction.
- Every query method has an `Explain<Query>` sibling that returns the plan.
  With `runtime.ExplainOptions{Analyze: true}` the statement really runs and
  is rolled back. If the error satisfies
  `errors.Is(err, runtime.ErrExplainRollback)`, that rollback failed or timed
  out: inside `WithTx`, never commit; roll the transaction back yourself (the
  failed rollback has returned, so this is not a concurrent call). On
  `database/sql` the error carries `sql.ErrTxDone` when the transaction ended
  during the call (its context ended, or other code committed it). Without
  `WithTx` on `database/sql`, `runtime.ErrExplainRollbackAbandoned` beside it
  means sqletch's own rollback is still running on its connection; there is
  nothing to roll back.

### Encrypted columns

`encryption.columns` in `sqletch.yaml` lists columns that hold ciphertext of
go-reseal. Their parameters and row fields are the plaintext (`string` or
`[]byte`); generated code encrypts and decrypts. In such a package the
constructor is `gen.New(db, ciphers)`. Get `ciphers` from
`gen.NewCiphers(engine)`, where `engine` is a `*reseal.Engine` or a
`*managed.Engine`.

Every query that stores or returns the value also has to give the `record`
columns (SQLETCH138), and no query can search or sort by it (SQLETCH137).
On MySQL and SQLite, annotate the parameter with the column's type
(`-- @param email: blob`). When the database generates an id of the record,
generate it in the application instead. If the encrypted column is nullable,
you can also insert the row without it and set it with an `UPDATE` in the
same transaction.

## Common diagnostics

| Code | Fix |
|---|---|
| SQLETCH001 | Fix the construct's syntax. If the message says "directly follows", put a space before the `:param`; if it says "directly in front of", put one after it; if it says "joins", put white space before the construct and after its end marker. |
| SQLETCH006, SQLETCH007 | The construct is in a position that does not allow it. Move it to the top level of the statement. |
| SQLETCH008 | Start the optional conjunct with `AND`, or the optional list item with a comma. If the message says "is followed by": after `@endif`/`@end` continue with `AND`, a comma, the next join or the next clause; move any other text into the item it belongs to. If it says "start at its join keyword" or "start with its join keyword": begin the block with `JOIN`/`LEFT JOIN` and move the rest before it. |
| SQLETCH011 | Replace `$1` or `?` with `:name`. |
| SQLETCH012 | Replace nested blocks with `@if-present(a, b)`. |
| SQLETCH025 | Write every `@when` literal for the parameter in one kind (string, integer or boolean), or compare a separate parameter. |
| SQLETCH102 | Split the block so that each holds one conjunct or item. |
| SQLETCH110 | The guard parameter is also bound outside its block. Remove the guard, or use another parameter. |
| SQLETCH111 | The guard parameter is not bound in its block. Bind it, or use `@when`. |
| SQLETCH113 | Add `WHERE TRUE` (`sqletch fmt` does it). |
| SQLETCH114 | Qualify the column with its table alias. |
| SQLETCH115, SQLETCH117 | The column belongs to an optional join. Guard the reference identically, or make the join unconditional. Replace `SELECT *` and PostgreSQL `RETURNING *` by the columns of the other tables. SQLETCH115 also covers the relation itself: its row (`ou IS NOT NULL`, `count(ou)`, `to_jsonb(ou)`, `ou.*` in an expression), `FOR UPDATE OF ou`, a MySQL `DELETE ou, u FROM …`, and a later `USING (k)`/`NATURAL` join that takes its column from it: write that join with `ON` (on SQLite also when the optional table only stands in front of the one that has the column). An unqualified name in a subquery counts too when only the optional join has it: qualify every column in a subquery, and on SQLite do not reuse the alias of an optional join there. An unqualified name beside a table function or a `SELECT *` CTE or derived table is not detected: run `check --exhaustive`. If a required table that has the column exists under the same name in another PostgreSQL schema without it, state the schema (`public.docs`). |
| SQLETCH118 | Keep one unconditional `SET` or `INSERT` item. |
| SQLETCH119 | Guard the `INSERT` column and value identically, in the same order, at the end. |
| SQLETCH124, SQLETCH125 | A policy cannot scope this query. Usual causes: the scoped table is in a subquery or CTE, behind an optional join, on the nullable side of an outer join next to a `CROSS JOIN`, `NATURAL` or `USING` join (give every join its own `ON`), or has a column alias list (`orders AS o(x, y)`; rename in the select list), or is a SQLite virtual table read in function form (`FROM docs(:q)`; write `FROM docs WHERE docs MATCH :q`), or text that is not a clause of its own follows a `@choose`/`@order-by` that can emit nothing. Another cause: the query uses the policy parameter's name for an `@in` list, a guard, a `@when` value or a control parameter (rename the query's own parameter). On SQLite also a plain `INSERT` or `UPDATE` of a table with a constraint `ON CONFLICT REPLACE` (write `INSERT OR ABORT`, `UPDATE OR ABORT`). Restructure the query (`12-policies.md`); do not opt out without asking. |
| SQLETCH134 | The query reads a view over a table that a policy scopes. Read the table directly. If the message says the snapshot does not know what the view reads, or was taken by an older sqletch, run `sqletch generate` against the dev database. Where the hint says so, delete `.sqletch/cache/catalog.json` first (MySQL: the account also needs `SHOW VIEW` on the view and a right on the tables behind it). For a child table or partition (PostgreSQL) or a MERGE table (MySQL), read the table the policy names. If the message says that a MERGE table maps its columns by position, its column list (order, names, types, collations) differs from a member's, or the account may not see all of it: read the members, and report the difference or the missing right. If the message says the snapshot does not hold the relation (another MySQL database, a foreign table), sqletch cannot see what it reads: read a table of the schema instead, or ask. Do not add the view or table to the policy or opt out without asking. |
| SQLETCH135 | A sort key or an `ORDER BY`/`GROUP BY` case reads a result column that is a bare parameter. Cast it in the select list: `:param::text AS name`, and give an occurrence that needs another type its own cast (`LIMIT :param::bigint`). If the item is `"?column?"`, write `:param::text AS "?column?"`. |
| SQLETCH136 | A policy's `tables:` in `sqletch.yaml` names a table or view that the schema does not have and no query reads or writes (a foreign table or a table of another database counts once a query names it; a CTE of that name does not). Correct the name (the hint lists similar ones). Do not remove the entry or the policy without asking: the name is probably a misspelling of a table that must be scoped. |
| SQLETCH137 | The column is encrypted (`encryption` in `sqletch.yaml`, `16-column-encryption.md`). A query can only store one parameter or `NULL` in it, return it from its own select list, and test it with `IS [NOT] NULL`. Search, sort and format in Go, or ask for a column with a keyed hash (HMAC) of the value, which shows which rows have equal values; never store a plain hash. Do not add the query to `raw_queries` without asking: such a query can store plaintext. |
| SQLETCH138 | The query does not identify the record of an encrypted value. `INSERT`: store every `record` column from a parameter. `UPDATE`: add `AND col = :col` for every `record` column, outside of optional blocks. `SELECT`/`RETURNING`: return the `record` columns too. Never update a `record` column, also not as `rowid`/`_rowid_`/`oid` (SQLite) or `_rowid` (MySQL). |
| SQLETCH139 | The `encryption` block does not fit the schema. Correct the name, or give the column a binary type without a default. Declare the column of a table, never of a view, and give each column its own `purpose`. Do not change `purpose`, `key_name` or `record` of a column that has data: the stored values would be unreadable. |
| SQLETCH201 | PostgreSQL cannot infer the type. Add a cast: `:param::text`. |
| SQLETCH202 | The database rejected the SQL. Check names and types against the schema files. If the message names two cases, those cases of different `@choose`/`@order-by` blocks do not fit together. |
| SQLETCH203 | The cache came from another server version. Ask whether to regenerate the whole cache or to match the version. |
| SQLETCH204 | sqletch refused to use the database at `database.dsn` (it drops the schema there and records the database's tables in the cache). Ask the user; an empty `dsn` uses a disposable database. As a warning: the DSN's account has rights beyond that database and the schema files run with them; tell the user. |
| SQLETCH205 | `check --exhaustive` found a committed cache file that differs from the database. Delete the file or files the hint names and run `sqletch generate`; never edit cache JSON by hand. |
| SQLETCH206 | The MySQL dev database session has a `sql_mode` that changes how statements are parsed (the message names the modes). Remove a `SET sql_mode` from the schema files; when the server's global `sql_mode` has them, ask the user to remove them there. An empty `dsn` uses a disposable database. |
| SQLETCH208 | A schema file left the dev database session in a state where statements are read differently (`standard_conforming_strings`, `transform_null_equals`, `client_encoding` on PostgreSQL; `character_set_client` on MySQL), or on another MySQL database. The message names the setting. Remove the `SET` or `USE` from the schema files; dump MySQL schemas without `--databases`. When no schema file has it, it is a default of the database, account or server: ask the user to remove it there. |
| SQLETCH207 | The committed `catalog.json` comes from an older sqletch release (older nullability rules). Run `sqletch generate` (it needs the dev database once), then `sqletch check` again, and commit the cache and the generated files. |
| SQLETCH210 | The result columns differ between shapes. Give every `@choose` projection case the same names and types, and cast a projected parameter (`:param::text`). |
| SQLETCH211 | A parameter has different types in different shapes: write the same cast at every occurrence. Or a `@when` literal does not agree with the type of a parameter that also binds in SQL: write a literal of that type (string for text, integer for numbers, `true`/`false` for booleans; MySQL `BOOLEAN` is an integer), or compare a separate control parameter. |
| SQLETCH213, SQLETCH216 | The annotation contradicts the database. Correct or remove it. |
| SQLETCH311 | Add the missing `-- @param` or `-- @column`, or cast to a supported type. |
| SQLETCH322 | A SQLite schema file names a database file (`ATTACH`, `VACUUM`) or creates something in the temp schema (`CREATE TEMP …`, `CREATE … temp.x`). Create the relation in the main database, or remove the statement. |
| SQLETCH323 | A generated file is out of date, missing or left over. Run `sqletch generate`, then `sqletch check` again. Never edit a `*.gen.go` file. When the message says that no target writes into the directory any more (a target was removed or moved), `generate` does not remove the files: switch the callers to the current package and delete the reported generated files. |

`SQLETCHLnnn` codes are performance warnings. Prefer the rewrite in `help:`; if
the finding is intended, add `-- @nolint SQLETCHL003 (reason)` after the header.

## Adding sqletch to a project

Minimal `sqletch.yaml`:

```yaml
version: 1
dialect: postgres        # postgres | mysql | sqlite
server_version: "16.15"  # pin the patch release the project runs
schema:
  files: [db/schema.sql] # plain DDL, not migrations with down steps
targets:
  - queries: [queries/*.sql]
    output:
      package: gen
      path: gen
```

Unknown keys are errors and `${VAR}` is not expanded. Add `sqletch check` to CI;
it needs no database while the committed cache is complete, and it fails
(SQLETCH323) when the committed generated files are not what `generate` writes. sqletch can run
beside sqlc: generate into a different package and share the connection.

## Full manual

sqletch is v0.x and may change between releases. When this file does not
answer a question or disagrees with the tool, read the manual of the version
the project uses:

```console
$ ls "$(go list -m -f '{{.Dir}}' github.com/moznion/go-sqletch)/docs/manual"
```

If the module is not in `go.mod`, read
<https://github.com/moznion/go-sqletch/tree/main/docs/manual>.

| Chapter | Read it for |
|---|---|
| `02-template-language.md` | every construct, its slots and limits |
| `03-annotations.md` | `@param`, `@column`, `@nullable`, `@timeout`, `@nolint`, policy annotations |
| `04-dialects.md` | type mapping, MySQL native oracle, SQLite limits |
| `05-config.md` | `sqletch.yaml` keys, several output packages |
| `07-runtime-and-generated-code.md` | runtime errors, timeouts, `Explain<Query>`, `CheckSQLMode` |
| `08-diagnostics.md` | every diagnostic code |
| `10-sqlc-migration.md` | porting sqlc queries |
| `12-policies.md` | tenant scoping and other policies |
| `14-performance-lints.md` | `SQLETCHLnnn` rewrites |
| `15-nullability.md` | why a column is `Option[T]` |
| `16-column-encryption.md` | columns encrypted with go-reseal |
