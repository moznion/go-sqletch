# Cross-query policies

A **policy** is a boolean predicate declared once in `sqletch.yaml`
and woven, at compile time, into every query that touches a designated
table — plus a check proving that no reachable shape in your codebase
touches those tables unscoped. Where `@filter-tree!` protects the
queries that declare it, a policy inverts the default: a query added
next month is scoped the moment it compiles, and opting out is one
explicit, reviewable annotation.

```yaml
policies:
  - name: tenant_scope
    tables: [orders, order_items, invoices]
    predicate: "{}.tenant_id = :tenant_id"
    param:
      name: tenant_id
      type: bigint            # required on MySQL/SQLite; asserted on PostgreSQL
    applies_to: [select, update, delete]   # default: all three
```

`{}` stands for the designated relation *as it is named in each
query*: its alias if it has one, else the table name. Inside a string
literal (`'{}'`) it is ordinary text. With that declaration:

```sql
-- name: ListOrders :many
SELECT o.id, o.total FROM orders AS o ORDER BY o.id;
```

compiles as if you had written `WHERE o.tenant_id = :tenant_id`, and
`tenant_id` becomes a required argument of `ListOrders` — see
[The parameter](#the-parameter).
The SQL that is verified against the database **is** the scoped SQL —
there is no runtime rewriting layer, and no window where the verified
statement and the executed statement differ.

## Weaving rules

- The conjunct is unconditional skeleton text, present in **every**
  shape. It is appended right after `WHERE`, or a `WHERE` clause is
  synthesized when the statement has none (`DELETE FROM orders` — the
  case with the most to gain).
- Every top-level occurrence of a designated table gets its own
  conjunct; a self-join is scoped on both sides.
- Multiple policies weave in declaration order.
- A query that already contains a token-identical unconditional
  conjunct is left alone (hand-scoped queries are not double-woven).
  On MySQL and SQLite identifiers must match the bound name's case
  exactly (MySQL aliases are case-sensitive, so `A.tenant_id` is not
  `a.tenant_id`); a case variant is woven again, which is harmless.
  A copy inside a conditional block (`@when(…) AND o.tenant_id =
  :tenant_id @end`) deliberately does **not** count — it vanishes in the
  shapes without the block.
- The R6 anchor rule is checked before weaving, so a template's
  validity never depends on your configuration.
- `INSERT … VALUES` filters no rows and is not a policy target; an
  `INSERT … SELECT` that reads a designated table is rejected
  (`SQLETCH125`) — opt out or restructure.
- A statement whose conflict handling changes or deletes a colliding row
  is rejected too (`SQLETCH125`), because no conjunct reaches that row:
  `ON CONFLICT … DO UPDATE` and `ON DUPLICATE KEY UPDATE` under a policy
  that covers `update`; `REPLACE`, SQLite's `INSERT OR REPLACE` and
  `UPDATE OR REPLACE` under one that covers `update` or `delete`.
  `DO NOTHING` and `INSERT IGNORE` are accepted.

- A designated table on the null-extended side of an outer join
  (e.g. the right side of a `LEFT JOIN`) is woven into **that join's
  `ON` clause** instead: a `WHERE` conjunct would silently turn the
  outer join into an inner join, while the `ON` conjunct preserves
  the outer row set and scopes only the joined rows. With stacked
  qualifications (`a JOIN b LEFT JOIN orders o ON p ON q`) it goes
  after `p`, the `LEFT JOIN`'s own condition.

  This needs a predicate with a `{}` placeholder. One without it
  (`"tenant_id = :tenant_id"`) is woven into the `WHERE` clause instead,
  where it drops the null-extended rows if its column belongs to the
  joined table.

  When sqletch cannot be certain which `ON` belongs to that join, it
  rejects the query (`SQLETCH125`), because a conjunct in the wrong
  `ON` returns other tenants' rows or drops null-extended ones. This
  affects a designated table on a null-extended side that is:

  - the left operand of a `CROSS JOIN`
    (`a LEFT JOIN orders o CROSS JOIN b ON …`);
  - the right operand of a `NATURAL` join, also when another join with
    an `ON` follows (`a NATURAL LEFT JOIN orders o JOIN b ON …`);
  - on SQLite, the right operand of a `LEFT JOIN` without `ON` that is
    followed by another join;
  - on a side its own join preserves (either side of a `FULL JOIN`, the
    left side of a `LEFT JOIN` that is itself null-extended);
  - joined with an `ON` whose end is not certain: its last column is
    unqualified and spelled like an operator before another join
    (`ON o.x = match JOIN b ON …`), or the expression goes on after an
    `@if-present` join (`ON p @if-present(f) JOIN … @endif OR q`; the
    scanner refuses that layout in every query, `SQLETCH008`).

  Qualify such a column (`a.match`), and write the whole `ON` before the
  conditional join. For the first three, give every join its own `ON`: write `JOIN b ON
  TRUE` for `CROSS JOIN b`, and spell out the columns of a `NATURAL`
  join. A side its own join preserves needs another query shape, such as
  a CTE that reads the table first (PostgreSQL).

- A `UNION`/`INTERSECT`/`EXCEPT` is woven **branch by branch**: each
  `SELECT` operand is scoped like a statement of its own — its own
  `WHERE` (synthesized before the operand's `GROUP BY`/`ORDER BY`/
  `LIMIT`, or before a parenthesized operand's closing paren), or its
  own join's `ON`. Each operand then reads the designated table as if
  it held only in-scope rows, which is also what makes `EXCEPT` and
  `INTERSECT` correct.

  ```sql
  -- written
  SELECT id FROM orders UNION ALL (SELECT id FROM orders o LIMIT 5)
  -- woven
  SELECT id FROM orders WHERE (orders.tenant_id = $1)
  UNION ALL (SELECT id FROM orders o WHERE (o.tenant_id = $1) LIMIT 5)
  ```

  The set operation's own `ORDER BY`/`LIMIT` belong to no operand: a
  designated table there is a subquery read (below); its `WITH`
  bodies are scoped like any CTE body (next item).
  (MySQL rejects top-level set operations altogether, `SQLETCH103`.)

- On PostgreSQL, the body of a **non-recursive CTE** and a
  **FROM-position subquery** (`FROM (SELECT …) d`, `JOIN (…) d ON …`,
  `LATERAL (…)`) are scoped the same way, at their own `WHERE` — or
  their own join's `ON` — recursively, with a set operation inside one
  split into its operands. This is what lets a query read several
  designated tables through one `UNION ALL` and filter, sort, and page
  the result once:

  ```sql
  -- written
  WITH a AS (
      SELECT o.id, o.created_at FROM orders o
      UNION ALL
      SELECT i.id, i.created_at FROM order_items i
  )
  SELECT id FROM a WHERE id > :min ORDER BY created_at LIMIT 10
  -- woven
  WITH a AS (
      SELECT o.id, o.created_at FROM orders o WHERE (o.tenant_id = $1)
      UNION ALL
      SELECT i.id, i.created_at FROM order_items i WHERE (i.tenant_id = $1)
  )
  SELECT id FROM a WHERE id > $2 ORDER BY created_at LIMIT 10
  ```

- On PostgreSQL, a **subquery in a `WHERE` or `HAVING` clause** —
  `EXISTS (…)`, `NOT EXISTS (…)`, `x IN (…)`, `x NOT IN (…)`,
  `x op ANY (…)`, `x op ALL (…)`, or a scalar `(SELECT …)` — is scoped
  the same way, at its own `WHERE`, wherever it sits in the expression
  (under `OR`, inside `CASE`, as a function argument), recursively. It
  applies in the statement, in a set-operation operand, in a CTE body
  or FROM subquery, and in another such subquery:

  ```sql
  -- written
  SELECT o.id FROM orders o
  WHERE NOT EXISTS (SELECT 1 FROM order_items i WHERE i.order_id = o.id)
  -- woven
  SELECT o.id FROM orders o
  WHERE (o.tenant_id = $1) AND NOT EXISTS (SELECT 1 FROM order_items i WHERE (i.tenant_id = $1) AND i.order_id = o.id)
  ```

  This is the meaning row-level security gives such a query: every
  read of a designated table sees only in-scope rows, whatever its
  depth. Two consequences follow. An anti-join (`NOT EXISTS`,
  `NOT IN`, `op ALL`) over a designated table sees fewer rows, so it
  can let *more* rows of the enclosing query through. And `NULL`s come
  only from in-scope rows: an out-of-scope `NULL` no longer turns
  `NOT IN` / `op ALL` into UNKNOWN. A `{}` placeholder binds to the
  subquery's own relation even when the subquery is correlated and the
  outer query uses the same alias, because PostgreSQL resolves a
  qualified name to the innermost scope.

  A predicate without a `{}` placeholder is not woven into a CTE body,
  FROM subquery, or subquery (`SQLETCH125`): with no relation to bind,
  an unqualified column there could resolve to an outer relation.

`applies_to` limits a policy to some statement kinds. `select` stands for
every read, also one inside an `UPDATE` or `DELETE`, because the rows it
returns decide which rows are written. With `applies_to: [select]`:

```sql
UPDATE orders SET note = 'x' WHERE id = :id   -- not scoped: orders is only written
DELETE FROM invoices i USING orders o
WHERE i.order_id = o.id                       -- woven: AND (o.tenant_id = …)
DELETE FROM invoices
WHERE order_id IN (SELECT id FROM orders)     -- SQLETCH125
```

An `UPDATE` or `DELETE` inside `WITH` (PostgreSQL) answers to its own kind,
whatever the outer statement is. With `applies_to: [update]`, this is
`SQLETCH125`, because the rows of `orders` decide what is written:

```sql
WITH u AS (UPDATE invoices i SET note = o.note FROM orders o
           WHERE i.order_id = o.id RETURNING i.id)
SELECT id FROM u
```

On MySQL, qualify every `SET` column of a multi-table `UPDATE`. If the
written table is not clear, or there are several, sqletch treats all of
the statement's tables as read and scopes the designated ones.

Positions sqletch cannot scope are rejected with `SQLETCH125` rather
than silently skipped: a designated table inside a subquery outside a
`WHERE`/`HAVING` clause (the SELECT list, `ORDER BY`, a join's `ON`,
…), an `ARRAY(SELECT …)`, a subquery inside an
`@if-present`/`@when`/`@choose` body, any subquery of an
`UPDATE`/`DELETE`/`INSERT`, a `WITH RECURSIVE` body, or — on MySQL and
SQLite — any CTE body or subquery; read by a `TABLE t`/`VALUES` operand, which has no
`WHERE` to extend; joined with `USING`/`NATURAL` on a
null-extended side (no `ON` expression to extend — rewrite as an
explicit `ON`), or there with an `ON` that is not certainly its own
(above); in a statement where text that is not a clause follows a
`@choose` or `@order-by` that can emit nothing (`@order-by(sort) … @end
OR …`); introduced by a guarded `@if-present` join; inside a join group
that has its own alias (`(orders o JOIN users u ON …) AS j` — the
alias hides `o`, so drop it); a SQLite virtual table read in function
form (`FROM docs(:q)`, `x IN docs(:q)` — write `FROM docs WHERE docs
MATCH :q`); or bound to a name that is not a bare
identifier. Restructure the query, or
opt out.

A designated table with a PostgreSQL column alias list is rejected too,
and so is one inside a join group whose alias has such a list:

```sql
SELECT o.order_id FROM orders AS o(order_id, tenant_id)  -- SQLETCH125
SELECT o.id AS order_id FROM orders AS o                 -- accepted
```

The list renames the columns in order, so the policy's column name may
name another column. sqletch rejects every such list, also one that
leaves the policy's column in place. Rename the columns in the select
list instead; for a join group, drop its alias as well. Lists on other
tables, on derived tables (`(SELECT …) AS d(x, y)`) and on CTEs
(`WITH c(x, y) AS (…)`) are accepted.

## Opting out

```sql
-- name: ListAllOrdersForBackfill :many
-- @policy-optout: tenant_scope (batch job; runs outside any tenant)
SELECT ...
```

The reason is mandatory — it documents the exemption in review and in
the `explain` report. An opt-out (or a `-- @policy-apply`, below)
naming an unknown policy, or one that does not apply to the query, is
`SQLETCH126`: renaming a policy can never silently disarm its opt-outs.

## Requiring an explicit answer

By default only the *exemption* is visible in the template: a scoped
query is scoped by writing nothing, so reading `orders.sql` does not
tell you which queries the policy touches. Set `require_annotation` to
make both sides explicit:

```yaml
policies:
  - name: tenant_scope
    tables: [orders, order_items, invoices]
    predicate: "{}.tenant_id = :tenant_id"
    require_annotation: true
```

Every query the policy applies to must then say which it is:

```sql
-- name: CountAuditLogs :one
-- @policy-apply: tenant_scope
SELECT count(*) AS total FROM audit_logs;

-- name: AllAuditActions :many
-- @policy-optout: tenant_scope (ops dashboard; aggregates across tenants)
SELECT a.action, count(*) FROM audit_logs AS a GROUP BY a.action;
```

A query with neither is `SQLETCH127`.

- **`-- @policy-apply` is an acknowledgment, not a switch.** It changes
  nothing about what is woven — scoping is decided by `tables` and
  `applies_to`, and a query that fails this requirement is woven first
  and reported second, so it fails *scoped*. The key buys review
  legibility, not a safety property; forgetting an annotation can never
  leak a row.
- The obligation is **per policy**: three applicable policies need
  three annotations. A policy without the key never asks for one, so
  you can adopt this one policy at a time.
- It keys on exactly the applicability rule `SQLETCH126` uses, so the
  two annotations are always both available: you will never be told to
  annotate a query that then rejects the annotation.
- A trailing `(reason)` on `@policy-apply` is optional.
- Turning the key on fails every applicable query at once, by design —
  there is no warning tier that would let a codebase sit half
  annotated while reading as compliant. `sqletch explain` lists which
  policies apply to each query; that is the worklist, and it is
  available before you set the key.
- Annotations are comments, and comments stay in the compiled SQL
  verbatim. Adding one changes a query's rendered SQL and so re-checks
  its cache entries, exactly like any other edit to the template.

## Enforcement

Weaving covers what the weaver reaches; a separate enforcement pass
proves the invariant from the compiled result itself: for every
relation whose table a policy designates, a matching conjunct must be
present in the query's WHERE clause — for a set operation, the WHERE
clause of the relation's own operand; for a CTE body, FROM subquery or
WHERE/HAVING subquery, its own WHERE clause; on the null-extended side
of an outer join, that join's `ON` clause (the WHERE clause when the
predicate has no `{}`) — **in every reachable shape**
(`SQLETCH124` otherwise). It runs in the same pass the LSP uses, so a
violation appears live in your editor.

### Names the schema does not have

Write each name in `tables:` as a bare lowercase identifier, without a
schema or quotes (`SQLETCH303` otherwise). Every name must be a table or view of
the schema, or a relation a query names (a PostgreSQL foreign table
and a MySQL table of another database are not part of the schema
snapshot, so add such a name together with the first query that reads
it). A name that matches none (`order` for `orders`) is an error at
`sqletch.yaml` (`SQLETCH136`), and the run generates nothing: the
policy would scope no query through that name, and the table it was
meant for would be read unscoped with no other diagnostic. The hint
lists similar names of the schema that `tables:` accepts. The check
does not connect to the server, so it does not necessarily compare
names the way the connected server does: a name is accepted when some
server configuration matches it to a table. On SQLite a table that
differs from the designated name only in case matches, as in the
engine. On MySQL it matches too, although a server running with
`lower_case_table_names=0` distinguishes `Orders` from `orders`;
a policy on `orders` is then accepted with only `Orders` in the
schema, and it scopes the queries that name either spelling. The editor reports the
error once the committed cache holds the schema snapshot.

### Views

A policy names tables, and a query names whatever it reads. A view over
a designated table is therefore a second name for the same rows, and
the conjunct cannot be woven into the view's body. sqletch refuses such
a query (`SQLETCH134`), whether it reads the view directly, through
another view, or in a subquery:

```sql
CREATE VIEW recent_orders AS SELECT id, tenant_id, total FROM orders;
```

```sql
-- name: ListRecent :many
SELECT v.id, v.total FROM recent_orders AS v;   -- SQLETCH134
```

Three ways out:

- **Designate the view.** Add it to the policy's `tables:`. It is then
  scoped like a table, so it must expose the columns the predicate
  names (`tenant_id` above).
- **Read the table.** Write the view's body into the query.
- **Opt out**, when the query is meant to cross the boundary.

What each view reads is recorded in `.sqletch/cache/catalog.json` by a
run that connects to the dev database. Two cases are refused without
looking further: a view whose reads sqletch could not determine
(SQLite: the body uses syntax the SQLite frontend does not parse;
MySQL: the view names a table or view of another database, or the
account of `database.dsn` may not see its definition), and a committed
catalog written before sqletch recorded views, or recorded them under
older rules (run `sqletch generate` once against the dev database).

In the first case, once the cause is gone (MySQL: the account has `SHOW
VIEW` on the view and a right on the tables behind it), delete
`.sqletch/cache/catalog.json` and run `sqletch generate`: without the
deletion it keeps the committed record. A function called by a view
is not followed: if it reads a designated table, nothing reports it.

### Relations outside the schema snapshot

The snapshot holds the tables and views of the dev database: on MySQL
of that one database, on SQLite of `main`, on PostgreSQL without foreign
tables. A view of another MySQL database and a foreign table can show a
designated table's rows as well, and sqletch cannot look into them. A query that reads one is refused
(`SQLETCH134`), and so is a query that reads a view over a foreign
table:

```sql
-- name: Report :many
SELECT v.id FROM reporting.all_orders AS v;   -- SQLETCH134
```

Designate the name in the policy's `tables:` without its schema
(`all_orders`), which scopes it like a table, or opt out. The engine's
own relations (`information_schema.tables`, `pg_class`,
`sqlite_master`) are not refused.

On SQLite a TEMP table or view hides one of the same name in `main`. A
schema file that creates one is refused (`SQLETCH322`). sqletch does not
see what your application creates on its own connection: do not create a
TEMP relation with the name of a schema table there.

### FTS5 tables over another table (SQLite)

An FTS5 table with `content='notes'` returns the rows of `notes`. With a
policy on `notes`, sqletch refuses a query that reads the FTS5 table, its
shadow tables (`docs_data`) or an `fts5vocab` table over it with
`SQLETCH134`. Join the policy's table by rowid instead: the policy is added
to it, and each row of the FTS5 table is joined to the row it comes from.

```sql
SELECT n.id, d.body
FROM docs AS d JOIN notes AS n ON n.id = d.rowid
WHERE d.body MATCH :q
```

The query must be a SELECT without an outer join, a CTE or a subquery that
reads a table, and it may read the FTS5 table once. The column in the join
is the `INTEGER PRIMARY KEY` of the content table, or its `rowid`. Rewrite
`n.id IN (SELECT rowid FROM docs WHERE docs MATCH :q)` as this join. You can
also store `tenant_id` in the FTS5 table and list that table in the policy.

sqletch reads the `CREATE VIRTUAL TABLE` statement. It refuses the table
under every policy when an option is abbreviated (`c=notes`), the arguments
hold a comment, or the content table is not in the schema.

### Constraints with `ON CONFLICT REPLACE` (SQLite)

`slug TEXT UNIQUE ON CONFLICT REPLACE` makes a plain `INSERT` or `UPDATE`
delete the row it collides with, which can be another tenant's. When a
policy that covers `update` or `delete` lists the table, sqletch refuses
such a statement with `SQLETCH125`, as it refuses `INSERT OR REPLACE`. State
another resolution in the statement: `INSERT OR ABORT INTO orders …`,
`UPDATE OR ABORT orders …` (or `OR FAIL`, `OR IGNORE`, `OR ROLLBACK`), or
`ON CONFLICT DO NOTHING` without a column list. You can also remove the
clause from the constraint. A `CREATE TABLE` statement that holds the clause
and that sqletch cannot parse is refused in the same way.

### MERGE tables (MySQL)

A table with `ENGINE=MERGE` returns the rows of the tables in its `UNION`
list. A policy on one of them does not scope a query on the MERGE table,
so sqletch refuses that query with `SQLETCH134`, as it refuses a query on
a member when only the MERGE table is designated. Read the members, or list
every table of the union that queries name in the policy's `tables:`, or
opt out.

MySQL matches the columns of a MERGE table to its members' by position,
not by name. A condition on `tenant_id` of the MERGE table tests
whatever column a member has at that position. MySQL also accepts a
column of another type that is stored alike: where a member has
`ENUM('a','b')` and the MERGE table `ENUM('b','a')`, `'a'` selects the
rows of `'b'`. Listing the MERGE table therefore helps only if it
declares the columns of every member in the same order with the same
names, types and collations, all members are in the same database, and
the account in `database.dsn` has a right on every column of them.
Otherwise sqletch refuses the query (`SQLETCH134`), also through a view
that the policy lists: align the column lists, grant the account
`SELECT` on the tables, read the members, or opt out. With
`database.oracle: native`, sqletch refuses the MERGE table in the schema
file (`SQLETCH215`).

### Child tables and partitions (PostgreSQL)

A child table (table inheritance) and a partition hold rows that a read
of the parent returns, and a query can name either. A policy on
`orders` alone does not scope `SELECT … FROM orders_2026`, and a policy
on `orders_2026` alone does not scope its rows in `SELECT … FROM
orders`. A child of two parents (`CREATE TABLE c () INHERITS (orders,
audit_records)`) puts its rows into reads of both, so a policy on
`orders` does not scope them in `SELECT … FROM audit_records`. sqletch
refuses all three with `SQLETCH134`. List every table of the hierarchy
that queries name in the policy's `tables:`, read the designated table,
or opt out.

sqletch does not warn about a table that has a **foreign table** among
its children or partitions. If that foreign table can return rows of a
designated table, list the parent in `tables:`: the predicate then
applies to the foreign rows too. Listing only the foreign table makes
a query on the parent `SQLETCH134`.

### Caches written by an older sqletch

The schema snapshot records which relations exist and which of them
return the rows of others. On a committed `catalog.json` of a release that
recorded less, the editor and an offline `sqletch check` refuse every
query that a policy governs and that names a table no policy designates
(`SQLETCH134`), and on SQLite every plain `INSERT` or `UPDATE` of a listed
table (`SQLETCH125`; for a PostgreSQL catalog that older nullability rules wrote,
`check` reports the catalog itself, `SQLETCH207`). Run `sqletch generate`
once against the dev database: it takes the snapshot again.

`sqletch explain` reports per-query coverage — which policies apply,
whether each is woven or opted out (with the reason). It reads
`.sqletch/explain/<target>/<query>.json`, which `generate` writes and
which holds the same data as a `policies` array, so CI can assert on
the opt-out set.

## Seeing the woven SQL

You never write the conjunct, so every place that shows you SQL shows
it woven — there is no view of your queries in which the policy is
missing:

- **`sqletch explain <Name>`** prints the policy coverage and the
  maximal rendering, read back from the last `generate` (no database,
  no recompilation).
- **`sqletch explain <Name> --enumerate`** prints every reachable
  shape's SQL, and **`--analyze`** plans each of them against the dev
  database. Both weave first, so what you read is what runs — the
  maximal shape is byte-identical to the cached rendering below.
- **`.sqletch/cache/oracle/<target>/<query>/<shape>.json`** holds the
  `rendered_sql` that was actually `PREPARE`d and typed. It is
  committed, so a policy change is a reviewable diff.
- **The generated `*.gen.go`** fragment table carries the conjunct in
  its skeleton text, which is what `runtime.Compose` concatenates.
- **`static_expansion`** materializes each shape to
  `.sqletch/expanded/<target>/<query>/*.sql` if you want the whole
  shape space on disk.

## The parameter

The policy parameter is typed by the oracle on PostgreSQL (where
`param.type` is asserted like a `-- @param` hint) and by `param.type`
on MySQL/SQLite (where it is mandatory). There is no ambient state and
no context extraction.

It is **an argument of the generated method**, not a field of the
params struct, and its type is a **distinct named type** declared once
per parameter in `policy.gen.go`:

```go
// policy.gen.go
type TenantID int64

func (q *Queries) ListOrders(
	ctx context.Context,
	tenantID TenantID,            // policy tenant_scope
	arg ListOrdersParams,
) ([]ListOrdersRow, error)
```

The reason is that Go cannot make a struct field mandatory. A keyed
composite literal that omits one compiles and yields the zero value,
so a policy parameter kept as a field would let

```go
q.ListOrders(ctx, gen.ListOrdersParams{Limit: 20})   // tenant_id == 0
```

compile, run, and return the rows of no tenant at all — the woven
predicate matching nothing rather than scoping the read. That failure
is silent: no error, just an empty result that looks like "nothing
matched". Only as an argument does forgetting the value fail to
compile, which is what makes "you cannot forget it" true of *your*
code and not only of the SQL.

The named type closes the next failure mode over: two policy arguments
of the same underlying type swapped at a call site. With plain `int64`
arguments,

```go
q.ListOrders(ctx, orgID, tenantID, arg)   // swapped — compiles
```

runs and scopes each predicate by the *other* policy's value. With one
distinct type per parameter (`TenantID`, `OrgID`), the wrong order is a
type mismatch. The type is shared by every query — and every policy —
that binds the same parameter name, so a `TenantID` obtained once flows
through all tenant-scoped call sites; construct it explicitly at the
boundary: `gen.TenantID(claims.TenantID)`. An untyped constant
(`q.AllAudit(ctx, 1, …)`) still converts implicitly, as untyped
constants do everywhere in Go. Two policies whose parameters share a
name but disagree on the Go type are rejected by `generate` and `check`
(SQLETCH310), also when both scope one query: align the declared
`param.type`s, or give one parameter another name.

The residual is an argument given an explicit zero (`TenantID(0)`,
`""`). That is a deliberate act rather than an oversight; policies
still guarantee the predicate's presence, never its argument's
correctness (see [Boundary](#boundary)). Unlike a `@filter-tree!`
scope — whose type is a struct, so `nil` does not compile — a policy
parameter's underlying type is an ordinary `int64` or `string`, and
its zero is an ordinary value of that type. There is no type-level way
to exclude it.

A query may use the policy parameter's name itself only as a plain
value parameter (`WHERE o.owner_id = :tenant_id`). The policy then
binds that parameter of the query: it stays a field of the params
struct, and it is never `Option[T]`, even when the query also writes
it to a nullable column. Every other use of the name in a query the
policy applies to is rejected (`SQLETCH125`), because it gives the
name another Go type or makes the value optional: an `@in(:tenant_id)`
list, an `@if-present` guard, a `@when` value, the control parameter
of a `@choose`, `@order-by` or `@filter-tree`, or a `@predicate`
argument. Rename the query's own parameter. A `-- @param` hint for the
name must write the type like the policy's `param.type`, apart from
letter case: `int8` does not match `bigint` (`SQLETCH125`).

Adding a policy therefore breaks every call site of every query it
touches, on purpose: a security control that could be adopted without
anyone revisiting the callers would be one whose absence nobody
notices either.

## Boundary

Policies constrain only sqletch-generated queries; hand-written SQL
and other ORMs in the same process are untouched. They express
conjunctive row filters — not column masking, not per-role rules. And
they guarantee the predicate is *present*, not that its argument is
*correct*: a process that passes the wrong tenant ID still reads the
wrong tenant. A function is not followed: a query that calls a
function reading a designated table (`FROM recent_orders()`), or reads
a view that calls one, gets no conjunct for that read and no
diagnostic. They complement `@filter-tree!` (caller-chosen filters;
a query may have both) and database row-level security (runtime
defense in depth that also covers non-sqletch clients) — use RLS *as
well*, not instead, where it exists.

On MySQL the guarantee holds for sessions that parse a statement the way
sqletch does: under the default `sql_mode`. Six modes change the
parse: `ANSI_QUOTES`, `NO_BACKSLASH_ESCAPES`, `PIPES_AS_CONCAT`, `HIGH_NOT_PRECEDENCE`, `IGNORE_SPACE` and `REAL_AS_FLOAT`. With
`NO_BACKSLASH_ESCAPES` or `ANSI_QUOTES` a string in the template can end
elsewhere, and text that was inside it (an `OR`, a comment opener)
becomes part of the statement, beside the woven predicate. Keep all
six out of the session `sql_mode` of every connection that runs the
generated queries, and call the generated `CheckSQLMode` at startup to
have a session with one of them refused
([Dialects — MySQL](04-dialects.md#mysql),
[Checking the MySQL sql_mode](07-runtime-and-generated-code.md#checking-the-mysql-sql_mode)).
