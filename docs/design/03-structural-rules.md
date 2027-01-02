# sqletch Design — 03: Structural Rules R2–R9 (Phase P3)

Deliverable: `internal/rules` complete — guard/scope analysis and all
remaining rule checks, split into a catalog-free pass (runs before the
oracle) and a catalog-dependent pass (runs after, using the catalog
snapshot from 04). R1 is specified in 02.

Prerequisites: P1, P2. Catalog-dependent pass additionally consumes
`cache.Catalog` (04) — pipeline interleave is described in 00.

## 1. Entry points

```go
// internal/rules
func CheckLexical(profile dialect.LexerProfile,
    q *template.QueryTemplate) []diagnostics.Diagnostic
    // R6, R7, R9. R5 is the scanner's (01 §5).

func CheckResolved(profile dialect.LexerProfile,
    q *template.QueryTemplate, maxR ast.Rendering, maxTree dialect.Tree,
    cat *cache.Catalog) []diagnostics.Diagnostic
    // R2 (star expansion), R3 (resolution-based scope),
    // planner-sensitive combination checks.
```

Both return *all* findings (no fail-fast) so users fix batches.

## 2. Guard model

Each fragment carries its guard set, a `[]template.GuardAtom` (from
P1); `supersetAtoms(super, sub)` compares two. `@choose` cases,
`@order-by` keys and `@filter-tree` predicates have the empty
set by definition — represented as `nil`, and
`supersetAtoms(nil, nonEmpty) == false` makes the "cases may not reference
optional joins" rule fall out of the same code path as R3 proper.

## 3. R9 — parameter discipline (catalog-free)

Input: `q.Params` occurrence data from P1. Algorithm per param `p`:

1. Partition occurrences: unguarded (skeleton / case bodies) vs
   guarded (with each occurrence's guard set).
2. `p` **optional** ⟺ occurrences ≥1 and every occurrence's guard set
   contains atom `p`. Set `Optional=true`: the params field is a
   `sqletch.Omittable`.
3. If `p` binds under its own guard **and** outside it →
   `SQLETCH110` (vacuous guard; at the first bind outside). A `p` that is
   both an `@if-present` guard and compared in a `@when` is `SQLETCH110`
   too: the first makes it optional, the second required.
4. If `p` is a guard atom but binds in **no** fragment guarded by it →
   `SQLETCH111` (its Go type is uninferable; pure control parameters
   are `@when`'s role).
5. Occurrences only inside fragments guarded by *other* atoms, or only
   inside `@choose` cases → required.
6. `@choose`, `@order-by` and `@filter-tree` params are control params;
   they must **not** also appear as `:name` bind refs or as a guard
   (`SQLETCH112` — the value is not a SQL value). A `@choose` param is
   required unless `@default` exists.
7. A parameter whose occurrences are all inside `@predicate` bodies is
   an argument of the predicate's constructor, not a params-struct
   field: a guard atom on it (`@when` or `@if-present`) is `SQLETCH112`
   at the guard, and so is a further bind outside the predicates.
8. A parameter of an `@in` that also binds as a plain value is
   `SQLETCH120`.

Ordering note: R9 is purely lexical (occurrence × guard bookkeeping),
which is why it runs pre-oracle; type agreement across renderings is
the oracle's job (04).

## 4. R6 — anchored clauses (catalog-free)

`checkAnchors` reads the last skeleton token in front of each optional
item, comments skipped:

- WHERE and HAVING: an optional conjunct directly behind the clause
  keyword is `SQLETCH113` with the `WHERE TRUE` / `HAVING TRUE` hint
  (`fmt` inserts it). Any unconditional conjunct in front of it is an
  anchor.
- SET and the INSERT lists: an optional item directly behind `SET` or
  the opening parenthesis is `SQLETCH118`.
- ORDER BY / GROUP BY via `@choose` without `@default`: nothing to check
  (param required ⇒ clause always present). With empty `@default`: the
  clause-omitted rendering was already parse-verified in P2.

## 5. R7 — paired guards (catalog-free)

`checkInsertPairing` compares the guarded items of the INSERT column
list with those of each `VALUES` row: same number, same guard sets, same
order (`SQLETCH119`). Optional columns without a `VALUES` clause are
`SQLETCH119` too. The scanner has already refused an unconditional item
behind an optional one, so equal sequences stand at equal positions in
every shape.

## 6. R3 — resolution-based guarded scope (catalog-dependent)

The maximal rendering holds the first case of each `@choose` and the keys
of each `@order-by`. The other cases and the `@default` bodies are in one
other rendering each, so `cli.resolvedChecks` runs R3 and R2's star check
on those too (`appendOtherBodies`) and drops what it has reported already.

The heart of this phase. Needs a *reference resolver* over a rendering's
tree:

```go
type resolver struct {
    rels []*relInfo // from Tree.Relations(): alias, table, guard set
                    // (join fragments know their guard set; skeleton
                    // relations have the empty one), nullable side
    cat  *cache.Catalog
    // … name indexes over rels
}
```

Resolution algorithm (mirrors PostgreSQL's, restricted to what
templates can contain):

- Qualified `a.col`: match alias, else table name — but **resolved
  innermost-first**. If `a` is introduced by a subquery scope enclosing
  the reference (`ColRef.ScopeAliases` — the union of the effective FROM
  names of every enclosing subquery, top-level FROM excluded), the
  reference binds to that nearer relation, not to a same-named top-level
  one, so R3 does not re-derive the top-level guard for it. A
  *correlated* qualified reference — one whose qualifier is a top-level
  relation absent from every enclosing subquery FROM — is not shadowed
  and is checked normally, which is what keeps a correlated reference to
  a guarded outer join an error. Facades under-collect the scope set
  (set-operation branch FROMs are omitted, and a SubLink test expression
  keeps the enclosing scope): a missing name only leaves the sound check
  in place, whereas an extra name would wrongly suppress one. Unknown
  qualifier: the maximal parse already failed, so this is an internal
  error here.
- Unqualified `col`: candidate = every rel whose catalog column set
  contains `col`. 0 candidates → internal error (parse caught it);
  ≥2 → already a PostgreSQL ambiguity error at parse/describe time —
  but note pg_query alone doesn't do semantic analysis, so **the
  resolver must report ambiguity itself** (`SQLETCH114`) rather than
  assume the DB flagged it: `check` may run offline from cache where
  Describe never re-runs.

R3 check: for every `ColRef` resolving to a relation introduced by a
guarded join fragment `J`, the enclosing fragment's guard set must be
a superset of `J`'s. Enclosing fragment = the fragment whose rendered
range contains the ColRef's location (source-map lookup); skeleton and
`@choose` case bodies have empty guard sets ⇒ violation. Diagnostic
`SQLETCH115` (the spec's flagship error message — resolved column,
join span, guard hint).

### References to a relation that are not column references

A statement can read an optional join's relation without naming one of
its columns. Each of these prepares while the join is present and fails
without it, so the maximal rendering cannot reveal it; the facades
report them in `ColumnRefs` and the same R3 check judges them.

| Form | Engines | Reported as | Resolved to |
|---|---|---|---|
| Row of a relation: `WHERE ou IS NOT NULL`, `count(ou)`, `to_jsonb(ou)`, `(ou).user_id`, `(ou).*`, `user_id(ou)` | PostgreSQL | an unqualified `ColRef` | the relation of that name, when no column has the name |
| `ou.*` in an expression or in a subquery: `row_to_json(ou.*)`, `EXISTS (SELECT ou.* …)` | PostgreSQL | a `ColRef` with `Star` | the relation of that name, innermost-first like a qualifier |
| Locking clause table list: `FOR UPDATE OF ou` | PostgreSQL, MySQL | a `ColRef` with `Relation` | the relation of that name in the statement's own FROM |
| Table list of a multi-table DELETE: `DELETE ou, u FROM …` | MySQL | a `ColRef` with `Relation` | the same |

A name that states a schema (`public.orgs.id`, `DELETE db1.orgs`,
`db1.orgs.*`) is not judged against a relation that states another one,
in R2 and R3 alike. When only one side states a schema, the relation
stays a candidate.

A top-level `ou.*` select item stays R2's finding and is not reported a
second time. A locking clause inside a subquery names only that
subquery's relations and is not reported.

**Row of a relation.** PostgreSQL reads an unqualified name as a column
first, and as an output column before it reads a row in one place only:
a GROUP BY or ORDER BY item that is the name and nothing else (see
"Output aliases" below). `dialect.RowReferences` (PostgreSQL profile only) says that the
engine has the row reading at all; system column names are excluded,
because every table has them as columns. MySQL and SQLite read such a
name only as a column, so the maximal rendering already fails there.
The resolver takes the row reading only when nothing else can define
the name:

- no relation's catalog columns contain it (otherwise it is the column
  reference above);
- it is no output alias read at a position where the engine reads an
  output column;
- every relation whose column names the catalog does not give — a
  derived table, a CTE, a table function, a table missing from the
  catalog, a relation with a column alias list — either cannot define
  the name or is itself an optional join whose guard does not cover the
  reference. A relation of that kind that can define the name and is in
  every shape of the reference may be what the name reads, and then the
  reference is not reported.

A relation cannot define the name in two cases:

- it is a derived table or a CTE whose select list (or column list)
  states every output name (each item has an alias or is a bare column;
  no star, no set operation, no VALUES, no column alias list on the
  relation) and the name is not among them;
- it is a table function and the reference stands in its own arguments
  (`RelRef.ArgRefs`: `JOIN LATERAL jsonb_each(to_jsonb(ou)) AS e`),
  where the function's output columns are not visible.

Known limit: the row reading stays unreported when a table function, a
table missing from the catalog, a relation with a column alias list, or a
CTE or derived table whose output names are not all stated is in every
shape of the reference. The shape without the join then fails to
prepare, and only `check --exhaustive` reports it.

**Names in no catalog relation.** An optional join can be on a CTE or on a
table that the catalog does not hold. An unqualified name that no catalog
relation has is judged in this order (`unlistedCandidates`):

1. A relation that can define the name and is in every shape of the
   reference keeps it unreported.
2. An uncovered optional relation that states the name (`WITH q AS (SELECT
   1 AS score) …`) is what it reads: SQLETCH115.
3. The row reading above.
4. An uncovered optional relation whose names are not known is what it
   reads, because the engine accepted the statement and nothing else can
   have the name: SQLETCH115. An output column that the engine can read
   there, `old`/`new` in a PostgreSQL RETURNING list (`ColRef.Returning`), an implicit column (`ctid`, `_rowid`, `rowid`) and, on SQLite, a
   table in every shape (it can have a generated column, which the catalog
   does not list) rule this out.

SQLite does not report the alias of parentheses (`JOIN (orgs) AS j`), so a
qualifier that names no relation is taken for the one of an optional join
written so, unless parentheses in every shape have an alias too.

**Star in a subquery.** `ou.*` inside a subquery reads the nearest
relation of that name, so a subquery scope that has the name takes it.
A schema-qualified star (`public.orgs.*`) binds only to a table without
an alias and passes by an alias of that spelling (`FROM audits AS
orgs`). The scope takes it only when a FROM item visible at the star
reads a table of that name without an alias (`ColRef.Scope`; an
unqualified name that is also a CTE's does not count). That item has to
state the star's schema when the statement's own relation states it
(`JOIN other.orgs … EXISTS (SELECT other.orgs.* FROM orgs)`), because
`search_path` can give the unqualified name another schema. Otherwise the
star is judged against the statement's own relation.

**USING and NATURAL.** A `USING (k)` or `NATURAL` join compares columns
that no column reference names. Its left column comes from whatever
relation in front of the join has one. When that is an optional join's
relation, the shape without it compares another relation's column
(SQLite takes the first relation that has the name), fails, or, for a
`NATURAL` join left without common columns, is a cross join. The facades
report these joins with the relations on their two sides
(`Tree.MergingJoins`), and `checkMergingJoins` reports SQLETCH115 when

- the first relation on the left that can have the column is an optional
  one whose guard does not cover the join. Relations are judged in text
  order; the first one that has the column and is in every shape of the
  join settles it. A `NATURAL` join is judged for each column of its
  right side;
- on SQLite, such an optional table stands in front of the relation that
  settles it, or of one whose columns are not known, and the catalog does
  not list the column there. It can have
  the column: the catalog holds no generated columns, and the engine
  compares the first relation that has the name. A view, CTE or derived
  table has no generated column;
- the columns of a `NATURAL` join's right side are not known, and an
  uncovered optional join is on its left;
- the catalog lists a `USING` column in no relation on the left (a
  SQLite generated column), and the table of an uncovered optional join
  is among them. A view, CTE or derived table whose column names are
  known cannot be the one that has it.

An unqualified table name can mean a table of any schema. When only some
of the tables with that name have the column, it is not known whether the
relation has it: a relation in every shape then settles nothing, and
stating the schema (`public.docs`) does.

On PostgreSQL the column list of a CTE can name only its first columns
(`dialect.PartialColumnLists`): the select list gives the others.
The columns of a derived table or CTE are its column list, or its select
list when that states every name. They are not known for a star, an
expression without an alias, a table function, a renaming column alias
list or, on SQLite, a repeated name (it renames the second `k` to
`k:1`). Such a relation can have any name, so an uncovered optional join on
it is reported unless another relation settles the column: one in front
of it, or on PostgreSQL and MySQL any one on the left, because they
refuse two candidates as ambiguous. Known limit: a `NATURAL` join over a SQLite
generated column of an optional join is not reported when the catalog
lists the column in no relation in front of the join, all of which have
known columns, or not on its right side. A `USING` or `NATURAL` join is
not reported either when a relation with unknown columns (`SELECT *`) is
in every shape, stands in front of the optional join and can be the one
with the name: a generated column that only the optional table has is
then missed. Refusing it would refuse every such join whose column the
`SELECT *` relation does have.

**Output aliases.** A select-list alias can have the name of the
optional join or of one of its columns. It takes an unqualified name
away from R3 only at a position where the engine reads an output column
before anything of the FROM clause. The facades report those positions
(`Tree.OrderByNameLocs`, `Tree.GroupByNameLocs`): the statement-level
items that are one unqualified name, parentheses apart (and, in a
SQLite ORDER BY, a COLLATE around it). At any other position the name
is judged as a column or a row.

| Position of the bare name | PostgreSQL | MySQL | SQLite | R3 |
|---|---|---|---|---|
| ORDER BY item: `ORDER BY x`, `(x)`, `x DESC` | output column | output column | output column | not judged |
| ORDER BY item with a collation: `ORDER BY x COLLATE nocase` | column or row | treated as an expression | output column | SQLite: not judged; PostgreSQL, MySQL: judged |
| GROUP BY item: `GROUP BY x`, `(x)` | column, then output column, never a row | column or output column | column first | judged as a column; with no such column, not judged |
| Inside an ORDER BY or GROUP BY expression: `ORDER BY x IS NULL`, `x::text`, `lower(x)` | column or row | column first | column first | judged |
| WHERE, HAVING, select list, window definition | column or row | column (HAVING: column or output column) | column first | judged |

`ColRef.Outputs` holds the output names that the engine can read at a
reference, and `OutputFirst` says that it reads them before the FROM
clause: on PostgreSQL an ORDER BY or DISTINCT ON item that is the name
and nothing else, the names that PostgreSQL gives to outputs without an
alias included (`count`). Elsewhere they only keep a name unreported that
an optional join with unknown columns could define. PostgreSQL also reads
an output column inside a grouping set (`ROLLUP (x)`); there a name that
is only the optional join's alias is SQLETCH115.

**References in the FROM clause.** An unqualified name there does not see
every relation: a join's `ON` sees its two sides, a `LATERAL` derived
table or a table function call the items before it (`ColRef.Visible`,
PostgreSQL and MySQL; a SQLite `ON` sees all). Only these count as what
the name can read, so `LATERAL (SELECT x AS x)` does not provide its own
`x`.

**Parenthesized joins.** SQLite reads the relations in `(orgs) AS j`
under the alias. `RelRef.JoinAlias` carries it, and `j.x` is judged
against those relations.

**MySQL locations.** The TiDB parser gives the locked table names no
offsets. `lockedNameLocs` reads them from the token stream (the names
after the last depth-0 `FOR UPDATE OF` / `FOR SHARE OF`), and
`deletedNameLocs` those of a DELETE list; the tree decides which names
are listed. When the two disagree on the count, the
references are reported at the query header. The columns of
`DEFAULT(col)` and `MATCH (a, b)` have no offsets either and are read
from the parentheses behind the function word.

Also here: `FOR UPDATE`/`FOR SHARE` (Tree.HasLockingClause) combined
with any guarded LEFT join → `SQLETCH116` (planner-sensitive
combination, per spec's known-list; checked at the end of
`CheckResolved`).

### Qualified-ref scope resolution (subquery alias shadowing)

Qualified refs (`a.col`) are resolved **innermost-first**. Each facade
records, on every `ColRef`, the effective FROM names of the enclosing
subquery scopes (`dialect.ColRef.ScopeAliases`; top-level FROM
excluded). When a qualifier appears in that set it is bound by a nearer
subquery relation, so R3 does not re-derive the top-level guard for the
reference — this is exactly what SQL does. Example — the inner `o` is
`audits`, and R3 no longer attributes `o.user_id` to the guarded
`orgs o`:

```sql
SELECT u.id,
  (SELECT count(*) FROM audits AS o WHERE o.user_id = u.id) AS n
FROM users AS u
@if-present(org) JOIN orgs AS o ON o.id = u.org_id @endif
WHERE TRUE;
```

A **correlated** qualified ref — one whose qualifier is a top-level
relation absent from every enclosing subquery FROM — is *not* shadowed
and is still checked: dropping it would be a genuine R3 soundness hole,
regression-pinned by `TestCheckResolved_R3_CorrelatedSubqueryRef`
(`... EXISTS (SELECT 1 FROM audits a WHERE a.user_id = ou.user_id)`
where `ou` is the guarded top-level join must fire `SQLETCH115`).
The set holds only the names **visible at the reference**, which are not
all of a subquery's FROM names:

| Position in the subquery | Names it sees |
|---|---|
| select list, WHERE and the other clauses | all of the FROM clause |
| a WITH body, a derived table, `TABLESAMPLE` arguments | none |
| a `LATERAL` derived table, a table function call | the FROM items before it |
| a join's `ON` (PostgreSQL, MySQL) | that join's two sides |
| a join's `ON` (SQLite) | all of the FROM clause |
| the test expression in front of `IN`/`ANY`/`ALL` | the enclosing query's |

The engines look any other name up in the enclosing query, so in
`FROM audits AS o, (SELECT o.id) AS d` the inner `o.id` reads an outer
`o`. Where a facade is not sure it **under-collects**: a missing name only
leaves the sound check in place; an extra name would be the only way to
wrongly suppress one. The
per-shape EXPLAIN property test remains the mechanical backstop.

PostgreSQL stops at the nearest relation of the qualifier's name. MySQL
and SQLite go on to the enclosing query when that relation has no such
column (`dialect.Resolution.QualifierFallsThrough`): in `EXISTS (SELECT 1
FROM tags AS o WHERE o.tenant_id = 1)` a `tenant_id` that `tags` lacks is
the statement's own `o.tenant_id`. There the inner relation shadows only
when it can have the column. A SQLite column that the catalog lists in
neither table can be a generated one of either, and is reported: give the
inner relation another alias.

An unqualified name that is also a CTE's reads the CTE, except for the
table that an UPDATE or DELETE writes (`RelRef.DMLTarget`): that is always
the table.

### Unqualified names in a subquery

An unqualified name in a subquery reads the nearest query that has it.
Each facade records what the enclosing subqueries show at the reference:
their FROM items with the table each one reads (`ColRef.Scope`, the same
positions as in the table above) and the output aliases that the engine
can read there (`ColRef.ScopeOutputs`). `outerCandidates` reports
SQLETCH115 when none of these can define the name and every relation of
the statement that can have it is an uncovered optional join:

```sql
SELECT d.id FROM docs AS d
@if-present(org) JOIN orgs AS o ON o.id = :org @endif
WHERE EXISTS (SELECT 1 FROM tags AS t WHERE t.label = tenant_id);  -- only orgs has it
```

An item can define a name when its table has the column in the catalog or
implicitly, or when its columns are not known: a derived table, a CTE, a
table function, a table that the catalog does not hold, a column alias
list. The alias of SQLite parentheses around a join (`(tags JOIN blocks)
AS o`) has the columns of the tables inside and hides the alias of a join
further in; around one item it replaces the item's name. The facades **over-collect** here: an unqualified table name that is
also a CTE's anywhere in the statement counts as one, and the ORDER BY of
a set operation sees one item that can have any name.

| Output aliases of a subquery are readable in | |
|---|---|
| PostgreSQL | an ORDER BY, GROUP BY or DISTINCT ON item that is the name and nothing else; GROUP BY also takes items out of grouping sets and of rows without ROW |
| MySQL | GROUP BY, HAVING, ORDER BY |
| SQLite | ON and every clause behind the FROM clause, except a named `WINDOW` |

PostgreSQL names an output column without an alias after its function,
column or type. The facade reports these names too, and one item that can
have any name when it does not know the rule for an expression.

A WITH body of the statement, and a derived table that is not LATERAL, do
not see the statement's own relations (`ColRef.Detached`): their names are
not judged.

An unqualified table name that several schemas have counts as having only
the columns of all those tables when an optional join certainly has the
name: the engine would refuse two candidates as ambiguous.

Known limits: a name stays unreported beside a subquery item whose columns
are not known, and beside one whose unqualified name also means a table of
another schema that has the column. A SQLite generated column of a subquery's table is not in
the catalog, so its bare name is reported when an uncovered optional join
has a column of that name; qualify it. A SQLite table declared `WITHOUT
ROWID`, and a view, count as having `rowid`, `oid` and `_rowid_`, because
the catalog does not say that they lack them: such a name in a subquery,
bare or qualified, can read the optional join and stays unreported. When
another table of the statement has the name too, every shape prepares and
the shapes read different values, so `check --exhaustive` does not show it
either.

## 7. R2 — star expansion & shape constancy (catalog-dependent)

- `RETURNING *` on PostgreSQL returns the columns of every relation of
  the statement, so `UPDATE … FROM` / `DELETE … USING` with a guarded
  join is `SQLETCH117` too (`ReturningItem.AllRelations`). A qualified
  star there is a column reference and R3's finding. SQLite's
  `RETURNING *` is the written table alone.
- `SELECT *` / `qualifier.*` in the target list: expand against the
  resolver's relation list. If expansion includes any column from a
  guarded join's relation → `SQLETCH117` (R2: optional joins
  contribute no result columns). The star stays in the SQL text, and
  the row struct has the columns that the oracle reports.
- Join type restriction (INNER/LEFT) was enforced in P2 (`SQLETCH101`)
  where join type is visible.
- Result-shape constancy across renderings (same column names, count)
  is verified in 04 against Describe outputs (`SQLETCH210`) — R2's
  *type-level* half lives with the oracle; the rule doc notes the
  split.

## 8. R8 — case-local names

No case body can define a name, so R8 needs no pass of its own. An
`ORDER BY` or `GROUP BY` case is a whole clause, which defines no alias.
A projection case is probed as one expression (02 §4), so an alias
inside it is `SQLETCH102`; the alias stands in the skeleton behind
`@end`. An ORDER BY case may reference **output aliases** of the skeleton
target list or skeleton columns (R3 path).

R8 covers names only. Clauses also depend on each other through
`GROUP BY` and `DISTINCT`; the pair renderings of 02 §1 cover that.

## 9. Shape enumeration (`internal/shape`)

Not a rule, but delivered in this phase for `explain`/`--exhaustive`:

```go
func Enumerate(q *template.QueryTemplate, cap int) (keys []Key, truncated bool)
func Count(q *template.QueryTemplate) *big.Int
    // guards × cases × @order-by selections
// EnumerateExpand and CountExpand add the two @in arities (MySQL, SQLite)
```

Enumeration composes via the same renderer, `ast.RenderShape` (a `Key`
selects fragments instead of "all") — reusing the P2 renderer for
arbitrary shapes is what makes `check --exhaustive` and the property
test cheap to build.

## 10. Testing & acceptance criteria

- The Rejected Examples from the spec (R3 unqualified-reference case,
  vacuous guard, unanchored WHERE, nesting) produce exactly the
  documented codes.
- Soundness-oriented unit tests: R3 with alias chains (guarded join B
  referencing guarded join A), `@choose` case referencing a guarded
  join (must fail — the empty-guard-set path), unqualified ref
  resolving to a guarded join (must fail), same ref with proper guard
  (must pass).
- R3 for references that are not column references: one unit test per
  form and dialect (`TestCheckResolved_R3_RowReference_*`,
  `TestCheckResolved_R3_LockingClause_MySQL`), the readings that are
  not the optional join (a same-named column, output alias, derived
  table column), and the devdb tests
  `TestRowReference_GuardOffShapeFails_*` /
  `TestRowReference_EngineReadsColumnFirst_Postgres`, where the engine
  shows that the guard-off shape fails and which reading it takes.
- Output aliases: one unit test per position
  (`TestCheckResolved_R3_RowReference_OutputAlias_Postgres`,
  `TestCheckResolved_R3_OutputAliasInOrderBy` on all three dialects,
  `TestOutputNameLocs` per facade) and the devdb tests
  `TestOutputAlias_RowReference_Postgres` /
  `TestOutputAlias_OrderByReadings`, where each engine shows at which
  positions it reads the output column.
- Relations of unknown columns and schema-qualified stars:
  `TestCheckResolved_R3_RowReference_UnknownColumns_Postgres`,
  `TestCheckResolved_R3_SchemaQualifiedStarInSubquery`, and the devdb
  tests `TestRowReference_UnknownColumns_Postgres` (which also pins
  the known limits: the engine fails the shape, R3 reports nothing) and
  `TestRowReference_SchemaQualifiedStar_Postgres`.
- R9 truth table test: (unguarded?, self-guarded?, other-guarded?,
  is-guard?, binds-under-self?) × expected classification/diagnostic.
- Enumeration: Use Case 1 counts 64; iteration is duplicate-free and
  matches `Count`.
- Acceptance: all Use Case templates pass `CheckLexical` +
  `CheckResolved` cleanly against a fixture catalog.
