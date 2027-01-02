# The template language

A sqletch template is **plain SQL with a small, fixed vocabulary of
constructs attached at fixed grammatical positions**. It is not a text
template: there is no interpolation, no loops, no nesting, and no way
to reach the database with SQL text that the compiler has not already
verified. Everything outside a construct is the **skeleton** — emitted
byte-for-byte, never reformatted.

The design bargain: constructs are only allowed where deleting or
inserting a fragment provably cannot change the meaning of anything
around it. In exchange, sqletch verifies *every reachable shape* of the
query against a real database at compile time. When a template won't
compile, the diagnostic names the rule and the rewrite
([diagnostics reference](08-diagnostics.md)).

This chapter documents every construct, with a worked example for each.

## How to read this page

Most constructs are shown as three blocks:

1. **Template** — what you write.
2. **Go** — the API `sqletch generate` produces for it.
3. **Composed SQL** — what the database actually receives, for one or
   two representative *shapes*.

The composed SQL blocks are real output, taken from
`sqletch explain --enumerate`. Two consequences are visible in them and
worth knowing up front:

- Fragments that are switched off leave **blank lines** behind. The
  composer joins fragments with newlines, so an inactive fragment
  contributes nothing but its line break. This is deliberate:
  composition is byte-deterministic per shape, and blank lines are free.
- **Guarded predicates get parentheses.** `AND (u.status = $1)` — a
  fragment can never regroup its neighbours' meaning, whatever it
  contains.

Terminology used throughout:

- **shape** — one combination of construct choices (which guards are
  on, which `@choose` case is selected, …). Every reachable shape is
  statically verified.
- **slot** — a grammatical position where a construct is allowed. Slots
  are the reason verification does not have to enumerate every shape.
- **guard set** — the set of conditions under which a fragment is
  emitted. Used by rule R3 to decide which references are legal where.

## Contents

1. [Query headers](#1-query-headers)
2. [Parameters](#2-parameters)
3. [Where templates live](#3-where-templates-live)
4. [`@if-present` — optional fragments](#4-if-present--optional-fragments)
5. [`@when` — value-conditioned fragments](#5-when--value-conditioned-fragments)
6. [`@choose` — one of a closed set](#6-choose--one-of-a-closed-set)
7. [`@order-by` — multi-key sorting](#7-order-by--multi-key-sorting)
8. [`@filter-tree` — caller-composed boolean trees](#8-filter-tree--caller-composed-boolean-trees)
9. [`@in` — variable-arity membership](#9-in--variable-arity-membership)
10. [Slot reference](#10-slot-reference)
11. [The rules, informally](#11-the-rules-informally)
12. [What is deliberately not expressible](#12-what-is-deliberately-not-expressible)

---

## 1. Query headers

Every statement in a template starts with an sqlc-style header naming
the query and its result kind. Template files are listed in
`sqletch.yaml` under a target's `queries:`.

**Template**

```sql
-- name: GetUserProfile :one
SELECT u.id, u.email, u.nickname, u.org_id
FROM users AS u
WHERE u.id = :id;
```

**Go**

```go
row, err := q.GetUserProfile(ctx, gen.GetUserProfileParams{ID: 42})
```

Result kinds — constant per query, never dynamic:

| Kind | Generated return | Notes |
|------|------------------|-------|
| `:one` | `(Row, error)` | `pgx.ErrNoRows` / `sql.ErrNoRows` when absent |
| `:maybe-one` | `(optional.Option[Row], error)` | zero or one row; `None` when absent — no error |
| `:many` | `([]Row, error)` | slice, possibly empty |
| `:exec` | `error` | no result columns |
| `:execrows` | `(int64, error)` | affected row count |

Rules:

- One statement per header (`SQLETCH005` otherwise), and a header
  before every statement (`SQLETCH003`).
- Query names are unique within one target of `sqletch.yaml`
  (`SQLETCH004`). Two targets may use the same name.
- The name maps to a Go identifier: `GetUserProfile` →
  `(*Queries).GetUserProfile`, `GetUserProfileParams`,
  `GetUserProfileRow`.
- SQL comments are legal anywhere the dialect allows them and are
  **preserved verbatim** in the composed SQL — including the `-- @param`
  and `-- @column` directives ([type annotations](03-annotations.md)).
  On MySQL, `/*! … */` and `/*T! … */` are refused (`SQLETCH001`): the
  server executes the content of the first, and the parser sqletch uses
  reads the content of the second as SQL, which the server does not.

---

## 2. Parameters

Parameters are always named: `:name`, snake_case. Writing `$1` or `?`
directly is an error (`SQLETCH011`) — sqletch owns placeholder
numbering, because it is what makes composition deterministic. A
PostgreSQL cast (`::text`) is not a parameter; the lexer distinguishes
the two.

### Required vs. optional (rule R9)

You never declare this — it follows from where the parameter binds:

| Where the parameter binds | Generated field |
|---------------------------|-----------------|
| anywhere outside a guard | **required**, plain type (`Limit int64`) |
| only inside fragments guarded by *itself* | **optional**, Omittable (`Status sqletch.Omittable[string]`) — the zero value omits the fragment |
| only inside fragments guarded by *other* parameters | required; the value is simply unused when those fragments are off |
| only inside `@choose` cases / `@order-by` keys | required; unused when that case/key is not selected |
| only in a `@when` condition (never in SQL), no `-- @param` annotation | required, typed by the literal |
| in a `@when` condition, and in SQL or with a `-- @param` annotation | required, typed by the SQL type; the literal must agree with it ([§5](#5-when--value-conditioned-fragments)) |
| only inside `@predicate` bodies | no field: an argument of the predicate's constructor. It cannot be a guard parameter (`SQLETCH112`) |

Two consequences worth internalising:

- A parameter that binds *both* inside and outside its own guard is
  required, so guarding on it would be vacuously true → `SQLETCH110`.
- Every `@if-present` guard parameter must bind somewhere inside the
  fragments it guards, otherwise its Go type is uninferable →
  `SQLETCH111`. Pure control parameters are `@when`'s job.

An omitted `Omittable` means *"omit this fragment"*, never *"match SQL
NULL"*. To filter for `IS NULL`, use
[`@when`](#5-when--value-conditioned-fragments). To *write* `NULL`, see
the next section.

### Nullable value parameters

When **every** place a parameter binds is the whole value written into
a nullable column — an `INSERT … VALUES` item with an explicit column
list, or a single-column `UPDATE … SET` item, optionally wrapped in
casts or parentheses — its type becomes `optional.Option[T]` and
`None` binds SQL `NULL`. This is read from the catalog; there is
nothing to annotate.

| Template (`bio` nullable, `email` NOT NULL) | Generated field |
|---|---|
| `SET bio = :bio` | `Bio optional.Option[string]` — `None` writes NULL |
| `SET bio = :bio::text` | same (casts are looked through) |
| `SET bio = lower(:bio)` | `Bio string` — an expression, not a direct value |
| `@if-present(bio)` `, bio = :bio` `@endif` | `Bio sqletch.Omittable[optional.Option[string]]` — omitted leaves the column alone, `Present(None)` writes NULL |
| `SET email = :email` | `Email string` |

A parameter that also binds anywhere else (a `WHERE` predicate, an
upsert's `DO UPDATE SET` arm, an expression) stays a plain value, and
writes into a view never derive (a view's catalog nullability does not
carry its base table's constraint). For upserts, reference the
proposed row (`DO UPDATE SET bio = EXCLUDED.bio`; MySQL `new.bio`) so
the parameter binds only in `VALUES`.

### Parameter types

On PostgreSQL the oracle types every parameter for you. On MySQL and
SQLite the protocol does not type parameter slots, so every bind
parameter needs a `-- @param name: type` directive; expression result
columns on SQLite need `-- @column`. The full rules — including what an
annotation means for an `@in` parameter per dialect — are in
[type annotations](03-annotations.md).

On PostgreSQL the server infers the type from the places that use the
parameter, and an optional fragment may be one of them. Without the join
below, `:at` would be compared as `date`; with it, as `timestamptz`:

```sql
@if-present(org_id)
JOIN members AS m ON m.user_id = u.id AND m.org_id = :org_id AND m.joined_at <= :at
@endif
WHERE u.due_on < :at
```

`sqletch check` rejects this (SQLETCH211). Write the same cast at every
occurrence, e.g. `:at::timestamptz`. Parameters whose type is the same
everywhere need no cast.

---

## 3. Where templates live

A `.sql` file is the default, and everything else in this chapter
describes it. A template may equally be authored **inside a Go file**,
in a const marked `//sqletch:query`:

```go
package repo

//sqletch:query
const searchUsersSQL = `
-- name: SearchUsers :many
SELECT u.id, u.email FROM users AS u
WHERE TRUE
@if-present(status)
  AND u.status = :status
@endif
;
`
```

List the Go files in a target's `queries:` alongside (or instead of)
`.sql` patterns — the input form is chosen by extension:

```yaml
targets:
  - queries: [queries/*.sql, internal/repo/*.go]
    output: {package: gen, path: gen}
```

Nothing else changes. The const's contents are a template file: same
grammar, `-- name:` headers included, several queries per const
allowed. Generated code and cache entries are byte-identical to the
`.sql` form, so a query can move between the two without a cold
regenerate. Diagnostics point at the real `.go` line and column.

Three restrictions:

- the marker goes on a **`const`** declaration, not a `var`
  (`SQLETCH021`) — the SQL that was verified must be the SQL that runs,
  and only a const makes that structural;
- the value is a single **raw** (backquoted) string literal, not an
  interpreted string and not a concatenation (`SQLETCH022`);
- conditionality still lives in the template's constructs. Building
  SQL with Go `if` statements or `fmt.Sprintf` is exactly what sqletch
  exists to replace, and the const requirement makes it impossible.

Extraction is syntactic (`go/parser` only, never `go/types`), so the
package does not have to compile — it may refer to symbols that
`sqletch generate` has not emitted yet. Templates embedded in Go do not
get syntax highlighting yet ([editor support](09-editors.md)); LSP
diagnostics work today.

---

## 4. `@if-present` — optional fragments

Emit a fragment iff **all** listed parameters are present at runtime.
This is the workhorse construct: optional filters, optional scoping
joins, PATCH-style updates, cursor pagination.

```
@if-present(param, …)
  <one complete node>
@endif
```

The node ends at `@endif`. The statement continues there with the
next item of the same list or with the next clause, never with text
that extends the fragment (`SQLETCH008`): after `@endif IS NOT TRUE`
the operator would apply to the fragment when the parameter is present
and to the conjunct before it when it is absent.

| Fragment | What may follow `@endif` |
|---|---|
| `WHERE`/`HAVING` conjunct | `AND`, the next clause (`GROUP BY`, `ORDER BY`, `LIMIT`, `UNION`, `RETURNING`, …), `;` |
| Join | the next join, `,` and the next table, `WHERE` or a later clause, `;` |
| `SET` item | `,`, `WHERE`, `FROM`, `RETURNING`, `ORDER BY`, `LIMIT`, `;` |
| `INSERT` column or value | `)` |

Put white space between a construct's word and a name or number that
follows it (`@endif AND`, `@default 1`). MySQL and SQLite read `@name`
as one variable, so `@endifAND` or `@end_date` is not a construct there.

Another construct may follow directly, except an inline `@in`. After
an optional join that has no `ON`/`USING` (`NATURAL JOIN v` on SQLite),
a keyword the dialect does not reserve (such as `OFFSET`) is refused
too, because the engine would read it as an alias. The same holds for
`@when` … `@end`.

An optional join starts at its join keyword, inside the block: write
`@if-present(x) LEFT JOIN b …`, not `LEFT @if-present(x) JOIN b …`, and
give the table before the block its alias before the block
(`SQLETCH008` otherwise). Without the parameter, a `LEFT` left outside
would apply to the next join. The join's `ON` or `USING` belongs inside
the block too.

### 4a. Optional WHERE conjunct

**Template**

```sql
-- name: GetUserProfile :one
SELECT u.id, u.email, u.nickname, u.org_id
FROM users AS u
WHERE u.id = :id

@if-present(status)
  AND u.status = :status
@endif
;
```

**Go**

```go
type GetUserProfileParams struct {
    ID     int64
    Status sqletch.Omittable[string] // zero value omits the guarded fragment(s)
}

// without the filter
row, err := q.GetUserProfile(ctx, gen.GetUserProfileParams{ID: 42})

// with the filter
row, err := q.GetUserProfile(ctx, gen.GetUserProfileParams{
    ID:     42,
    Status: sqletch.Present("active"),
})
```

**Composed SQL** — `Status` absent (shape `g=0`)

```sql
SELECT u.id, u.email, u.nickname, u.org_id
FROM users AS u
WHERE u.id = $1


;
```

**Composed SQL** — `Status: sqletch.Present("active")` (shape `g=1`)

```sql
SELECT u.id, u.email, u.nickname, u.org_id
FROM users AS u
WHERE u.id = $1


AND (u.status = $2)
;
```

Note that placeholder numbers are assigned per shape, in
first-occurrence order. The generated code binds the matching values;
you never see the numbers.

If *every* conjunct of a `WHERE` is optional, the clause needs an
unconditional anchor — write `WHERE TRUE` (rule R6, `SQLETCH113`;
`sqletch fmt` inserts it for you).

### 4b. Optional join

An optional join may filter, but may not contribute result columns
(rule R2), and must be `INNER` or `LEFT` (`RIGHT`/`FULL` would
null-extend skeleton relations and change nullability per shape →
`SQLETCH101`).

**Template**

```sql
-- name: SearchUsers :many
SELECT
    u.id,
    u.email,
    u.status,
    u.created_at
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

LIMIT :limit;
```

**Go**

```go
type SearchUsersParams struct {
    OrganizationID sqletch.Omittable[int64]  // zero value omits the guarded fragment(s)
    Status         sqletch.Omittable[string] // zero value omits the guarded fragment(s)
    Limit          int64
}
```

**Composed SQL** — both guards on

```sql
SELECT
    u.id,
    u.email,
    u.status,
    u.created_at
FROM users AS u


JOIN organization_users AS ou
  ON ou.user_id = u.id
 AND ou.organization_id = $1

WHERE TRUE


AND (u.status = $2)

LIMIT $3;
```

**Anything that resolves into the optional relation must be guarded the
same way** (rule R3). This is checked on *resolved* references, so
unqualified columns are caught too:

```sql
@if-present(organization_id)
JOIN organization_users AS ou
  ON ou.user_id = u.id
 AND ou.organization_id = :organization_id
@endif
WHERE TRUE
  AND organization_id IS NOT NULL   -- SQLETCH115: resolves to ou.organization_id
```

A reference to the relation itself counts as well: its row on
PostgreSQL (`ou IS NOT NULL`, `count(ou)`, `to_jsonb(ou)`,
`(ou).user_id`, `row_to_json(ou.*)`) and its name in a locking clause
(`FOR UPDATE OF ou`).

So does an unqualified name in a subquery when neither the subquery's
tables nor an unconditional table of the query have it:

```sql
  AND EXISTS (SELECT 1 FROM tags AS t WHERE t.org_id = organization_id)  -- SQLETCH115: ou's
```

On MySQL and SQLite a qualified name is no exception: in `(SELECT 1 FROM
tags AS ou WHERE ou.organization_id = 1)` the engine reads the outer `ou`
when `tags` has no such column.

One case is not detected: an unqualified name that only the optional join
has, where a relation whose column names sqletch does not know can have it
too (a table function, a table outside the schema files, a CTE or derived
table with `*` or an unnamed expression, a relation with a column alias
list). It counts when it is unconditional or stands in the subquery. The
shape without the join then fails to prepare at run time;
`sqletch check --exhaustive` prepares every shape and reports it.

### 4c. Optional `SET` item (PATCH semantics)

**Template**

```sql
-- name: UpdateUserProfile :one
UPDATE users
SET
    updated_at = now()
@if-present(email)
  , email = :email
@endif
@if-present(nickname)
  , nickname = :nickname
@endif
WHERE id = :id
RETURNING id, email, nickname, updated_at;
```

**Go**

```go
row, err := q.UpdateUserProfile(ctx, gen.UpdateUserProfileParams{
    ID:    userID,
    Email: sqletch.Present("new@example.com"), // Nickname stays untouched
})
```

**Composed SQL** — `Email` present, `Nickname` absent

```sql
UPDATE users
SET
    updated_at = now()

, email = $1

WHERE id = $2
RETURNING id, email, nickname, updated_at;
```

Write the separator comma **inside** the guarded fragment, at the
start: sqletch owns the separator and needs to see the item as one
complete node (`SQLETCH008` otherwise). The `SET` clause cannot be
empty, so at least one item must be unconditional — the
`updated_at = now()` anchor above (rule R6, `SQLETCH118`).

`RETURNING` is part of the constant skeleton, so there is exactly one
row struct regardless of which columns were written.

### 4d. Optional `INSERT` column/value pair

A guarded column and its positionally paired value must carry
**identical guards** (rule R7, `SQLETCH119`). Omitting the pair lets
the column take its `DEFAULT`.

**Template**

```sql
-- name: CreateUser :one
INSERT INTO users (
    email
@if-present(nickname)
  , nickname
@endif
) VALUES (
    :email
@if-present(nickname)
  , :nickname
@endif
)
RETURNING id;
```

**Composed SQL** — guard off / guard on

```sql
INSERT INTO users (
    email

) VALUES (
    $1

)
RETURNING id;
```

```sql
INSERT INTO users (
    email

, nickname
) VALUES (
    $1

, $2
)
RETURNING id;
```

Caveat: a `NOT NULL` column without a default that is omitted fails at
*execution* time — prepare-level verification cannot see per-shape
constraint outcomes. The compiler warns about this case
(`SQLETCH212`).

`nickname` is nullable, so `Nickname` is
`sqletch.Omittable[optional.Option[string]]`: the zero value omits the
pair (the column takes its `DEFAULT`), `sqletch.Present(optional.None[string]())`
inserts `NULL` explicitly — even over a non-`NULL` default — and
`sqletch.Present(optional.Some("neo"))` inserts the value. See
[nullable value parameters](#nullable-value-parameters).

### 4e. Multiple guards, and why they don't nest

Blocks sharing the same guard parameters switch on and off together.
Guards **do not nest** (rule R5, `SQLETCH012`) — a fragment needing two
conditions takes a multi-parameter guard:

```sql
@if-present(min_score)
  @if-present(max_score)                        -- ERROR: guards do not nest
    AND t.score BETWEEN :min_score AND :max_score
  @endif
@endif

-- write instead:
@if-present(min_score, max_score)
  AND t.score BETWEEN :min_score AND :max_score
@endif
```

---

## 5. `@when` — value-conditioned fragments

Like `@if-present`, but the condition compares a **required** parameter
against a compile-time literal, evaluated in Go before any SQL is sent.

```
@when(param = literal)     -- also: != , <> (alias of !=)
  <one complete node>
@end
```

Literals are strings (`'…'`, with `''` escapes), decimal integers
without a sign, or booleans.
The parameter does not need to bind in SQL at all — this is the
sanctioned *pure control parameter*. A parameter that neither binds in
SQL nor has a `-- @param` annotation takes its Go type from the
literal.
A parameter has one Go type, so every `@when` literal compared with it
in a query must be of one kind: `@when(mode = 'a')` beside
`@when(mode = 1)` is `SQLETCH025`. Use one kind, or a separate
parameter.

A `@when` parameter that also binds in SQL (`:param`) takes the Go type
of its SQL type instead (inferred on PostgreSQL, from `-- @param` on
MySQL and SQLite). So does a parameter that never binds but has a
`-- @param` annotation: the annotation gives the type. The generated
code compares that value with the
literal. The literal must agree with it, otherwise `sqletch check`
reports SQLETCH211:

| Go type of the parameter | Literal that agrees |
|--------------------------|---------------------|
| `string` (text types, PostgreSQL `uuid`) | string |
| `bool` | boolean |
| integer types | integer that fits the type (`smallint`: at most 32767) |
| `float32`, `float64` (also PostgreSQL `numeric`, MySQL `decimal`) | integer |
| anything else (`[]byte`, `time.Time`, enums, `@in` lists) | none |

MySQL `BOOLEAN` is `TINYINT(1)`, an `int8`: compare it with `0` or `1`.
When no literal agrees, compare a separate control parameter in `@when`
and keep the bound parameter for the SQL.

**Template**

```sql
-- name: ListUsersSorted :many
SELECT u.id, u.email, u.created_at
FROM users AS u
WHERE TRUE
@when(include_banned = false)
  AND u.status != 'banned'
@end
LIMIT :limit;
```

**Go**

```go
type ListUsersSortedParams struct {
    Limit         int64
    IncludeBanned bool // @when control parameter
}
```

**Composed SQL** — `IncludeBanned: true` (condition false, fragment off)

```sql
SELECT u.id, u.email, u.created_at
FROM users AS u
WHERE TRUE

LIMIT $1;
```

**Composed SQL** — `IncludeBanned: false` (condition true, fragment on)

```sql
SELECT u.id, u.email, u.created_at
FROM users AS u
WHERE TRUE

AND (u.status != 'banned')
LIMIT $1;
```

This is also the idiomatic way to express *"filter where the column IS
NULL"*, which presence (`Omittable`) cannot say:

```sql
@when(status_mode = 'null')
  AND u.status IS NULL
@end
@when(status_mode = 'active')
  AND u.status = 'active'
@end
```

Verification detail worth knowing: **all** `@when` fragments are
included in the maximal rendering, even mutually exclusive ones. That
is still sound for every reachable shape, but it means mutually
exclusive fragments must not collide structurally — e.g. two
`@when`-guarded joins need distinct aliases.

For rule R3, a value condition is a guard *atom* compared by exact
equality: `mode = 'a'` and `mode = 'b'` are unrelated atoms, and
neither is related to `mode != 'a'`.

---

## 6. `@choose` — one of a closed set

Select exactly one case from a compile-time-closed set. Each case is
verified, and with several `@choose`/`@order-by` blocks so is every
pair of cases from two of them.

```
@choose(param)
@case(name)
  <body>
@case(other)
  <body>
@default
  <body>          -- optional; may be empty
@end
```

### 6a. Sort orders

**Template**

```sql
-- name: SearchUsers :many
SELECT u.id, u.email, u.status, u.created_at
FROM users AS u
WHERE TRUE
@choose(sort)
@case(created_at_desc)
ORDER BY u.created_at DESC
@case(created_at_asc)
ORDER BY u.created_at ASC
@case(email_asc)
ORDER BY u.email ASC, u.id ASC
@default
ORDER BY u.id ASC
@end
LIMIT :limit;
```

**Go** — a generated enum type

```go
type SearchUsersSort int

const (
    SearchUsersSortDefault SearchUsersSort = iota
    SearchUsersSortCreatedAtDesc
    SearchUsersSortCreatedAtAsc
    SearchUsersSortEmailAsc
)

type SearchUsersParams struct {
    Limit int64
    Sort  SearchUsersSort // zero value selects @default
}

rows, err := q.SearchUsers(ctx, gen.SearchUsersParams{
    Sort:  gen.SearchUsersSortEmailAsc,
    Limit: 50,
})
```

**Composed SQL** — `SearchUsersSortEmailAsc` vs. zero value

```sql
… ORDER BY u.email ASC, u.id ASC
```

```sql
… ORDER BY u.id ASC
```

**Without `@default`**, the parameter is required: the generated enum
reserves the zero value as invalid, and passing it makes the function
return `runtime.ErrChooseRequired` before touching the database.

```go
const (
    _ SignupsByBucketBucket = iota // zero value is invalid: no @default declared
    SignupsByBucketBucketDaily
    …
)
```

### 6b. Projections and `GROUP BY`

`@choose` may also drive a projection expression and `GROUP BY`,
provided every case yields the **same column alias and type** (rule
R2); nullability is unioned across cases, the nullable-most winning.

**Template**

```sql
-- name: SignupsByBucket :many
SELECT
    @choose(bucket)
    @case(daily)   date_trunc('day',   u.created_at)
    @case(weekly)  date_trunc('week',  u.created_at)
    @case(monthly) date_trunc('month', u.created_at)
    @end AS bucket,
    count(*) AS signups
FROM users AS u
WHERE u.created_at >= :since
GROUP BY bucket
ORDER BY bucket;
```

**Go**

```go
rows, err := q.SignupsByBucket(ctx, gen.SignupsByBucketParams{
    Bucket: gen.SignupsByBucketBucketWeekly, // required: no @default
    Since:  monthStart,
})
```

**Composed SQL** — `…Weekly`

```sql
SELECT

date_trunc('week',  u.created_at) AS bucket,
    count(*) AS signups
FROM users AS u
WHERE u.created_at >= $1
GROUP BY bucket
ORDER BY bucket;
```

The alias `bucket` is defined in the constant skeleton, which is why
`GROUP BY bucket` and `ORDER BY bucket` may refer to it (rule R8).

### Constraints

- All cases of one `@choose` must target the same clause — mixing
  `ORDER BY` and `GROUP BY` bodies is an error, and the `@default` body
  must start with the same clause keyword.
- Case bodies have an **empty guard set**: they may not reference
  relations introduced by optional joins (rule R3).
- Names defined inside a case are local to it (rule R8).
- Cases of different blocks must fit together in every combination,
  because the caller chooses them independently. A projection case that
  selects `u.email` next to a `GROUP BY` case that groups only by
  `u.status` is SQLETCH202. The message names the two cases, unless one
  of them is the first case of its block.
- The same `@choose` parameter may drive several slots at once; the
  selected case applies to all of them.
- At most one dynamic construct per `ORDER BY` clause.
- `@default` must be last.

---

## 7. `@order-by` — multi-key sorting

Data-grid sorting: any subset of a closed key set, in any order, each
ascending or descending — without `@choose`'s factorial case count.
Each key expression is verified once. One block declares at most **64
keys** (SQLETCH010); `@choose` allows at most **255 cases** counting
`@default`. Both are fixed limits of the shape key's encoding, well
past any hand-written query.

```
@order-by(param)
@key(name)
  <sort expression>       -- no ORDER BY keyword, no ASC/DESC/NULLS (SQLETCH102)
@key(other)
  <sort expression>
@default
  ORDER BY …              -- optional; used when the list is empty
@end
```

**Template**

```sql
-- name: ListUsersSorted :many
SELECT u.id, u.email, u.created_at
FROM users AS u
WHERE TRUE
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

**Go** — one enum constant per key *and direction*

```go
type ListUsersSortedSortKey int

const (
    ListUsersSortedSortCreatedAtAsc  ListUsersSortedSortKey = 0
    ListUsersSortedSortCreatedAtDesc ListUsersSortedSortKey = 1
    ListUsersSortedSortEmailAsc      ListUsersSortedSortKey = 2
    ListUsersSortedSortEmailDesc     ListUsersSortedSortKey = 3
)

type ListUsersSortedParams struct {
    Limit int64
    Sort  []ListUsersSortedSortKey // key sequence; empty = @default
}

rows, err := q.ListUsersSorted(ctx, gen.ListUsersSortedParams{
    Sort: []gen.ListUsersSortedSortKey{
        gen.ListUsersSortedSortEmailAsc,
        gen.ListUsersSortedSortCreatedAtDesc,
    },
    Limit: 20,
})
```

**Composed SQL** — the sequence above

```sql
SELECT u.id, u.email, u.created_at
FROM users AS u
WHERE TRUE

ORDER BY u.email, u.created_at DESC
LIMIT $1;
```

**Composed SQL** — empty `Sort` (the `@default` body)

```sql
SELECT u.id, u.email, u.created_at
FROM users AS u
WHERE TRUE

ORDER BY u.id ASC
LIMIT $1;
```

The caller's key order is honoured — the one sanctioned reordering in
the whole composition model. A key selected twice (in either direction)
returns `runtime.ErrOrderKey` before any SQL is sent.

### Key chains: selections fixed in the source

When the selection is written in the source rather than computed, use
the block's key chain. It generates one function per key; each adds
its key to the selection and can be applied once, so selecting a key
twice is a compile error instead of `runtime.ErrOrderKey`.

```go
rows, err := q.ListUsersSorted(ctx, gen.ListUsersSortedParams{
    Sort: gen.ListUsersSortedSortByCreatedAt(
        gen.ListUsersSortedSortByEmail(gen.NewListUsersSortedSortOrder(), runtime.Asc),
        runtime.Desc,
    ).Keys(), // ORDER BY u.email, u.created_at DESC
    Limit: 20,
})
```

| Generated | Name |
|-----------|------|
| start an empty selection | `New<Query><Param>Order()` |
| add a key (first priority innermost) | `<Query><Param>By<Key>(chain, runtime.Asc \| runtime.Desc)` |
| the slice for the params struct | `chain.Keys()` — nil when no key is selected, which selects `@default` |

The chain's type records which keys it holds
(`ListUsersSortedSortOrder[runtime.OrderKeyFree, runtime.OrderKeyUsed]`
after `email`), so it changes with every key and cannot be built in a
loop. A selection that depends on run-time input — a data grid's sort
state — stays a `[]<Query><Param>Key` slice.

### Constraints

- Statement-level `ORDER BY` only.
- Key expressions have an empty guard set (rule R3).
- Without `@default`, an empty list omits the clause entirely.
- After `@end` only a clause keyword (`LIMIT`, `FOR UPDATE`, …) or `;` may
  follow (`SQLETCH008`). Other text, such as `@end OR …`, would continue
  the `WHERE` clause when the list is empty. The same holds for a
  `@choose` over `ORDER BY` or `GROUP BY` with an empty `@default`.
- Forbidden under PostgreSQL's `DISTINCT ON` (`SQLETCH122`): that makes
  `ORDER BY` validity prefix-order-sensitive, breaking the
  subset/permutation argument. Use `@choose` there — every case is
  verified whole.
- `FETCH FIRST … WITH TIES` makes `ORDER BY` mandatory, so a `@default`
  is required (`SQLETCH123`).
- On PostgreSQL a key (or a `@default` item) may not read a result
  column that is a parameter without a cast, by name or by position
  (`SQLETCH135`). With `SELECT :q AS v`, the key `v` makes the server
  type `:q` as text; without the key, a later `LIMIT :q` makes it
  `bigint`, and that shape fails. Write `:q::text AS v`; the parameter
  is then text in every shape, so the `LIMIT` takes a cast of its own,
  `LIMIT :q::bigint`. The same holds
  for the `ORDER BY` and `GROUP BY` cases of a `@choose`, for a
  parameter without an alias that is sorted by as `"?column?"`, and for
  a `GROUP BY` item inside a row or a grouping set
  (`GROUP BY (v, u.id)`, `ROLLUP (v)`). A cast alone renames a column
  without an alias, so there keep the name the key reads:
  `:q::text AS "?column?"`.

---

## 8. `@filter-tree` — caller-composed boolean trees

For advanced-search UIs and for passing filters across layer
boundaries: the caller combines a **closed predicate vocabulary** with
`And`/`Or` to arbitrary depth. What crosses the boundary is a typed
value, never SQL text.

```
WHERE TRUE
  AND @filter-tree(param)        -- or @filter-tree!(param) for required mode
@predicate(name)
  <boolean expression>
@predicate(other)
  <boolean expression>
@end
```

**Template**

```sql
-- name: ListOrders :many
SELECT o.id, o.total
FROM orders AS o
WHERE TRUE
  AND @filter-tree!(scope)
@predicate(tenant)
o.tenant_id = :tenant_id
@predicate(status_eq)
o.status = :status
@predicate(created_in)
o.created_at >= :from AND o.created_at < :to
@end
ORDER BY o.id DESC;
```

**Go** — the query's tree type, one constructor per predicate, plus `And` / `Or` / `Unscoped`

```go
type ListOrdersScope struct{ /* opaque */ }   // <Query><Param>

func ListOrdersTenant(tenantID int64) ListOrdersScope
func ListOrdersStatusEq(status string) ListOrdersScope
func ListOrdersCreatedIn(from, to time.Time) ListOrdersScope
func ListOrdersUnscoped() ListOrdersScope   // renders TRUE — the explicit opt-out

// The tree is an argument of a value type, so both ways of forgetting
// it are refused by the compiler: omitting it is "not enough arguments",
// and `nil` is not a ListOrdersScope.
func (q *Queries) ListOrders(
    ctx context.Context,
    scope ListOrdersScope,        // @filter-tree!; ListOrdersUnscoped() opts out
    arg ListOrdersParams,
) ([]ListOrdersRow, error)
```

The one zero that still compiles is `gen.ListOrdersScope{}`, written
out in full — not something a caller produces by accident. It is
refused at runtime with `ErrFilterRequired`. `Unscoped()` remains how
you say "no scope" deliberately, and the two are distinguishable
(`IsZero()`): the zero value means the caller did not decide.

Every query has its own tree type, and `gen.And` / `gen.Or` take and
return one query's type. A predicate is identified inside the tree by
its position in the query's `@predicate` list, so a tree of another
query would select other predicates; the compiler refuses to pass one,
to combine two, and to convert one into the other.

`And` / `Or` take the query's type from their operands. A call written
without operands, `gen.And()` or `gen.Or()`, does not compile: nothing
says which query's tree it builds. A combination can still have no
operands in two ways:

```go
var leaves []gen.ListOrdersScope        // empty at run time
gen.Or(leaves...)                       // a slice of the tree type, spread
gen.Or[gen.ListOrdersScope]()           // an explicit type argument
```

Neither removes the filter:

| Combination without operands | On `@filter-tree!` | On `@filter-tree` |
|---|---|---|
| `And` | the zero value: `runtime.ErrFilterRequired` | the zero value: renders `TRUE` |
| `Or` | `runtime.ErrTreeEmptyOr` | `runtime.ErrTreeEmptyOr` |

An `Or` without operands is refused at any depth of the tree
(`gen.And(gen.ListOrdersTenant(id), gen.Or(leaves...))` included), and
every error in the table is returned before any SQL is sent. Zero
values among the operands drop out, so `gen.Or(gen.ListOrdersScope{})`
is an `Or` without operands too.

An `Or` over nothing matches no row, and sqletch composes no SQL for
that. When the operands come from a list (the tenants a user may read),
check for the empty list first and skip the query:

```go
if len(tenantIDs) == 0 {
    return nil, nil // nothing is visible
}
leaves := make([]gen.ListOrdersScope, len(tenantIDs))
for i, id := range tenantIDs {
    leaves[i] = gen.ListOrdersTenant(id)
}
rows, err := q.ListOrders(ctx, gen.Or(leaves...), gen.ListOrdersParams{})
```

```go
// A repository that does not hard-code its filtering:
func (r *OrderRepo) List(ctx context.Context, scope gen.ListOrdersScope) ([]gen.ListOrdersRow, error) {
    return r.q.ListOrders(ctx, scope, gen.ListOrdersParams{})
}

// Callers decide applicability and combination:
repo.List(ctx, gen.ListOrdersTenant(tenantID))
repo.List(ctx, gen.And(
    gen.ListOrdersTenant(tenantID),
    gen.Or(
        gen.ListOrdersStatusEq("active"),
        gen.ListOrdersCreatedIn(from, to),
    ),
))
repo.List(ctx, gen.ListOrdersUnscoped())
```

**Composed SQL** — the nested `And`/`Or` above

```sql
SELECT o.id, o.total
FROM orders AS o
WHERE TRUE
  AND ((o.tenant_id = $1) AND ((o.status = $2) OR (o.created_at >= $3 AND o.created_at < $4)))
ORDER BY o.id DESC;
```

**Composed SQL** — a single predicate / `Unscoped()`

```sql
  AND (o.tenant_id = $1)
```

```sql
  AND TRUE
```

Every predicate **and every subtree** is parenthesised, so a predicate
containing a top-level `OR` can never change its neighbours' meaning.
Because each predicate is a verified boolean fragment and AND/OR
preserve type and safety, *any* runtime tree over the closed set is
sound. Predicate parameters are constructor arguments, never params
struct fields; values ride as binds, and positions come from cached
bind *plans*.

### Required mode: `@filter-tree!`

With the `!`, the tree is an argument of the query method. `nil` does
not compile; the zero value (`gen.ListOrdersScope{}`) returns
`runtime.ErrFilterRequired` before any SQL is sent, and deliberately
unfiltered access must be spelled with the generated `…Unscoped()`
constructor. This exists for
multi-tenant robustness: *forgetting* the filter is an error, and
*opting out* is one greppable, reviewable line at the call site.
Without the `!`, the tree is a field of the params struct. Leaving the
field unset (its zero value) renders `TRUE`; assigning `nil` does not
compile, and an `Or` without operands is `runtime.ErrTreeEmptyOr` here
too.

Every example project carries a runnable `FilterUsers` query in this
mode — see [`examples/sqlite/`](../../examples/sqlite/) for the
no-setup version (`go run .`), and `examples/postgres/`,
`examples/mysql/` for the same query per dialect.

### Constraints

- One `@filter-tree` per query (an implementation restriction, not a
  model limit). It occupies a **WHERE or HAVING conjunct slot** and
  must be one whole conjunct: written directly after an unconditional
  `AND`, and after `@end` the statement continues with `AND`, a clause
  keyword, or the end of the statement (`SQLETCH008` otherwise). The
  compiler additionally verifies the empty-tree rendering (`TRUE`) is
  exactly one top-level conjunct (`SQLETCH102`) — under `OR`, `NOT`,
  or an expression continuation the `TRUE` fallback would silently
  disarm or change the filter.
- Predicates have an empty guard set (rule R3).
- The same predicate may appear several times in one tree with
  independent bindings; placeholders are numbered per occurrence.
- A parameter that two predicates use is an argument of each of them.
  On PostgreSQL each use must decide the type by itself, and both must
  agree (`SQLETCH201`, `SQLETCH211`): write `:at::timestamptz` in both, or
  use two names.
- The runtime enforces tree caps — default 32 nodes, depth 8,
  configurable via `filter_tree_caps` in `sqletch.yaml` and baked into
  the generated code. Exceeding them returns `runtime.ErrTreeTooLarge`,
  and the check runs before anything walks the tree, so raising the
  caps for large trees costs work only on trees that are accepted.
- One tree contributes at most 32767 predicate arguments in total
  (`runtime.MaxTreeArgs`) regardless of the configured caps — bind
  indices are 16-bit. Also `ErrTreeTooLarge`.
- Queries using `@filter-tree` cannot use strict static expansion (the
  tree space is unbounded); their audit surface is the predicate
  vocabulary, the caps, and `sqletch explain`.

---

## 9. `@in` — variable-arity membership

Membership against a caller-supplied slice.

```sql
WHERE TRUE
  AND u.status @in(:statuses)
```

**Template**

```sql
-- name: UsersInStatuses :many
-- @param tenant_id: bigint
-- @param statuses: varchar(16)
-- @param limit: bigint
SELECT u.id, u.email FROM users AS u
WHERE u.tenant_id = :tenant_id
  AND u.status @in(:statuses)
ORDER BY u.id
LIMIT :limit;
```

The `-- @param` lines are for MySQL and SQLite. Leave them out on
PostgreSQL ([typing the parameter](#typing-the-parameter)).

**Go**

```go
rows, err := q.UsersInStatuses(ctx, gen.UsersInStatusesParams{
    TenantID: 1,
    Statuses: []string{"active", "invited"},
    Limit:    50,
})
```

**Composed SQL — PostgreSQL** (one static shape, no arity dimension)

```sql
SELECT u.id, u.email FROM users AS u
WHERE u.tenant_id = $1
  AND u.status = ANY($2)
ORDER BY u.id
LIMIT $3;
```

**Composed SQL — MySQL** (arity-expanded; arity is part of the shape key)

```sql
-- @param tenant_id: bigint
-- @param statuses: varchar(16)
-- @param limit: bigint
SELECT u.id, u.email FROM users AS u
WHERE u.tenant_id = ?
  AND u.status IN (?, ?)
ORDER BY u.id
LIMIT ?;
```

**Composed SQL — MySQL, empty slice**

```sql
  AND u.status IN (SELECT NULL FROM DUAL WHERE FALSE)
```

The empty form is `FALSE` even for a `NULL` operand, matching
PostgreSQL's `= ANY('{}')` exactly. (SQLite spells the same thing
`IN (SELECT NULL WHERE 0)`.)

### Typing the parameter

The `-- @param` annotation means different things per dialect:

| Dialect | Annotation | Meaning |
|---------|-----------|---------|
| PostgreSQL | optional | the **array** type (`text[]`, `bigint[]`, …). Usually omit it and let the oracle infer. |
| MySQL / SQLite | **mandatory** | the **element** type (`varchar(16)`, `bigint`, …); the Go field becomes a slice of it. |

Annotating an `@in` parameter with a *scalar* type on PostgreSQL is a
compile error — the oracle infers an array type from `= ANY($n)`, and
the annotation disagrees:

```
queries/q.sql:2:1: error[SQLETCH213]: `-- @param statuses: varchar(16)` types the
parameter as varchar, but the oracle infers _text from the query; binding at an
unverified type would break the compile-time type guarantee
help: remove the annotation (postgres infers parameter types), or correct it to
`-- @param statuses: text[]`
```

### Three-valued-logic caveat

Uniform across dialects and identical to hand-written SQL: for a `NULL`
operand, a non-empty list yields `NULL` while an empty list yields
`FALSE`. Under negation these differ — the row is kept at arity ≥ 1 and
dropped at arity 0.

### Constraints

- Depth-0 `WHERE`/`HAVING` positions only.
- **Not allowed inside the body of another construct** (`SQLETCH007`):
  a guarded fragment, a `@case`, a `@predicate`. On PostgreSQL, write
  `= ANY(:param)` directly there instead.
- On expanding dialects, queries using `@in` cannot use strict static
  expansion.

---

## 10. Slot reference

A construct is legal only where the compositional argument holds. Every
placement is validated against the dialect's parsed AST, and each
fragment must be **exactly one complete node** in its slot — one
conjunct, one join item, one `SET` item — so that deleting a neighbour
can never regroup its meaning (rule R1).

| Slot | `@if-present` | `@when` | `@choose` | `@order-by` | `@filter-tree` | `@in` |
|------|:---:|:---:|:---:|:---:|:---:|:---:|
| `WHERE` conjunct | ✓ | ✓ | — | — | ✓ (one, after `AND`) | ✓ (expression) |
| `HAVING` conjunct | ✓ | ✓ | — | — | ✓ (one, after `AND`) | ✓ (expression) |
| `FROM` join item (`INNER`/`LEFT`, filter-only) | ✓ | ✓ | — | — | — | — |
| `SET` item (`UPDATE`) | ✓ | ✓ | — | — | — | — |
| `INSERT` column + paired `VALUES` item | ✓ | ✓ | — | — | — | — |
| projection expression | — | — | ✓ | — | — | — |
| `GROUP BY` | — | — | ✓ | — | — | — |
| statement-level `ORDER BY` | — | — | ✓ | ✓ | — | — |

Everywhere else is an error. In particular, constructs may **never**
appear inside subqueries, CTEs, derived tables, `OVER (…)` windows, or
an aggregate's internal `ORDER BY` — although a guarded fragment may
itself *contain* a subquery.

One exception widens the `WHERE`/`HAVING` conjunct slot: in a
`UNION`/`INTERSECT`/`EXCEPT`, every **unparenthesized** operand has its
own conjunct slots, so an optional conjunct may sit in any operand's
`WHERE`/`HAVING` (each must be a whole top-level conjunct of *its*
operand's clause). A typical use is one keyset cursor shared by several
listings; put the `ORDER BY`/`LIMIT` on the whole statement:

```sql
SELECT c.id, c.label FROM rooms AS c WHERE c.room_id = :room_id
@if-present(after)
  AND c.id > :after
@endif
UNION ALL
SELECT d.id, d.label FROM dms AS d WHERE d.user_id = :user_id
@if-present(after)
  AND d.id > :after
@endif
ORDER BY 1
LIMIT :limit;
```

Optional joins and `@filter-tree` cannot be used in such a statement
at all; `@choose` cases and `@in` work inside an operand as usual; and a
parenthesized operand (`(SELECT … LIMIT 5) UNION …`) is a nested scope:
no constructs inside it.

Anchoring (rule R6):

- An `ORDER BY` or `GROUP BY` clause written as an `@choose` or
  `@order-by` block vanishes when the block selects nothing: the clause
  keyword belongs to the block.
- `WHERE` and `HAVING` must start with an unconditional conjunct. When
  every conjunct of a clause is optional, write `WHERE TRUE` or
  `HAVING TRUE` in that clause (`SQLETCH113` otherwise).
- `SET` and the `INSERT` column list must start with an unconditional
  item (`SQLETCH118` otherwise).

---

## 11. The rules, informally

- **One complete node per fragment** (R1): a fragment can't regroup its
  neighbours' meaning, and constructs stay at the statement's top level.
- **Constant result shape** (R2): optional parts never add or remove
  result columns (no `SELECT *` over an optional join; optional joins
  are INNER/LEFT only).
- **No dangling references** (R3): referring to an optional join's
  columns requires sharing its guard. A `USING` or `NATURAL` join after
  it counts as a reference when it takes a column from it.
- **Closed choice** (R4): cases, keys, and predicates are fixed at
  compile time — nothing arbitrary can be injected through them.
- **No nesting** (R5), **anchors** (R6), **INSERT pairing** (R7),
  **no name definitions in cases** (R8), **guards must matter** (R9 —
  a guard on a required parameter, or a control parameter that also
  binds, is an error).

The full statement of the rules with their rationale, plus the
soundness argument they support, is in
[`docs/spec.md`](../spec.md); the diagnostics quote them when violated.

---

## 12. What is deliberately not expressible

Free-form SQL splicing, dynamic identifiers (table/column names from
values), guarded fragments inside subqueries, arbitrary reordering,
shape-changing projections. If a query's dynamism doesn't fit the
vocabulary, write two queries — each fully verified — and choose in Go.
The boundary is the product: everything inside it is verified; nothing
outside it can be smuggled in at runtime. The reasoning behind each
exclusion, and the recommended alternative, is the *Design Boundary*
section of [`docs/spec.md`](../spec.md).

---

## See also

- [Type annotations](03-annotations.md) — `-- @param` / `-- @column`.
- [Dialects](04-dialects.md) — what each dialect infers for you, and
  how each renders `@in`.
- [CLI reference](06-cli.md) — `sqletch explain --enumerate` is the
  fastest way to answer *"what does this template actually run?"*, and
  is where every composed-SQL block on this page came from.
- [Diagnostics reference](08-diagnostics.md) — every `SQLETCHnnn` code.
- [`examples/`](../../examples/) — complete working projects, one per
  dialect; their generated code and caches are committed, so they build
  with no database.
