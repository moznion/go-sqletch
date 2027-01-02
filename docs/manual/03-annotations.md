# Type annotations

Annotations are ordinary SQL comments inside a query (they stay in the
emitted SQL verbatim). Most exist because not every database tells the
compiler every type; the rest declare what the compiler cannot know
(a nullability invariant, a policy exemption, a deadline, a lint
suppression).

## `-- @param name: type`

```sql
-- name: UsersInStatuses :many
-- @param tenant_id: bigint
-- @param statuses: varchar(32)
SELECT ...
```

| Dialect | Role |
| --- | --- |
| PostgreSQL | Optional **assertion**. The oracle infers parameter types itself; an annotation that disagrees is an error (SQLETCH213) — never a silent override. Useful as documentation and drift protection. |
| MySQL | **Mandatory** for every bind parameter. `COM_STMT_PREPARE` does not type parameters. |
| SQLite | **Mandatory** for every bind parameter. `sqlite3_prepare` does not type parameters. |

Control-only parameters (`@when`/`@choose`/`@order-by`/`@filter-tree`
selectors that never bind) need no annotation — they never reach the
database.

Type names are dialect type names, case-insensitive, length arguments
ignored (`varchar(16)` ≡ `varchar`). MySQL understands `unsigned`
(`bigint unsigned` → `uint64`). On expanding dialects the `@in`
parameter's annotation gives the **element** type — the Go field is a
slice of it.

A missing mandatory annotation, an annotation for a parameter that the
query does not have, and an unknown type name are SQLETCH311. SQLite
knows no unknown type names: it maps any name by its affinity rules.

## `-- @column name: type`

```sql
-- name: TenantActivity :many
-- @column actions: integer
SELECT a.tenant_id, count(*) AS actions ...
```

SQLite reports no declared type for expression columns (`count(*)`,
computed values, `CAST` included). Such columns require a `@column`
annotation naming the result column; direct table columns never need
one (their declared type flows through the affinity rules). Missing or
unknown annotations are diagnostics naming the exact column
(SQLETCH311).

The [native MySQL oracle](04-dialects.md) requires the annotation for
expression columns too (SQLETCH214 without it). Where the database
reports the column's type, the annotation is an assertion on every
dialect: one that disagrees is an error (SQLETCH216).

## `-- @policy-optout: name (reason)`

```sql
-- name: ListAllOrdersForBackfill :many
-- @policy-optout: tenant_scope (batch job; runs outside any tenant)
SELECT ...
```

Exempts one query from one [cross-query policy](12-policies.md). The
parenthesized reason is mandatory (SQLETCH001 without it); naming a
policy that does not exist or does not apply to the query is
SQLETCH126. Like every annotation it must follow the `-- name:` header
and stays in the skeleton verbatim.

## `-- @policy-apply: name`

```sql
-- name: CountAuditLogs :one
-- @policy-apply: tenant_scope
SELECT count(*) AS total FROM audit_logs;
```

Acknowledges that a [cross-query policy](12-policies.md) scopes this
query. It **changes nothing**: the conjunct is woven whether or not the
annotation is present. Its purpose is to make the query's scoping
readable in the template file — and to satisfy a policy declared with
`require_annotation: true`, which fails an unannotated query with
SQLETCH127.

A trailing `(reason)` is optional, unlike the opt-out's: an
acknowledgment claims no exemption, so there is nothing to justify.
Naming a policy that does not exist or does not apply to the query is
SQLETCH126, as is carrying both this and `-- @policy-optout` for one
policy.

## `-- @timeout <duration>`

```sql
-- name: AllAuditActions :many
-- @timeout 30s
SELECT a.action, count(*) AS occurrences FROM audit_logs AS a GROUP BY a.action;
```

Bounds the generated method with a context deadline: the method wraps
its `ctx` in `context.WithTimeout` before calling the driver and keeps
it until the rows are scanned, so a statement that outlasts the
deadline is interrupted by the driver and the call fails. The value is
a positive Go duration (`500ms`, `2s`, `1m30s`). A caller's own
shorter deadline still wins — the generated deadline only ever
tightens. The error on expiry is the driver's own, returned unchanged
— `context.DeadlineExceeded` on pgx (default) and MySQL,
`sqlite3.INTERRUPT` on SQLite, SQLSTATE 57014 with pgx's cancel-request
handler; see [the per-driver table](07-runtime-and-generated-code.md#timeouts-and-cancellation-what-the-driver-returns).

`-- @timeout none` opts the query out of `query_timeout.default` (see
[the config reference](05-config.md#field-notes)); without a default
it is the same as no directive. A malformed, non-positive, or repeated
`@timeout` is SQLETCH017 — never a silent fallback to "no deadline".
The timeout is a runtime property only: it changes no rendering and no
verification. Like every annotation, the comment stays in the skeleton
verbatim, so editing it re-keys the query's oracle cache entries (one
cold `generate`).

## `-- @nullable column: true|false`

```sql
-- name: BooksWithAuthor :many
-- @nullable author_name: false
SELECT b.id, a.name AS author_name
FROM books AS b LEFT JOIN authors AS a ON a.id = b.author_id
WHERE a.id IS NOT NULL;
```

Forces a result column's nullability, overriding the
[analysis](15-nullability.md): `false` makes
the row field a plain `T`, `true` an `optional.Option[T]`. It is the
in-template spelling of an [`overrides`](05-config.md#field-notes)
entry in sqletch.yaml, with the same meaning — keep the declaration
next to the SQL whose invariant it states.

- One result column per directive, named by its output name (the
  alias, if any), lowercase like `@column`. The value is the lowercase
  literal `true` or `false`. Anything else, or a second `@nullable`
  for the same column, is SQLETCH018 and overrides nothing.
- It applies in every shape of the query, like a config override.
- A column's nullability is declared in exactly ONE place: the same
  query and column in sqletch.yaml's `overrides` as well is SQLETCH319
  — even when the two agree.
- A directive naming no result column is SQLETCH312 (a warning — the
  override is dead); one matching several same-named columns forces
  all of them and is SQLETCH313.
- It is an assertion the compiler cannot check. A wrong `false`
  surfaces at run time as the driver's scan error on the first NULL
  (never a silent zero value); a wrong `true` only loosens the type.
- Like every annotation, the comment stays in the skeleton verbatim, so
  adding or editing one re-keys the query's oracle cache entries (one
  cold `generate`).

## `-- @nolint CODE[, CODE…] (reason)`

```sql
-- name: ActionCounts :many
-- @nolint SQLETCHL003 (one row per distinct action)
SELECT action, count(*) FROM audit_logs GROUP BY action;
```

Suppresses [performance lints](14-performance-lints.md)
(SQLETCHL001–L005) for this one query, in every shape. The trailing
reason is optional but recommended — it is what a reviewer reads.

- Only performance-lint codes may be named. A structural, oracle, or
  configuration code, an unknown code, or a malformed directive is
  SQLETCH016, and the directive then suppresses nothing at all.
- Unlike golangci-lint's `//nolint`, the codes are mandatory (a bare
  `-- @nolint` would hide every lint added later) and follow a space,
  not a colon: `-- @nolint:SQLETCHL003` is SQLETCH016 too.
- An `@nolint` whose lint does not fire on the query is a warning
  (SQLETCHL006): delete it, so the lint can catch the next regression.
- Like every annotation it follows the `-- name:` header and stays in
  the skeleton verbatim (adding one changes the query's rendered SQL,
  so the next `generate` re-verifies it).
