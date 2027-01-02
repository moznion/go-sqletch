# sqletch Design — 05: Nullability Analysis (Phase P5)

Deliverable: `internal/nullability` — decide, per result column, Go
pointer-ness under the spec's **per-shape-sound discipline**: narrow
only through the skeleton; guarded fragments never narrow; the result
is a correct upper bound on nullability for *every* reachable shape.

Prerequisites: P2 (tree facade), P4 (Desc with source-column refs,
Catalog).

## 1. Contract

```go
// internal/nullability
func Analyze(profile dialect.LexerProfile, maxTree dialect.Tree,
    maxR ast.Rendering, desc dialect.Desc, cat *cache.Catalog,
    overrides map[string]Verdict) []bool // per result column: nullable?
```

Correctness invariant (enforced by the property test, §5): if
`Analyze` says column i is non-nullable, then **no reachable shape**
can return NULL in column i. False positives (claiming nullable when
actually always non-null) are permitted and expected — they cost a
pointer, not a runtime panic.

## 2. Relation nullability (skeleton-only)

Classify every relation in the maximal tree:

- Skeleton relations: nullable-side ⟺ on the null-extended side of a
  *skeleton* outer join (right side of LEFT JOIN, either side of FULL —
  FULL only occurs in skeleton; guarded joins are INNER/LEFT by R2).
- **Guarded joins: ignored entirely.** They are INNER/LEFT and
  contribute no result columns (R2), so they can filter rows but never
  null-extend any column that reaches the result. This single line is
  what makes the analysis shape-independent — do not "improve" it by
  reasoning about guarded INNER joins implying non-nullness (that was
  review counterexample F1(b); it breaks per-shape soundness).

## 2a. Provenance trust (soundness delta, 2026-08)

Rule 2 below narrows from `SrcRel` — the engine's report of which
base table a result column came from. The original implementation
trusted that report unconditionally and cross-referenced it against a
*name-based* reading of the FROM list; the deterministic adversarial
suite (`TestNullabilitySoundnessAdversarial` and its MySQL/SQLite
variants) proved four NULL-into-value counterexamples in that gap:

- PostgreSQL's `resorigtbl` (and SQLite's column-origin API) resolve
  THROUGH derived tables and CTEs to base-table OIDs the FROM list
  never mentions — a null-extended derived table narrowed as if its
  base table were joined directly.
- A schema-qualified join (`LEFT JOIN aux.orgs`) lost its qualifier in
  `RelRef` and marked the *wrong* same-named table as null-extended.
- `GROUP BY ROLLUP/CUBE/GROUPING SETS` nulls grouping columns in
  super-aggregate rows regardless of catalog NOT NULL.
- SQLite attributes compound-select (UNION) output to the first
  branch's table.

SrcRel narrowing is therefore gated on **provenance trust**:

- **Presence**: the source OID must be accounted for by a skeleton
  FROM relation, resolved schema-aware (`RelRef.Schema` +
  `Catalog.LookupQualified`; an explicit qualifier never falls back to
  another schema). An unaccounted OID fails SAFE to nullable — this
  also covers FROM constructs the frontend does not model
  (e.g. an unrecognized range item simply never becomes present).
- **Kill-switches** (`Tree.HasSetOperation`, `Tree.HasGroupingSets`,
  `Tree.HasUnresolvableProvenance`, an aggregate without GROUP BY (§2c),
  plus a SQLite view referenced anywhere in the statement): a
  statement-level set operation
  or grouping set disables SrcRel narrowing for the whole statement,
  as does any database-qualified table reference on MySQL/SQLite
  (their wire attribution is name-based and database-blind — deep,
  subqueries included), as does any view on SQLite (its columns are
  attributed through to base tables past an invisible body — see §2a
  Views). Derived tables and CTEs are handled by
  RECURSION instead (§2b). INSERT is exempt on PostgreSQL (RETURNING
  columns are attributed to the target relation only); sublinks are
  not FROM-reachable and stay transparent.

**Sources reported by name (MySQL).** PostgreSQL and SQLite report the
column that supplies a value. MySQL does so only for a column of a table in
the statement's own FROM; for one read through a derived table or CTE it
reports names (observed on 8.4 with `COM_STMT_PREPARE`):

| How the value is read | `org_name` | `org_table` |
|---|---|---|
| a column, through a body MySQL materializes (`DISTINCT`, `LIMIT`, `GROUP BY`, a window function, a scalar subquery in the select list) | the body's output name, or the column list's | the table that supplies the value |
| through a body MySQL merges into the outer query | the body's output name | the alias, inside the body, of the table, materialized derived table or materialized CTE it reads |
| an expression of a materialized CTE, through another materialized body | that body's output name | the CTE's name |
| any other expression | the output name | empty |

So `SELECT d.n FROM (SELECT DISTINCT x.r AS n FROM ta AS x) AS d` is
reported as `ta.n`, whatever `ta.n` is, and a CTE or alias named `tb` is
reported as the table `tb`. Parentheses, a unary plus and
`(SELECT d.n)` keep the report of their operand. A scalar subquery can also
have a source of its own: in a grouped query, `(SELECT tb.n)` over
`ta AS tb` is reported as the table `tb`, and with
`optimizer_switch='subquery_to_derived=on'`, which a query can set in a
hint, a subquery is reported as the column it selects.

Where the profile declares this (`dialect.NamedProvenance`), a column is
non-null only when the parse tree **confirms** the report
(`internal/nullability/named.go`), in addition to every other rule here:

- The analyzer follows the column's name through the derived tables and CTEs
  to a table column, resolving aliases, column lists and stars. The report is
  confirmed when that column is the reported one. A column that keeps its
  name through every level therefore keeps its verdict; a renamed one does
  not, nor does a name that leads to an expression, to the outer column of a
  `LATERAL` body, or to a name whose meaning depends on the server's
  identifier case sensitivity. Inside a `LATERAL` body, a name that only a
  star lists does not count: the column may be `INVISIBLE`, and the name then
  is the outer column.
- A bare column, or a star's column, of a table in the statement's own FROM
  needs no confirmation. An expression in the statement's select list is
  never confirmed.
- A bare name that several relations have is a column `USING` or `NATURAL`
  merges. The merged value is non-null if any of the merged columns is NOT
  NULL and not null-extended, so one of them suffices, provided it certainly
  exists in every shape: a column that only a star lists does not count
  (the catalog lists `INVISIBLE` columns, a star omits them), nor does one
  from a guarded join.
- The columns of a star, at the statement or under a column list, are matched
  by position. `USING` puts the merged columns first
  (`dialect.StarMerger`). The order is not modelled for a `NATURAL` join
  (whether it merges an `INVISIBLE` column is unknown), for a `USING` join
  combined with any `RIGHT JOIN` (MySQL moves the right side first), or for
  a `USING` join beside a parenthesized join on the right. Nor is it known
  where the parser exchanged the operands of a parenthesized `RIGHT JOIN`, as
  in `a CROSS JOIN (b RIGHT JOIN c ON …) LEFT JOIN d ON …`: the tree then has
  fewer right joins than the text (`joinsInWrittenOrder`), while the server
  keeps the written order. For these, and for
  a relation whose columns are unknown, a column list has no sources, and
  every relation that has a statement column's name must confirm the report.

**Plain inheritance** (2026-08): a PostgreSQL inheritance child can
DROP an inherited NOT NULL (proven on PG 16), so a parent scan can
return NULL where `attnotnull` says otherwise. The catalog records
`has_children` (`relhassubclass AND relkind = 'r'`; omitempty keeps
inheritance-free catalogs byte-identical) and the analyzer refuses to
narrow such a table's columns unless the reference is `FROM ONLY`
(`RelRef.Only`) or a skeleton IS NOT NULL filter applies. Partitioned
parents are exempt: partitions cannot drop an inherited NOT NULL
(42P16, pinned by the probe).

**Foreign descendants**: PostgreSQL never checks a foreign table's
NOT NULL, and a read of a partitioned table or an inheritance parent
returns the rows of its foreign partitions and children. The snapshot
keeps no table for a foreign table, but `Catalog.Inherits` lists its
inheritance edge, so a descendant that `Catalog.Tables` does not hold
is one (`Catalog.ForeignDescendants`; no catalog field of its own).
The analyzer treats every relation above such a descendant, at any
depth, like a table with `has_children`: no narrowing unless the
reference is `FROM ONLY` or a skeleton IS NOT NULL filter applies
(`nameKeys.unenforced` is the one place both hazards are read).

A PostgreSQL catalog without the inheritance record
(`Catalog.Inheritance` below `cache.InheritanceVersion`) does not say
which tables have descendants, so `nameKeys.unenforced` holds for every
table of it: nothing narrows except under `FROM ONLY` or a skeleton
IS NOT NULL filter, whichever caller hands the analyzer the catalog.
`generate` does not keep such a catalog, with or without policies, and
`check` reports it as `SQLETCH207` instead of comparing generated
files (design 04 §3). The foreign-descendant rule reads
`Catalog.Inherits` as every snapshot with a nullability record already
wrote it, so it needs no new version of that record.

**One name in two schemas**: the server's search path decides which table
an unqualified name reads, and the catalog does not hold that path. So
`nameKeys.tables` returns every table of the name, and the rules part:

- A hazard lands on each of them.
- A column that reports one of them as its source narrows by that table: the
  report settles which one the name denotes.
- A verdict by name alone must hold for each of them: a strict aggregate's
  argument must be NOT NULL in all, and an `IS NOT NULL` filter needs the
  column in all and counts for a table that the query reads only there.
- A view that shares its name with a table of another schema does not disable
  the statement: PostgreSQL reports a view's columns as the view's own.

`TestNullabilitySearchPath` executes these under `search_path = app, public`.

**Foreign table names**: the catalog holds no table for a foreign
table, so a name written in a query could be taken for the catalog table
of the same name in another schema, although the search path finds the
foreign table first: with `aux.ft` and a foreign `public.ft`,
`max(f.id) … FROM ft AS f GROUP BY f.k` reads the foreign table. The
snapshot names the foreign tables (`Catalog.ForeignTables`, nullability
record version 3), and `nameKeys.tables` gives a name that may denote
one (unqualified: in any schema) no certain table: no grant follows
from it. The schema-qualified name of the catalog table still narrows.
`TestNullabilitySoundness_ForeignPartition` executes both.

## 2b. Recursive provenance (2026-08)

Derived tables and CTEs originally triggered a wholesale kill-switch.
They are now analyzed RECURSIVELY: the facades hand out sub-trees
(`Tree.DerivedRels`, `Tree.CTEs`) and `collectPresence` walks them,
so a clean subquery contributes its relations to the presence map —
with the enclosing side's null-extension compounded in — instead of
distrusting the whole statement. Mechanics:

- A FROM reference whose name matches an in-scope CTE resolves to the
  CTE definition, never the catalog (shadowing); the definition's own
  name is out of scope inside its body.
- CTE scope is POSITIONAL, matching engine name resolution. The whole
  WITH list is visible to the enclosing SELECT/DML FROM (and to derived
  tables), but a definition's own body sees only the outer environment
  plus the definitions that PRECEDE it in the list. PostgreSQL and
  MySQL resolve a name inside a non-recursive CTE body against earlier
  definitions only, so a FORWARD reference binds to an outer/base
  relation — never to the later same-named CTE. Keying the body scope
  positionally is what keeps that base relation's null-extension hazard
  from being dropped: analyzing the forward reference as the later CTE
  would hide the LEFT JOIN inside the earlier body, and a second clean
  instance of the base table (e.g. a schema-qualified `public.orgs`)
  would then unsoundly narrow the column
  (`forward_cte_reference_base_table`). SQLite makes a whole WITH list
  visible within each body, so there the same name means the LATER CTE.
  The analyzer takes both readings on every dialect: the name is resolved
  positionally, and every table the later definition's body
  mentions is poisoned (`later_cte_*`). A visible definition of the name
  between the reference and the later one hides it. A name read inside its
  own body is not a later one, so `WITH orgs AS (SELECT … FROM orgs)` keeps its
  verdicts.
- MySQL resolves the names in a CTE's body again at each reference, in the
  scope of the reference (`dialect.CTEReferenceScope`). A WITH nested
  between the definition and the reference can therefore redefine a table
  or CTE that the body, or a CTE the body reads, names. Such a reference
  poisons every table that either reading reaches
  (`nameKeys.rebound`, `TestNullabilityNameFold_MySQL*`). PostgreSQL and
  SQLite bind the body where it is defined, so their verdicts do not change.
- Null-extension compounds: a table inside a derived body is
  null-extended if ITS side is, or if ANY enclosing derived/CTE
  reference sits on a null-extended side.
- Hazardous sub-levels POISON instead of contributing: a set
  operation (SQLite attributes compound output to a branch's base
  table even one level down — proven by
  union_in_derived_with_direct_instance), grouping sets, or a WITH
  RECURSIVE definition marks every table its body mentions
  (schema-aware, via `DeepTables`) as poisoned; a poisoned OID never
  narrows, even when another path exposes it cleanly. On SQLite a body
  that projects a scalar subquery, in its select list or in a row of
  `VALUES`, is hazardous too: the engine attributes the column through the
  subquery, which yields NULL when no row matches. So is a body that selects
  columns beside an aggregate without GROUP BY (§2c).
- In the statement's own select list or RETURNING list, a scalar subquery on
  SQLite is nullable for the same reason; beside a star its position is
  unknown, and no column narrows from its source (`sublinkColumns`).
- A LATERAL body can return a column of an OUTER relation, and PostgreSQL
  attributes it to that relation's table, which the body does not mention.
  If such a body is null-extended or hazardous, the tables behind the outer
  relations it returns columns of are poisoned
  (`internal/nullability/lateral.go`). This covers every body inside a
  LATERAL one (derived tables, CTEs, nested LATERAL items) and outer
  relations that are themselves derived tables, CTEs or LATERAL items. Only
  select items that PostgreSQL attributes to a column count
  (`TargetItem.Origins`), which are those its parser turns into a plain
  column. An outer column in a filter or any other expression poisons
  nothing. The forms, which can be nested in each other and in parentheses:

  | Form | Attributed to a column |
  |---|---|
  | `t.c`, `c`, `s.t.c`, `t.*`, `(t).*` | always |
  | `(t).c`, `c(t)`, `(t.*).c`, `c(t.*)` | when `c` is a column of `t` |
  | `x::type`, `CAST(x AS type)` | when `x` already has the type and its modifier; the analyzer assumes it does |
  | `type(x)`, `s.type(x)`, `(x).type`, `TREAT(x AS type)` | when `x` already has the type |
  | `anyelement(x)`, `(x).anyelement` and the other polymorphic types | when `x` is a string (`text`, `varchar`, …) |
  | `record(d)`, `(d).record`, `d.record` below one of the row forms | when `d` is a derived table or CTE, whose row has the type `record` |

  `COLLATE`, subscripts, operators, `coalesce`, scalar subqueries and fields
  of a composite column are never attributed.
  - The parse tree cannot tell `c(t)`, `type(x)` and a function call apart, so
    a call with one argument, and `(x).name`, has one origin per reading and
    each is followed. The reading as a cast to a polymorphic type always
    counts. That to another type counts only if some column in the
    catalog has a type of that name (`ColumnOrigin.Casts`): only a column
    in the catalog can be judged non-null, and the cast keeps its source only
    when it names the column's type. So `abs(t.c)` poisons nothing, unless a
    column has a user-defined type `abs`; `text(t.c)` poisons t's table when
    any column of the schema is a `text`, even if `t.c` is not.
  - A name is resolved from the inside out and stops at the first relation
    that must have it. A relation that only may have it is poisoned as well,
    and the search goes on. This is a relation whose names are not all known
    (a function, a body with a star or an unnamed item, a name that a later
    CTE of a `WITH RECURSIVE` list may take), one with other names
    (`RelRef.Renamed`: a column list, a join alias or a `USING` alias), and
    any relation with the table's name when the item names a schema. A table
    named without a schema must have the column only if every catalog table
    of that name has it and the name does not start with `pg_`: the server's
    `search_path`, which starts with `pg_catalog`, decides which one it is.
  - The relations that a LATERAL item sees are those before it. The item is
    found by `RelRef.Derived`, not by its alias, which can be missing or
    repeated.
  - An outer column that a clean, inner-joined LATERAL body returns keeps
    its verdict, also under an `IS NOT NULL` filter on the outer relation.
  - On MySQL an outer column never confirms the reported name (§2a), so it
    is nullable and the outer relation keeps its verdicts. SQLite has no
    LATERAL.
- A data-modifying CTE (nil sub-tree) grants nothing and poisons every
  table its body mentions (`CTEDef.PoisonTables`): PostgreSQL attributes
  RETURNING columns to base tables that a join inside the DML can
  null-extend.
- Poisoning follows CTE names, because engines attribute columns through
  CTEs. An unqualified name in a hazardous body that may denote a CTE
  poisons everything that CTE's body mentions, transitively. The mentioned
  names carry no scope, so `poison` takes every reading: all definitions
  of the name in the enclosing WITH lists, later ones included
  (`WITH RECURSIVE`, and any WITH list on SQLite, make them visible), and
  every base table it may denote (a DML target is the table even when a
  CTE has its name). A CTE that a hazardous body does not reach keeps its
  verdicts.
- Hazard merging over ALL paths resolves the dual-instance case: the
  same table joined directly and wrapped in a null-extended derived
  table is null-extended, period.
- The IS NOT NULL filter's single-instance requirement counts
  instances ACROSS levels and rejects poisoned OIDs — the
  (SrcRel, SrcAtt) key cannot tell paths apart.
- Guard exclusion inside subqueries rides on PostgreSQL's absolute
  node offsets; MySQL/SQLite sub-relations carry no offsets (Loc -1),
  where R2 (guarded joins contribute no result columns) is the
  backstop.

`FuzzProvenanceFlags` pins the facades against parser drift: an
independent reflection scan of each level (same boundaries — sublinks
skipped, subquery bodies counted but not entered) must agree with the
facade's enumeration, recursing exactly where the analyzer recurses.

**Names compare the way the engine compares them**
(`dialect.IdentFolds`, design 01 "Identifier comparison keys"). The
analyzer takes the dialect profile as a parameter and looks every
relation, CTE, view, qualifier and column name up through its keys
(`nameKeys`):

- A **hazard** lands on everything the name MAY denote ("may" key):
  null extension, inheritance, poisoning, the view kill-switch, the
  instance count and the ambiguity of a bare column. Two catalog tables or
  two CTEs can share a "may" key (MySQL `ta` and `TA`); each receives the
  hazard. So does each CTE that poisoning follows and each later CTE that a
  body may read.
- A **grant** needs the one thing the name MUST denote ("must" key):
  presence, an `IS NOT NULL` filter and a strict aggregate's argument.
  For presence, one of several tables of different schemas is enough (§2a).
  Hiding needs it too: a CTE hides the catalog, and a visible CTE hides a
  later one, only when the reference must denote it.
- A reference that only may denote a CTE contributes the CTE body's
  hazards and the catalog table's, and grants nothing. An inner CTE
  replaces an outer one only when both have the same "must" key.
- Column names have one key, used for hazards and grants alike. The
  exception is a bare column name beside a relation whose columns the
  analyzer does not know (derived table, CTE, table-valued function):
  `USING` may have merged that relation's column into the name, so it
  grants only when it and its table are both written in the catalog's
  exact spelling.

On SQLite both relation keys are the ASCII fold, so a case variant
behaves like the declared spelling, apart from that exception. On MySQL a variant spelling
(`FROM Users` for `users`) grants nothing by itself: it names the table
only under some `lower_case_table_names` settings. On PostgreSQL every key is
the name the facade reports. `overrides` and `-- @nullable` match the
result column's name exactly.

Views are safe on PostgreSQL and MySQL, but need an explicit
kill-switch on SQLite. PostgreSQL and MySQL report the *view's own*
identity (whose catalog rows carry the engine's per-view nullability),
so a view column is attributed to the view, never to a base table.
MySQL's engine-computed view-column nullability is the one place the
analysis trusts a value the engine derived rather than declared; the
adversarial suite pins that trust with view bodies containing WITH
ROLLUP, UNION, and an empty-input aggregate (all correctly reported
nullable by information_schema).

SQLite is different: `sqlite3_column_origin_name` resolves a view's
result column THROUGH to the base table it ultimately reads, and the
view body — including any null-extending LEFT JOIN inside it — is
invisible to the catalog. A single-instance view query is still safe
(the base table is not itself in FROM, so it fails the presence
check), but a query that references a view AND independently names one
of the view's base tables in FROM is NOT: the direct, clean base
instance makes `present[baseOID]` count-1/unpoisoned, and the view
column — attributed to that same `baseOID` — then narrows even though
the view's body can null it. This defeats the presence check because
attribution collapses the view path and the direct path onto one OID.
Because the view body is unavailable to reason about, SQLite therefore
treats **any view referenced anywhere in the statement** (FROM lists,
joins, derived tables, CTE bodies, set-operation branches, expression
subqueries — every position `Tree.DeepTables` walks) as a wholesale
narrowing kill-switch, alongside statement-level set operations,
grouping sets, and database-qualified names. `cache.Table.IsView`
carries the table-vs-view distinction; only the SQLite catalog builder
sets it (PostgreSQL and MySQL leave it false, keeping their catalogs
byte-identical via `omitempty`). The adversarial suite pins the
dual-instance hazard in three shapes — a direct join, the view behind
a flattening derived table, and the view on a LEFT JOIN's
null-extended side — each a proven NULL-into-value counterexample
before this switch.

The index-based expression whitelist (rule 3) is likewise gated on
exact alignment: any star target item, or a length mismatch between
target items and described columns, disables it — a `count(*)` target
must never vouch for a differently-indexed column.

Totality is a fact about the rows of ONE core, before
super-aggregation, so two statement-level constructs also switch the
expression rules off:

- **Set operations**: every expression column is nullable, because
  another branch can supply NULL in the same position. SQLite's target
  items are the first branch's; PostgreSQL's facade reports none for a
  set operation, so no expression rule applies there to begin with.
- **Grouping sets**: every expression column except `count` is
  nullable. A grouping expression (`GROUP BY ROLLUP(coalesce(x, 0))`)
  is NULL in super-aggregate rows even though the expression itself is
  total; `count` is an aggregate and cannot be a grouping expression.

The whitelist keys on `TargetItem.FuncName`, which each facade spells
the way its ENGINE matches builtin names (owner decision 2026-11-17
"engine keys", applied to function names 2026-11-19): PostgreSQL exact
as the parser reports it (it downcases unquoted ASCII only), MySQL and
SQLite ASCII-lowered (MySQL 8.4: `İFNULL(NULL, 1)` is "FUNCTION
d.İFNULL does not exist"). A Go fold made the user functions `"COUNT"`
and `mİn` impersonate count/min on PostgreSQL — NULL results narrowed,
pinned in `nullability_soundness_devdb_test.go`
(`quoted_uppercase_function_is_not_count`, `non_ascii_function_is_not_min`).

A builtin name proves something only while no user-defined function
carries it. PostgreSQL resolves an unqualified call through the
search path to the best argument match, so a user function
`count(bigint)` beats `pg_catalog.count("any")`, and `max(varchar)`
beats `max(text)`; both can return NULL. The PostgreSQL snapshot
therefore records which of the names the analyzer grants under
(`dialect.NullabilityBuiltins`: the total functions and the strict
aggregates) a function that initdb did not create (`pg_proc.oid` from
16384 on) carries, whatever its schema (`pg_catalog` included: a
superuser can create one there), kind or arguments
(`Catalog.ShadowedBuiltins`, design 04 §3). A target item whose
`FuncName` is recorded is nullable under every rule that keys on the
name, the `pg_catalog`-qualified call included. The snapshot cannot
know the session's search path, so the schema of the user function is
not considered. `TestNullabilityBuiltinOverload` executes both
overloads on PostgreSQL.

A call with one argument can also be no call at all: PostgreSQL reads
`f(x)` as the field `x.f` when no function `f` takes `x` and `x` is
a row with a field `f`. `now(s)` over `(SELECT NULL::timestamptz AS
now) AS s` returns the column, and `max(b.p)` over a column of a
composite type with a field `max` returns that field (no builtin
`max`, `min`, `sum` or `avg` takes a row on PostgreSQL 16). The
facade marks the form (`TargetItem.FieldCall`: an unqualified name, one
argument, nothing else), and for such an item a name grants only when
the argument is a catalog column of a built-in type
(`instanceResolver.scalarColumn`; the catalog does not say whether a
user-defined type is a row, so an enum or domain column loses the
strict-aggregate verdict too). `count` is exempt: `count("any")` takes
every argument, so the function is found before the field is tried.
`TestNullabilityFieldCall` executes these on PostgreSQL.

MySQL and SQLite record nothing. On MySQL the spelling of a call says
whether it can invoke a stored function of a builtin's name. It can when the
name has a schema, when it is quoted (`` `now`() ``), and, for `count` and
`now`, when anything stands between the name and the parenthesis
(`count (x)`); `coalesce (x, 1)` is always the builtin. Such a call has no
`FuncName` and is not total (`builtinCall`,
`TestMySQLStoredFunctionNeverShadowsBuiltin`). The analysis assumes the default
`sql_mode`, like the rest of sqletch (design 06 §2.1). SQLite has no SQL
statement that defines a function.

## 2c. Aggregates without GROUP BY

A SELECT that aggregates without GROUP BY returns one row even when no input
row matches. A column outside the aggregates is NULL in that row, whatever its
declaration or a WHERE filter says:
`SELECT count(*), x.id FROM ta AS x WHERE x.id > 99` returns `(0, NULL)`.

| Engine | A column beside such an aggregate |
|---|---|
| SQLite | accepted |
| MySQL | accepted without `ONLY_FULL_GROUP_BY`; with it, only a column that the WHERE clause fixes (`x.id = 5`) or that depends on one |
| PostgreSQL | rejected (42803), so `Tree.Aggregates` returns nothing |

At the statement, narrowing is off for every column with a source. In a
derived table or CTE, the body is hazardous (§2b), unless its select list has
no column of its own FROM clause: `(SELECT count(*) AS n FROM ta)` leaves
another instance of `ta` alone. `count` and other total expressions (§3) stay
non-null. Any GROUP BY, also by a constant, gives no row without input, so it
lifts the rule. DISTINCT, LIMIT and a HAVING without an aggregate do not
trigger it.

**Where the aggregate stands.** `Tree.Aggregates` returns the calls in the
select list, HAVING, ORDER BY and window definitions, at any depth of an
expression. A window function is not an aggregate, but its arguments and
window may contain one (`sum(count(*)) OVER ()`).

**Whose aggregate it is.** An aggregate in a subquery belongs to the innermost
query whose columns its arguments read. `(SELECT count(x.n) FROM tb AS y)`
over an outer `ta AS x` therefore makes the outer query aggregate, while
`(SELECT max(n) FROM tb)` does not. The facade reports the columns read and
the queries between the statement and the call; the analyzer
(`internal/nullability/aggregate.go`) looks the columns up there. An
aggregate without a column belongs to the subquery it stands in, with the
exception below. Assigning one to a subquery is a grant (§2b, names): the
subquery must certainly have the column. A bare column that only a star lists
does not count, nor does one of a relation whose columns are unknown or whose
name may denote a later CTE. A qualified column (`d.n`, `j.value`) needs no
known column list if the subquery certainly has a relation of that name and
the outer FROM clause cannot have one; this does not hold in a LATERAL body,
nor where an outer relation has a name that `Tree.Relations` does not report
(SQLite: an alias on a parenthesized join, a table function without an alias).
Columns of a subquery inside the argument decide nothing.

**Stray aggregates (MySQL).** WHERE, ON and VALUES cannot aggregate. MySQL
moves an aggregate that stands there and reads no column to a query further
out that can: `SELECT x.id, (SELECT 1 FROM tb WHERE count(*) >= 0 LIMIT 1) FROM
ta AS x` aggregates over `ta`. For one in a CTE body, that query depends on
where the CTE is read. `StrayAggregator.HasStrayAggregate` reports such a call
anywhere in the statement, and narrowing is then off for the whole statement.
SQLite and PostgreSQL reject these calls.

**Which calls are aggregates.** On SQLite, a list that a test compares with the
bundled engine; `min` and `max` only with one argument. On MySQL, the calls
that TiDB parses as aggregates, and `ST_COLLECT`. A loadable aggregate function
(`CREATE AGGREGATE FUNCTION`) is not recognized: the statement does not tell it
from a stored function, and treating every such call as an aggregate would make
ordinary queries nullable. A column selected beside one, without GROUP BY,
needs `-- @nullable`.

**`@choose`.** See §2d.

## 2d. `@choose` blocks that combine

The renderings combine cases other than the first from at most two blocks (the
interactions, 02 §1). Such cases from three blocks meet in a shape that is no
rendering, and a verdict on a select item must hold there, too. What makes an
item NULL is its own expression, the rows it is computed from, and how they are
grouped:

- The expression comes from one case, and that case has a rendering.
- The rows come from FROM and WHERE, where `@choose` has no slot: they are the
  same in every rendering, and guarded fragments never narrow. The same holds
  for set operations, derived tables and CTEs.
- The grouping comes from other blocks. `AnalyzeAll` therefore judges it over
  all renderings (`grouping`):
  - Any rendering with grouping sets makes every column and expression except
    `count` nullable (§2a). With `count(*)` or `t.id` in one block and
    `GROUP BY t.id` or `GROUP BY ROLLUP (t.id)` in another, only the shape that
    combines the second cases returns NULL. An interaction has that shape, but
    the verdict does not depend on it.
  - An aggregate in any rendering and a missing GROUP BY in any other apply §2c
    together, since the column, the aggregate and the GROUP BY clause can come
    from three blocks; a stray aggregate in any rendering applies it alone. An
    aggregate can also stand in an ORDER BY case, an `@order-by` key or
    `@default`, or a HAVING predicate.
  - The strict aggregates of §3a need a GROUP BY in every rendering.

A view or a database-qualified name that only a case mentions affects the
renderings with that case: FROM decides what a column of another block reads.
Blocks driven by one parameter are judged like independent ones, although not
all of their combinations are reachable; that only costs an Option.

## 3. Column decision

Per result column, in order:

1. Author override wins: a config `overrides` entry (`nullable:
   true/false` per query.column) or a `-- @nullable column: true|false`
   directive (design 25). A column may be overridden in only one of
   the two (SQLETCH319); the forced verdict's reason names its source.
2. `Desc.Columns[i].SourceRel` set (direct column reference — pgx
   gives TableOID/AttrNumber): look up `Catalog` column.
   - column `NotNull` **and** its relation is present and trusted
     (§2a) **and** not nullable-side (§2) → non-nullable.
   - else nullable.
3. Expression columns (no source ref): **nullable**, except a small
   total-function whitelist evaluated on the maximal tree's target
   expression:
   - `count(*)`/`count(x)` → non-nullable
   - `coalesce(...)` with any argument that is a non-nullable column
     (rule 2) or a non-NULL literal → non-nullable
   - `now()`, `current_*` → non-nullable
   - boolean `EXISTS(...)` → non-nullable
   The whitelist lives in one table (`whitelist.go`) with the explicit
   note that additions require a per-shape-soundness argument, not
   just "PostgreSQL docs say it's not null on some path".
4. **No WHERE-based narrowing, ever** — not even from skeleton
   predicates in v0.1. (Skeleton-predicate narrowing like
   `WHERE x IS NOT NULL` is per-shape sound and may be added later;
   it is omitted from v0.1 to keep the first release conservative.
   Guarded-predicate narrowing is *never* sound — review
   counterexample F1(a) — and the code structure must not make it an
   easy "optimization" to slip in: the analyzer receives only the
   skeleton tree view, not fragment bodies.)

## 3a. Sound precision extensions (2026-08)

Three narrowings beyond §3, each with its per-shape argument and its
escape hatches pinned by the adversarial suite:

1. **Total expressions** (`TargetItem.Total`, per-dialect classifier):
   non-NULL literals, `EXISTS`, `IS [NOT] NULL` / boolean tests,
   non-null value functions (`current_schema` excluded — NULL under an
   empty search_path), casts (below), and `coalesce` with at
   least one total argument. Data-INDEPENDENT forms only: a column
   argument never makes an expression total, so `coalesce(a, b)` over
   two nullable columns stays nullable (the §3 doc's
   "coalesce with a non-nullable column argument" variant remains
   deliberately unimplemented — it would need the instance resolution
   below plus argument-position analysis for marginal gain).
   Casts differ per dialect. SQLite: a cast of a total expression is
   total. MySQL: no cast is (its CAST yields NULL on conversion
   failure). PostgreSQL (`postgres.totalCast`): a cast function can
   return NULL for a non-null argument. `'null'::jsonb::int` does on
   PostgreSQL 18, the built-in `'infinity'::timestamp::time` does, and
   so can a `CREATE CAST … WITH FUNCTION`, which a user can define for
   every pair of types pg_cast holds no row for: two built-in types
   included, and the pairs the engine otherwise converts through the
   types' I/O functions (`1::text`, `'5'::text::int`) or refuses
   (`1::date`). What a one-part type name denotes is also the
   session's decision: a type of `pg_temp`, or of a schema that
   `search_path` puts before `pg_catalog`, takes the name `text`,
   `date` or `int8`.

   A cast is therefore total only when its target is one of the scalar
   types in `castScalarTypes` (`json`, `jsonb`, arrays and user types
   are not among them), written as the two-part name
   `pg_catalog.<name>` (`postgres.castScalarType`). The parser writes
   that form for the SQL spellings — `bigint`, `int`, `smallint`,
   `boolean`, `real`, `double precision`, `numeric`, `char`,
   `varchar`, `bit`, `timestamp`, `time` (with or without time zone),
   `interval` — and an author writes it for the others
   (`x::pg_catalog.text`, `pg_catalog.date`, `pg_catalog.bytea`). A
   one-part name (`text`, `date`, `int8`, `timestamptz`, `uuid`, a
   quoted `"bigint"`) is not a known type, as a target or as the source
   of a further cast. Given such a target, one of two cases must hold.
   - The cast is written directly on a string literal (`'5'::int`,
     `interval '1 day'`, `'abc'::varchar(2)`): the type's input
     function reads the literal and returns a value for every string it
     accepts, and a type modifier adds the type's own length coercion,
     a pair of `builtinCasts`. A user type gives no such guarantee
     (its length coercion is a user-defined cast, and a domain applies
     the one of its base type), so `'a'::mood` is not total.
   - Its argument is total with a type the syntax alone fixes to one
     of `castScalarTypes` (`postgres.knownType`), and the two types are
     the same or a pair of `builtinCasts`. An argument of a known type
     is: a typed constant (`1`, `1.5`, `TRUE`, `B'1'`);
     `IS [NOT] NULL`, a boolean test, `EXISTS`, and `AND`/`OR`/`NOT`
     over these; or a cast that is total by this rule, so a chain is
     judged link by link (`'2026-01-01'::timestamp::pg_catalog.date`
     and `(x IS NULL)::int::bigint` are total; `'5'::varchar::int`,
     `'2026-01-01'::date::timestamp`, `'null'::jsonb::int` and
     `'infinity'::timestamp::time` are not).

   `builtinCasts` holds the pairs of `castScalarTypes` for which
   PostgreSQL 16's pg_cast has a built-in row and whose cast returned a
   value for every sample argument. A pair with a built-in row cannot
   get a user-defined cast: `CREATE CAST` refuses a pair that has a
   row, and `DROP CAST` refuses a built-in row. A cast of a type to
   itself is total too: a type that takes a modifier (`numeric(5, 2)`)
   has its length coercion in the table, and for every other type the
   engine applies nothing, a user-defined cast of the type to itself
   included. `TestBuiltinCastTableMatchesServer` derives the table
   from a server and asks the engine for each of these facts, and that
   a string literal typed as each of the types never gives NULL;
   `TestCastTotality_Postgres18` checks that PostgreSQL 18 still holds
   every pair.

   A column, an operator expression (operators can be user-defined),
   `coalesce`, a value function or any function call under a cast is
   not total (`count(*)::int` included: `count` and `now` are never
   NULL only while no user function takes the name, which the facade
   cannot see), and neither is a cast from or to a user type. The same
   rule decides each `coalesce` argument.
   `TestCastTotality_Postgres18` judges it on a PostgreSQL 18 server,
   `TestCastTotality_UserCasts` against user-defined casts, and
   `TestCastTotality_ShadowedTypeNames` against user types that take a
   built-in type's name or coerce a string literal to NULL.
2. **Strict aggregates under GROUP BY**: `sum`/`min`/`max`/`avg` over
   a single bare-column argument are non-null when (a) the statement
   has a GROUP BY in every shape (every output row's group is non-empty) with no
   grouping sets (the `()` set aggregates a possibly-empty input),
   (b) there is no FILTER clause (empties a group's aggregated input)
   and no OVER clause, and (c) the argument resolves — alias-first,
   unique-candidate for bare names — to a non-null-extended skeleton
   relation's NOT NULL column. Resolution is name-based over the parse
   tree, so it needs `trustSrc` (a CTE shadowing a table name would
   otherwise resolve to the wrong catalog entry).
   **On SQLite only `min` and `max` are strict** (`dialect.NullSums`): the
   sum of `+Inf` and `-Inf` is NaN, which SQLite returns as NULL from `sum`
   and `avg`. The column's declared type does not rule it out: an INTEGER
   column can store an infinity as REAL, and the text `9e999` converts to
   one. Whether a given column can store one is not judged; the sums of every
   column are nullable.
3. **Skeleton `IS NOT NULL` narrowing** (the §3.4 deferral, now
   implemented): a depth-0 statement-level WHERE conjunct of the
   exact form `col IS NOT NULL` narrows the filtered column past
   null-extension AND catalog nullability — WHERE runs after joins.
   Guard rails: the conjunct must be SKELETON text (covered by no
   rendering fragment: `@if-present`/`@when`/`@choose`/filter-tree
   and woven-policy emissions are all fragments — F1a stays
   nullable); `trustSrc` must hold; and the filtered table must have
   exactly ONE skeleton instance, because the described column's
   (SrcRel, SrcAtt) cannot tell `u1.org_id` from `u2.org_id` in a
   self join. **A bare name that a join merges** (`USING`, `NATURAL`;
   `Tree.MergedColumns`) reads the preserved side of the join, or either
   side of a `FULL JOIN`. In
   `FROM (…) AS d LEFT JOIN orgs AS o USING (id) WHERE id IS NOT NULL`
   the filter tests `d.id`, so `o.id` can still be NULL. Such a filter
   therefore narrows nothing when the one catalog relation that has the
   column is null-extended. When that relation is not null-extended, its
   column is the merged value or equals it (inner join), and the filter
   narrows it. Under a `NATURAL` join every bare name counts as merged.
   A qualified name reads the relation it names, except in these cases,
   where the filter narrows nothing: the alias of a join group hides the
   relation (`RelRef.JoinAliasHidden`), so on PostgreSQL its name can be
   another item or the alias of a `USING` clause; on SQLite, which accepts
   several FROM items of one name, the qualifier names a join group, a
   relation hidden by one or an unaliased table function
   (`dialect.UnsettledQualifiers`), or it names several items and the
   column is merged: it is then the first item's, so the filter narrows
   only the first item, and only if that is not null-extended. The same
   cases apply to the arguments of strict aggregates: in
   `orgs AS o LEFT JOIN (…) AS g USING (id) JOIN members AS g USING (id)`,
   `max(g.id)` reads the null-extended derived table. **A column alias
   list** (PostgreSQL `orgs AS o(x, y)`; `RelRef.ColumnAliases`) renames the
   table's columns in order, and those beyond it keep their names. Dropped
   and system columns take no position, and the catalog omits them, too. In
   `FROM members AS m(org_id, email, x)`, `m.org_id` is the column `id` of
   the catalog and `m.x` is its `org_id`. A name therefore resolves to a
   catalog column only if that column keeps the name, qualified or not, in
   filters and in the arguments of strict aggregates; a new name never
   narrows anything. A list on a join group (`(a JOIN b) AS j(x, y)`;
   `RelRef.JoinColumnsRenamed`) counts as renaming every column of the
   tables in the group. A column with a source reported by the server keeps
   its verdict whatever its name. MySQL and SQLite accept such lists on no
   table or join group. Lists on derived tables, CTEs and table functions
   need no rule here: no column of theirs is resolved by name.
   **UPDATE … RETURNING is EXEMPT wholesale**: the "WHERE
   runs after the joins" premise fails there — the WHERE tests the OLD
   row while RETURNING yields the NEW one, so
   `UPDATE t SET c=NULL WHERE c IS NOT NULL RETURNING c` narrows `c`
   yet returns NULL. Only the target relation's columns can be mutated
   by RETURNING (a FROM-joined relation stays read-only and would be
   soundly narrowable), but the shared analyzer has no cheap handle on
   which relation is the target, so it skips the filtered narrowing for
   the entire statement when `Tree.Kind() == StmtUpdate`. SQLite shares
   this analyzer path and the exemption.

`@choose` in ORDER BY (v0.1's only choose slot) cannot affect result
columns; the per-case nullable-most union becomes real work only with
the v0.2 projection slot (08).

## 3b. `old` and `new` in RETURNING (PostgreSQL 18)

PostgreSQL 18 reads the row before the change as `old` and the row after
it as `new` in a RETURNING list, and reports such a column with the target
table as its source, like a plain `RETURNING col`. The row that the
statement does not have is all NULL, whatever the catalog declares:

| Statement | `old` | `new` |
|---|---|---|
| INSERT, also with `ON CONFLICT … DO UPDATE` | NULL for every inserted row | present |
| UPDATE | present | present |
| DELETE | present | NULL |

The facade reports, per RETURNING item, whether it reads `old` or `new`
anywhere in its expression (`dialect.ReturningRows`), quoted or not: as a
qualifier (`old.c`, `old.*`) or as a name that stands alone, which can be
the whole row. A whole row hands its columns on in many forms (`(old).c`,
`c(old)`, `(old::t).c`, `row_to_json(old)`), and the server reports some
of them with the table's column as their source, so the facade exempts no
form of expression. It has no catalog: a column of the target table that
is named `old` or `new` and is returned without a qualifier is reported
too, which costs an `Option`. PostgreSQL gives the two names their meaning
only when no relation of the statement has that name, so a target or a
USING/FROM relation named `old` or `new` is that relation and is not
reported; a relation inside an aliased join group is not visible under its
name and does not count.

The analyzer (`absentRows`) decides before rule 2 of §3:

- An item that reads the absent row of its statement kind is nullable. The
  items match the described columns by position.
- When the list has a star, or its length differs from the described
  columns, the positions are unknown: one such item switches source-based
  narrowing off for the whole statement.
- A statement kind other than INSERT, UPDATE and DELETE is not known to
  have either row.

A plain column, and `old`/`new` in an UPDATE, keep the verdict of §3. A
data-modifying CTE needs no rule here: its target table is poisoned (§2b).
`RETURNING WITH (OLD AS o, NEW AS n)`, which renames the two rows, is
rejected by the bundled parser. The server's side is
`TestPostgres18ReturningOldNew` (`internal/e2e`), which starts a
PostgreSQL 18 server of its own.

## 4. Output usage

P6 maps `nullable=false` → value field + direct `Scan`; `nullable=true`
→ `optional.Option[T]` field (go-optional adoption, design 17; the
scan still targets a `*T` temporary — pgx handles NULL→nil — and
converts with `optional.FromNillable`).
Verdicts are NOT recorded in oracle cache entries (amended 2026-08:
the original plan to store `columns[].nullable` was never wired up —
the field sat vestigially false — and storing it would couple
byte-pinned oracle facts to the analyzer's version and the overrides
config). The analysis is recomputed from catalog + parse tree on
every run; `explain` gets its verdicts (with reasons, §2a) from that
recomputation.

## 5. Testing & acceptance criteria

- Unit fixtures reproducing the review counterexamples as *must-stay-
  nullable* cases: guarded `IS NOT NULL` conjunct (F1a), guarded INNER
  join over a nullable FK (F1b) — both must yield nullable.
- Skeleton LEFT JOIN → right-side columns nullable even when
  catalog-NOT NULL; skeleton INNER join keeps NOT NULL.
- Whitelist cases: `count(*)`, `coalesce(col, 0)`,
  `coalesce(nullable_col)` (stays nullable).
- Property test extension (in the `-tags devdb` suite): for each corpus
  template, execute representative shapes against seeded data
  engineered to produce NULLs wherever possible; scanning into the
  generated structs must never fail with a NULL-into-value error.
- Deterministic adversarial soundness suite
  (`internal/e2e/nullability_soundness_devdb_test.go`, one per
  dialect): each case pairs a template with fixed seed data that
  forces NULL into a suspect column; a NULL observed in a
  claimed-non-nullable column fails the test. The §2a
  counterexamples live here as permanent regressions; extend this
  suite first when touching the analyzer.
- Acceptance: Use Case 1 row struct fields match the spec sketch
  (all non-pointer — `users` columns NOT NULL in the example schema);
  a doctored schema with nullable `status` flips exactly that field to
  `*string`.
