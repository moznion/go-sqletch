# Nullability

Every result column of a generated row struct is either a plain `T` or
an `optional.Option[T]`. This chapter explains how sqletch decides, why
it sometimes says "nullable" where you know better, and what to do
about it. The full design, including the counterexamples behind each
rule, is [design doc 05](../design/05-nullability.md).

## The contract

> A column is generated as `T` only if **no reachable shape** of the
> query can return NULL in it.

The guarantee is one-sided on purpose:

- A column typed `T` that receives NULL at runtime would be a sqletch
  bug — a NULL silently turned into a zero value, or a scan error in
  production.
- A column typed `Option[T]` that never actually holds NULL costs you
  an `.Unwrap()`/`OrElse` call. That is the accepted price.

So whenever the analysis cannot *prove* a column non-null, it says
nullable. No database protocol reports result nullability reliably
(MySQL's `NOT_NULL` flag degrades across joins and expressions;
PostgreSQL's describe carries none), so sqletch performs this analysis
itself, on
every dialect, from two inputs: the schema catalog (the `NOT NULL`
constraints your DDL declares) and the parse tree of the query.

Like everything else sqletch verifies, the decision covers every shape
at once: a template's dynamic parts never change a column's type
between calls.

## Seeing the reason: `sqletch explain`

`sqletch explain <Query>` prints each column's verdict together with
the rule that decided it:

```console
$ sqletch explain GetUserProfile
GetUserProfile
  …
  columns:
    id: int8 (not null; users.id is NOT NULL in the catalog)
    email: text (not null; users.email is NOT NULL in the catalog)
    nickname: text (nullable; users.nickname is nullable in the catalog)
    org_name: text (nullable; orgs.name is null-extended by an outer join)
```

When a column is `Option[T]` and you expected `T`, start here: the
reason names exactly which gate stopped the narrowing.

## How a column is decided

For each result column, in order:

1. **A forced verdict** — a `-- @nullable` directive in the query or an
   `overrides` entry in sqletch.yaml ([below](#overriding-a-verdict)) —
   wins outright.
2. **A direct column reference** (`u.email`) is non-null when
   *all* of these hold:
   - the column is `NOT NULL` in the catalog;
   - its table is not on the null-extended side of an outer join
     (the right side of `LEFT JOIN`, the left side of `RIGHT JOIN`,
     either side of `FULL JOIN`);
   - sqletch can trust where the database says the column came from
     (see [Provenance](#provenance-when-sqletch-stops-trusting-the-database)).
   On PostgreSQL 18, `RETURNING old.col` of an `INSERT` (also an upsert)
   and `RETURNING new.col` of a `DELETE` are always nullable: the row
   before an insert and the row after a delete do not exist, and the
   server returns NULL for each of their columns. `old.*` or `new.*`
   there makes every column of the statement nullable. The same holds
   for every expression that reads the row as a whole, such as
   `(old).col`, `col(old)` or `row_to_json(old)`, and for a column that
   is itself named `old` or `new` and is returned without a qualifier
   (write `tbl.old` to keep its verdict). In an `UPDATE` both rows exist
   and the columns keep their verdict.
3. **An unconditional `col IS NOT NULL` conjunct** in the WHERE clause
   makes that column non-null even when it would otherwise be nullable,
   because WHERE runs after the joins. "Unconditional" means skeleton
   text: a predicate inside `@if-present`, `@when`, `@choose`,
   `@filter-tree`, or a woven policy does not count. The table must
   also appear only once in the query (in a self join the database
   cannot tell `u1.org_id` from `u2.org_id`), and `UPDATE … RETURNING`
   never narrows this way (WHERE tests the old row, RETURNING returns
   the new one). Qualify the column when a `USING` or `NATURAL` join
   merges it: after `d LEFT JOIN orgs AS o USING (id)`, a bare
   `id IS NOT NULL` tests `d.id` and does not make `o.id` non-null, while
   `o.id IS NOT NULL` does. Under a `NATURAL` join this applies to every
   bare column name. Give each table, subquery and join group its own
   alias: a filter on, or an aggregate over, a column of an alias that is
   used twice may not count. On PostgreSQL, a filter on a column that an
   alias list renames does not count (`m.org IS NOT NULL` with
   `members AS m(k, mail, org)`), and neither does a filter on a bare column
   of a join group with such a list. Rename the column in the select list
   instead (`m.org_id AS org`).
4. **An expression column** (`count(*)`, `lower(email)`,
   `a + b`, …) is nullable unless it is *provably total* — non-null
   regardless of the data:
   - `count(…)`, `now()`;
   - non-NULL literals, `EXISTS (…)` and `x IS [NOT] NULL`. On MySQL and
     SQLite a signed number (`-1`) is not a literal but an expression, so
     `coalesce(n, -1)` is nullable there and `coalesce(n, 0)` is not;
   - on PostgreSQL and MySQL, boolean tests such as `(a > b) IS TRUE`
     (on SQLite they are nullable);
   - on PostgreSQL, the SQL value functions: `current_timestamp`,
     `current_date`, `localtimestamp`, `current_user` and the like,
     except `current_schema`, which can be NULL. On MySQL and SQLite
     `CURRENT_TIMESTAMP` is nullable;
   - `coalesce(…)` with at least one total argument
     (`coalesce(nickname, '')` is non-null; `coalesce(a, b)` over two
     columns is not, even when one of them is `NOT NULL`);
   - casts: on SQLite a cast of a total expression. On MySQL none (a
     failing `CAST` yields NULL). On PostgreSQL a cast function can
     return NULL (`'null'::jsonb::int` on PostgreSQL 18,
     `'infinity'::timestamp::time`, a user-defined cast), so a cast
     is total only when its target is a built-in scalar type written
     in a spelling that can name nothing else, and it is
     - written directly on a string literal (`'5'::int`,
       `interval '1 day'`, `'abc'::varchar(2)`), or
     - a cast between two such types that PostgreSQL ships a cast for
       (a user cannot define a cast for such a pair), of: a number,
       boolean or bit-string literal (`0::bigint`);
       `x IS [NOT] NULL`, a boolean test, `EXISTS (…)`, and
       `AND`/`OR`/`NOT` over these (`(x IS NULL)::int`); or another
       such cast (`'2026-01-01'::timestamp::pg_catalog.date`).

     The types are the integer, floating-point and `numeric` types,
     `boolean`, `text`, `varchar`, `char`, `bytea`, `uuid`, the bit
     strings and the date/time types. The spellings that count:
     - the SQL keywords: `smallint`, `int`/`integer`, `bigint`,
       `real`, `double precision`/`float`, `numeric`/`decimal`,
       `boolean`, `char`/`character`, `varchar`/`character varying`,
       `bit`, `bit varying`, `timestamp`, `time` (each
       `with`/`without time zone`) and `interval`;
     - any of the types by its catalog name behind `pg_catalog.`:
       `pg_catalog.text`, `pg_catalog.date`, `pg_catalog.bytea`,
       `pg_catalog.uuid`, `pg_catalog.int8`.

     A bare catalog name does not count — `text`, `date`, `int4`,
     `int8`, `bool`, `float8`, `timestamptz`, `uuid`, `bytea`, and
     `date '2026-01-01'` — because `search_path` or a temporary type
     can make it another type: write `'x'::pg_catalog.text`,
     `'2026-01-01'::pg_catalog.date`,
     `timestamp with time zone '…'`. A quoted name that spells a SQL
     type (`1::"bigint"`) names a user type, and a string literal cast
     to a user type, a domain, an array, `json` or `jsonb` is not total
     either.

     A conversion PostgreSQL does without a shipped cast is not total,
     because a user-defined cast can replace it: an integer or a date
     to text (`1::pg_catalog.text`), text to anything but `varchar` and
     `char` (`'5'::varchar::int`). Neither are the casts of a
     `timestamp` (with or without time zone) to `time` (NULL for
     `infinity`).

     A cast of a column, of an operator expression (`(a = b)::int`),
     of `coalesce(…)` or of any function call (`count(*)::int`
     included) is nullable; write
     `coalesce(<cast>, <literal>)` to get a non-null column, with the
     literal bare or typed directly in a spelling that counts
     (`coalesce(n::text, '')`, `coalesce(n::bigint, '0'::bigint)`);
   - `sum`/`min`/`max`/`avg` over a single `NOT NULL` column of a
     non-null-extended table, under a `GROUP BY` without grouping
     sets, `FILTER`, or `OVER` (every group is non-empty, so the
     aggregate has an input). As in 3, a column that an alias list renames
     does not count. On SQLite this holds for `min` and `max` only: `sum` and
     `avg` are NULL when the group holds both `+Inf` and `-Inf`, and
     sqletch does not judge whether a column can store them. Write
     `coalesce(sum(x), 0)` there.

   Anything else — any other function call, arithmetic, `CASE`, a
   scalar subquery — is nullable. Add a `coalesce` or an override
   when you know better.

## Optional fragments never make a column non-null

The single most important rule: **conditional parts of a template are
ignored when deciding nullability.**

```sql
-- name: ListMembers :many
SELECT u.id, u.org_id
FROM users AS u
@if-present(org)
JOIN orgs AS o ON o.id = u.org_id AND o.slug = :org
@endif
WHERE TRUE
@when(only_assigned = true)
  AND u.org_id IS NOT NULL
@end
LIMIT :limit;
```

With `org` present the INNER JOIN filters out users whose `org_id` is
NULL; with `only_assigned` true the predicate does. But both are
optional — in the shape where neither applies, `org_id` can be NULL,
so it is `Option[int64]`. Narrowing from a guarded join or predicate
would be correct in some shapes and wrong in others, and one generated
struct serves all of them.

The rule has a structural counterpart: optional joins may not
contribute result columns and must be `INNER` or `LEFT` (rule R2,
SQLETCH1xx). That is what guarantees a guarded join can never
null-extend a column you select.

`@choose` projection cases are analyzed one by one, and the column is
nullable if it is nullable in *any* case. Other blocks matter, too, because
their cases combine freely: a `GROUP BY` counts only if every case has one, and
an aggregate or a `ROLLUP`/`CUBE`/`GROUPING SETS` in any case counts for all of
them. If one block selects `count(*)` or `t.id`, and another groups by `t.id` or
`ROLLUP (t.id)`, the column is nullable.

## Provenance: when sqletch stops trusting the database

For a direct column reference, the database's prepare/describe answer
says which base table and column a result column came from. sqletch
cross-checks that answer against the query's own FROM list before
using it, because engines attribute columns *through* derived tables,
CTEs, set operations, and (on SQLite) views — a column read from
`users` inside a LEFT-JOINed derived table is still reported as
`users.email`, a `NOT NULL` column, even though the join can null it.

What this means in practice:

- **Derived tables and CTEs** are analyzed recursively; a NULL-extending
  join *outside* them carries into their columns. If the same table is
  reached by several paths and any path can null it, it is nullable.
- **These disable narrowing for the whole statement** (every column
  sourced from a table becomes nullable; total expressions are
  unaffected unless noted):
  - a statement-level `UNION`/`INTERSECT`/`EXCEPT` (total expressions
    become nullable too: another branch can supply NULL);
  - `GROUP BY ROLLUP`/`CUBE`/`GROUPING SETS` (super-aggregate rows put
    NULL in grouping columns and grouping expressions, so every total
    expression except `count(…)` becomes nullable too);
  - on MySQL and SQLite, an aggregate without `GROUP BY`
    ([below](#columns-beside-an-aggregate-without-group-by));
  - on MySQL and SQLite, a database-qualified table name
    (`otherdb.users`);
  - any view referenced anywhere in the statement, a subquery included,
    on every dialect: what the view's body does is not visible to the
    analysis. The columns of the view and those of the tables beside it
    are nullable.
- **These disable narrowing for the tables they mention**: a set
  operation, grouping sets, columns beside an aggregate without `GROUP BY`,
  or `WITH RECURSIVE` *inside* a derived table or CTE; a data-modifying CTE; and, on SQLite, a derived table or
  CTE with a scalar subquery in its select list or in a row of `VALUES`. Mentioning a CTE
  counts as mentioning the tables that CTE reads. A CTE that an earlier
  definition of the same `WITH` list reads by name also disables
  narrowing for the tables it mentions. On MySQL, so does a nested `WITH`
  that redefines a name read by a CTE it uses. On SQLite and MySQL a CTE name
  spelled in another case counts as the same name here.
- **An outer column returned by a `LATERAL` subquery** is NULL when the
  subquery is on the null-extended side of a join, or when its
  `GROUP BY ROLLUP`/`CUBE`/`GROUPING SETS` nulls it. On PostgreSQL this
  disables narrowing for the table the column comes from: in
  `SELECT u.id, l.id AS lid FROM users AS u LEFT JOIN LATERAL (SELECT u.id FROM orders AS o WHERE o.user_id = u.id) AS l ON true`
  both columns are nullable. Select `u.id` from `users` only, and it stays
  non-null; using it in the subquery's `WHERE` or in an expression has no
  effect on it. A cast (`u.id::bigint`) counts as the column itself, and so
  does a one-argument call named after the type of any column in your schema
  (`date(u.created_on)`) or after a polymorphic type (`anyelement(u.name)`);
  `abs(u.id)` or `u.id + 0` does not. On MySQL an outer column returned by a
  `LATERAL` subquery is always nullable, and the table keeps its verdicts.
- **A column renamed inside a derived table or CTE is nullable on MySQL.**
  MySQL reports such a column under its new name, so sqletch cannot rely on
  the report: in
  `SELECT d.id FROM (SELECT DISTINCT org_id AS id FROM members) AS d` the
  column is reported as `members.id`. A column that keeps its name
  (`SELECT DISTINCT id FROM members`) keeps its verdict. The same holds for
  names given by a column list (`WITH d(id) AS …`). To get a non-null
  column, select it under its own name inside, and rename it in the
  outermost select list. Do not alias the table inside a plain subquery
  either: MySQL then reports the alias (`x` in
  `SELECT d.id FROM (SELECT x.id FROM members AS x) AS d`), and the column is
  nullable.
- **List the columns instead of `SELECT *` over a `NATURAL` join with a
  derived table or CTE on MySQL**, and over a `USING` join when the `FROM`
  clause also has a `RIGHT JOIN` or a parenthesized join. The same goes for
  a parenthesized `RIGHT JOIN` inside a longer join, as in
  `a CROSS JOIN (b RIGHT JOIN c ON …) LEFT JOIN d ON …`. sqletch does not
  know the order of such a star's columns, so a column whose name several of
  the joined relations have can come out nullable. `SELECT d.id, t.name`
  keeps the verdicts.
- **An expression over a column is nullable on MySQL** even where MySQL
  reports the column as its source, as for `+t.id` or `(SELECT t.id)`.
- **MySQL table names spelled in another case** (`FROM Users` for a
  table `users`) name the table only under some
  `lower_case_table_names` settings, so that spelling never makes a
  column non-null. Spell table, CTE and alias names as declared.
- **PostgreSQL inheritance**: a child table can drop an inherited
  `NOT NULL`, so a parent with children narrows only under `FROM ONLY`.
  (Partitioned tables are unaffected; partitions cannot drop it.)
- **PostgreSQL foreign-table partitions and children**: PostgreSQL does
  not check a foreign table's `NOT NULL`, so a table with a foreign
  table among its partitions or inheritance children, at any depth,
  never narrows. A partition read by its own name still does. A name
  that a foreign table carries, written without a schema, never narrows
  either, also when another schema has an ordinary table of that name:
  write the schema (`aux.ft`) to read that table.
- **PostgreSQL calls with one argument of a user-defined type**:
  PostgreSQL reads `max(b.p)` as the field `(b.p).max` when `p` is a
  composite value with a field `max`, and `now(s)` as the column
  `s.now`. So `sum`, `min`, `max` and `avg` are non-null only over a
  column of a built-in type (a column of an enum, domain or composite
  type is nullable under them), and `now` only without an argument.
  `count` is unaffected.
- **PostgreSQL functions named like a builtin**: when the schema defines
  a function named `count`, `now`, `sum`, `min`, `max` or `avg` (in
  any schema, `pg_catalog` included, with any arguments), PostgreSQL can resolve an unqualified
  call to it (`count(bigint)` is a closer match than the builtin
  `count("any")`). Every call under that name is then nullable, the
  `pg_catalog.`-qualified one included. Give the function another name
  to get the builtin's verdict back.
- **MySQL stored functions named like a builtin**: a call with a qualified
  or quoted name (`mydb.coalesce(a, 1)`, `` `now`() ``) is nullable, and
  so is `count (x)` with a space before the parenthesis, because MySQL looks
  up a stored function for it. Write `count(x)`, `now()` and
  `coalesce(a, 1)`.
- **PostgreSQL tables of one name in two schemas**: `search_path` decides
  which one `users` reads, and sqletch does not know it. `max(u.score)` is
  then non-null only if `score` is `NOT NULL` in both, and
  `u.score IS NOT NULL` counts only if both have the column. Write the schema
  (`public.users AS u`) to name one. Plain columns are not affected.
- **PostgreSQL `NOT NULL … NOT VALID`** (PostgreSQL 18): a constraint
  added with `NOT VALID` does not check the rows that were there, so the
  column stays nullable until `ALTER TABLE … VALIDATE CONSTRAINT` is in
  the schema too.
- **Scalar subqueries in the select list or in `RETURNING`** return NULL
  when they match no row, so they are nullable, whatever column they read.

`explain` names the gate in each case ("narrowing disabled: statement
is a set operation", "… is exposed through a hazardous subquery", …).

### Columns beside an aggregate without GROUP BY

A query that aggregates without `GROUP BY` returns one row even when no row
matches, and every plain column is NULL in it:

```sql
SELECT count(*) AS n, m.email FROM members AS m WHERE m.id = :id;
-- no such member: n = 0, email = NULL
```

SQLite accepts such a query, and so does MySQL when `ONLY_FULL_GROUP_BY` is off
or the filter fixes the column, as here. `email` is therefore nullable, even
with `m.email IS NOT NULL` in the WHERE clause; `n` is not. It makes no
difference whether the aggregate stands in the select list, in `HAVING`, inside
a larger expression or a window definition, or in a subquery that applies it to
a column of the outer query, as in `(SELECT count(m.id) FROM orgs)`. With a
`GROUP BY` the row does not appear, and the columns keep their verdicts:
`GROUP BY m.id, m.email` returns no row for an unknown member.

On MySQL, an aggregate that reads no column, in the WHERE, ON or VALUES of a
subquery, belongs to a query around the subquery, as in
`(SELECT 1 FROM orgs WHERE count(*) > 0)`. sqletch does not determine which
one, and makes every plain column of the statement nullable.

sqletch does not recognize a loadable aggregate function on MySQL
(`CREATE AGGREGATE FUNCTION`). Mark a column beside one with
`-- @nullable <column>: true`. PostgreSQL rejects plain columns beside such an
aggregate.

## Overriding a verdict

When an application invariant guarantees a column is non-null and the
analysis cannot see it, force the verdict instead of editing generated
code. There are two spellings with identical meaning; pick one per
column.

In the template, next to the SQL whose invariant it states (preferred
when the reason is local to the query):

```sql
-- name: ListMembers :many
-- @nullable org_id: false
SELECT u.id, u.org_id
…
```

Or in sqletch.yaml:

```yaml
overrides:
  - query: ListMembers
    column: org_id      # the result column's output name (alias)
    nullable: false
```

`true` forces the other direction, which is always safe. Either way
the verdict applies in every shape of the query, and `explain` names
where it was declared:

```console
    org_id: int8 (not null; forced by -- @nullable)
    org_id: int8 (not null; forced by sqletch.yaml overrides)
```

A column's nullability is declared in exactly **one** place: the same
query and column in both the directive and `overrides` is
**SQLETCH319**, an error even when the two agree, so they can never
drift apart on a later edit. Delete one of them. A malformed directive
(a value other than lowercase `true`/`false`, or a second `@nullable`
for the same column) is **SQLETCH018** and forces nothing. See
[annotations](03-annotations.md) for the directive's full syntax.

An override is **your** claim, not a proof: the compiler cannot check
it. A wrong `nullable: false` on a column that does return NULL is
not silent — every driver fails the scan with an error on the first
NULL row (pinned by the dev-database suites) — but it turns a type you
could handle into a runtime failure. Prefer a rewrite that makes the
fact visible to the analysis when one exists:

| Instead of overriding … | write |
|---|---|
| a column you filter for non-NULL anyway | an unconditional `AND col IS NOT NULL` |
| a nullable column with a natural default | `coalesce(col, '') AS col` |
| an aggregate over a possibly-empty input | `coalesce(sum(x), 0) AS total` |
| a PostgreSQL parent table with children | `FROM ONLY parent` |

Both spellings are keyed by output column name:

- an override naming no result column is **SQLETCH312** (a warning: the
  override is dead — usually a renamed alias); reported at the
  directive, or at the config file for an `overrides` entry;
- one matching several same-named columns is **SQLETCH313**
  (it forces all of them; give them distinct aliases);
- an `overrides` entry naming a query that exists in several targets is
  **SQLETCH317** (it applies to all of them). A directive belongs to
  its own query and has no such ambiguity.

Forced verdicts are a code-generation input only: they never change
renderings or what is verified, and never enter the cache fingerprint.
The one cache effect is the directive's: like every annotation its
comment stays in the query text, so adding or editing a `@nullable`
re-keys that query's oracle entries (one cold `generate`); an
`overrides` edit re-keys nothing.

## Parameters

Nullability of *parameters* (whether you may pass SQL NULL) is a
separate, derived property: a parameter is `optional.Option[T]` only
when every place it is bound writes a nullable column. See
[nullable value parameters](02-template-language.md#nullable-value-parameters).

## How this is kept honest

The analysis is a whitelist that under-reports by design, and its
claims about engine behavior are pinned against the real databases:
the dev-database suites (`TestNullabilitySoundnessAdversarial` and its
MySQL/SQLite variants) seed NULLs into every nullable column and run
each proven counterexample — guarded joins, derived tables, set
operations, views, inheritance, scalar subqueries — asserting the
column stays nullable. A new precision rule is admitted only with such
a counterexample suite behind it (see
[the testing policy](../development/testing.md)).
