# sqletch Design — 14: Cross-query policy weaving and enforcement

**Status: IMPLEMENTED (2026-08-02) — decisions D1–D6 settled with the
user, all per the recommendations recorded below; §10 phases 1–3
shipped, and of step 4 the `ON`-clause and the subquery/CTE weaving;
D3(b) remains deferred.** This document expands the two
recorded notes
(spec §"Stability and Beyond v1.0"; `08-later-phases.md` §"Beyond
1.0") into a design. The settled outcomes are reflected in
`docs/spec.md` §"Cross-Query Policies". §11 records the mechanical
resolutions made during pre-implementation reconnaissance. §13
(2026-09-29) lifts D6's rejection for statement-level set-operation
branches, §14 and §15 lift it for PostgreSQL CTE bodies, FROM
subqueries and WHERE/HAVING subqueries.

A *policy* is a boolean predicate declared once in `sqletch.yaml` and
woven, at compile time, into every query that touches a designated
table — plus a check proving that no reachable shape in the codebase
reaches those tables unscoped.

## 1. What this buys — the benefit case

The existing answer to cross-layer filtering is `@filter-tree!`
(spec §"Use Case 5"): a query declares a predicate vocabulary and the
caller passes a typed tree. That is the right tool when the *caller*
decides the filter. Policy weaving addresses the opposite situation:
the filter is not a caller's choice at all, it is an invariant of the
schema, and the compiler should be the one enforcing it.

Concretely, over the status quo:

1. **Default-scoped instead of opt-in-scoped.** `@filter-tree!` only
   protects queries that declare it; a query added next month with no
   filter-tree is silently unscoped, and nothing in the build objects.
   With a policy, a new query touching `orders` is scoped the moment it
   compiles. The failure mode flips: *forgetting* becomes impossible,
   *opting out* becomes a deliberate, reviewable line. This is the same
   inversion `@filter-tree!` performs for one query, lifted to the
   codebase.

2. **A codebase-level invariant, provable.** The enforcement pass
   states a property no per-query construct can state: *no reachable
   shape of any query touches a designated table without the scoping
   conjunct.* Because sqletch already enumerates every reachable shape
   (spec §"Verification Model"), that quantifier is checkable, not
   aspirational — the same machinery that proves every shape parses
   proves every shape is scoped.

3. **The predicate is written once.** Spelled per query, a tenant
   predicate is duplicated across N templates, each with its own alias
   and each independently mis-writable (`o.tenant_id` vs. a copy-paste
   `u.tenant_id` after a rename). Weaving reduces N hand-written,
   individually-auditable copies to one config line whose expansion is
   mechanical.

4. **Schema change propagates by compiler, not by grep.** Adding a
   table to the policy, or renaming the scoping column, is one config
   edit; every query that can no longer satisfy the policy is reported
   with a span. The per-query alternative requires finding all call
   sites by hand and offers no completeness guarantee that you did.

5. **It covers DML, where the stakes are highest.** An unscoped
   `SELECT` leaks; an unscoped `UPDATE`/`DELETE` destroys another
   tenant's data. A policy applies to a table, not to a query kind, so
   the destructive statements are covered by the same declaration —
   and they are exactly the queries where a filter is easiest to forget
   because the developer is thinking about the write, not the scope.

6. **Auditability as an artifact.** `explain` reports per-query policy
   coverage, so "which queries are unscoped, and why" is a command's
   output rather than a code-reading exercise. Opt-outs are greppable
   annotations whose *set* can be diffed in review — adding one is a
   visible event.

7. **A compile-time alternative to RLS that works on every dialect.**
   The database-side answer is PostgreSQL row-level security, which
   costs a per-connection session-variable discipline (a missed `SET`
   is a leak), is a runtime failure mode, and does not exist on MySQL
   or SQLite. Weaving is checked before the program runs and is
   dialect-independent. (It is not a *replacement* for RLS as
   defense-in-depth — see §9.)

8. **Verification still sees the real SQL.** Because expansion happens
   before rendering, the SQL that gets `PREPARE`d, `EXPLAIN`ed, typed,
   and cached *is the scoped SQL*. Unlike a policy layer bolted on at
   runtime (a query-rewriting wrapper, a driver hook), there is no
   window in which the verified statement and the executed statement
   differ.

What it does **not** buy, stated up front so the doc is not oversold:
it constrains only sqletch-generated queries (hand-written SQL and
other ORMs in the same process are untouched); it expresses conjunctive
row filters, not column masking or per-role policies; and it cannot
protect against a compromised process that sets the scoping parameter
to the wrong value — it guarantees the predicate is *present*, not that
its argument is *correct*.

## 2. Position in the pipeline

The load-bearing decision, already fixed by the recorded notes:
weaving happens **after the P1 scan and before rendering**.

```
scan (P1)  ─→  [WEAVE]  ─→  render (P2)  ─→  rules  ─→  oracle  ─→  codegen
                  ▲
            sqletch.yaml policies
```

Everything downstream of the arrow sees an ordinary `template.Item`
sequence and cannot tell a woven conjunct from a hand-written one.
Therefore:

- R1–R9, `ast.Render`/`RenderShape`, the type oracle, nullability,
  shape keys, `codegen.BuildFrags` and the `runtime.Compose`
  conformance invariant are **unmodified**. The soundness argument of
  the spec applies verbatim to the woven template.
- A woven predicate is checked like any other fragment: if it does not
  parse as one complete node in its slot, that is a normal R1
  diagnostic (with the span question of §6.4).
- Static expansion, the committed cache, and `explain --enumerate` need
  no policy-specific *code* — but only because they read a template
  that has already been through the arrow. "No awareness" is not "may
  skip the weave": a phase that re-scans the source and renders it
  itself sits *before* the arrow, whatever its position in the file,
  and emits the unscoped form of a query the compiler scopes.
  `explain --enumerate` and `explain --analyze` are the two commands
  that enumerate shapes outside `pipeline.Run`, so they reach the
  woven template through `cli.wovenTemplates` — the seam is theirs the
  way `cli.scanChecks` is the pipeline's and the LSP's. With
  `--analyze`, which goes on to a database, it runs `cli.scanChecks`
  itself. A defective
  policy set disables every policy (§D4), so they refuse rather than
  print what would then be unscoped SQL. (Fixed 2026-09-16; both had
  rendered the scanned template directly since P7, so `--enumerate`
  showed and `--analyze` planned SQL that is never executed. The
  regression tests are `TestExplainEnumerate_WeavesPolicies` and the
  index-search assertion in `TestSQLitePolicyWeaveCLI`.)

This is the whole reason the feature is cheap in soundness terms, and
it is why no alternative placement (weaving into the rendered SQL
string, or into the generated Go) should be entertained.

## 3. Configuration surface

Proposed addition to `sqletch.yaml` (`internal/config`), following the
existing style of `static_expansion` / `filter_tree_caps`:

```yaml
policies:
  - name: tenant_scope
    tables: [orders, order_items, invoices]
    predicate: "{}.tenant_id = :tenant_id"      # see §4.3 for the alias form
    param:
      name: tenant_id
      type: bigint                              # Tier 2 dialects require it
    applies_to: [select, update, delete]        # default: all three
```

Notes:

- `internal/config` decodes strictly (unknown keys are `SQLETCH300`),
  so adding the key is backward compatible for *reading* existing
  configs, but a config using `policies:` is rejected by older sqletch
  binaries. That is the desired direction of failure.
- `Config` is part of the v1.0 frozen surface (`12-v1.md`), so this key
  is additive-only and must be designed once, not iterated.
- Multiple policies are allowed; they are woven in declaration order,
  each as its own conjunct. Determinism: never iterate a map into the
  woven output.

## 4. The weaving algorithm

### 4.1 Two passes are required

Target selection ("does this query touch `orders`?") and alias binding
("what is `orders` called *here*?") both need the parsed relation set,
which does not exist at scan time. But weaving must happen before
rendering. The resolution is a pre-pass that reuses machinery already
present:

1. Render the **maximal** rendering of the unwoven template
   (`ast.Render`).
2. Parse it with the dialect frontend and take `Tree.Relations()` —
   `[]dialect.RelRef{Table, Alias, Loc, Join}`. This is exactly what
   `rules.newResolver` already does (`internal/rules/resolved.go`).
3. Decide targets and aliases from that relation set.
4. Weave into `q.Items`, producing a new `*template.QueryTemplate`.
5. Run the ordinary pipeline on the woven template from `ast.Render`
   onward.

Step 1–2 are pure and offline (no catalog needed for the relation
list), so the LSP's offline checker can run them too. Cost is one extra
render+parse per query, which is small next to the oracle round trip.

An unwoven maximal rendering that fails to parse yields the normal
`SQLETCH100` before any weaving is attempted.

### 4.2 Insertion point

The conjunct is inserted into the WHERE clause (HAVING is not a policy
slot — a policy is a row filter). Finding the position in the item
stream needs the clause context the scanner already tracks
(`clauseCtx` / `ctxWhere`, `internal/template/scanner.go`). The
scanner should record, per query, the offset of the WHERE-clause
conjunct insertion point (immediately after `WHERE` and its anchor
token), alongside the spans it already records.

Two sub-cases:

- **The query has a WHERE clause.** Insert an unconditional
  `AND <predicate>` conjunct as a `template.Skeleton` item at the
  recorded point.
- **The query has no WHERE clause.** The weaver must synthesize
  `WHERE <predicate>` at the clause position (before GROUP BY /
  WINDOW / ORDER BY / LIMIT / RETURNING — and before a tail-slot
  construct that *replaces* one of those clauses: `@order-by`, and a
  `@choose` whose cases classify as GROUP BY/ORDER BY clauses, bound
  the WHERE slot exactly like the literal keyword would). This is the
  common case for `DELETE FROM orders` — i.e. the case with the most
  to gain — so it cannot be deferred.

In both sub-cases (and in the `ON`-clause case of the D2 refinement)
every spliced predicate occurrence is wrapped in its own parentheses —
`AND (<predicate>)` / `WHERE (<predicate>)` — see §11.6.

**Interaction with R6.** A woven conjunct is unconditional, so it
satisfies the R6 anchor requirement (`SQLETCH113`). A query whose
conjuncts are all optional would therefore *stop* being an R6 error
once a policy applies to it. That is a silent change in what the
compiler accepts, and it makes a template's validity depend on config.
**Recommendation:** run the R6 anchor check on the *unwoven* template
(it is a lexical check, `rules.CheckLexical`, and already runs before
resolution), so template validity stays config-independent. Woven
conjuncts then satisfy the SQL grammar without being counted as the
author's anchor.

### 4.3 Alias binding

The policy predicate must reference the designated table as it is
named in the target query. The predicate is written with a placeholder
for the relation reference — `{}` in the §3 sketch — which the weaver
substitutes with the alias, or the table name when there is no alias,
quoting as the dialect requires.

The relation set from §4.1 supplies this directly. A predicate that
references anything *other* than the designated relation and its own
`:param`s is out of scope for v1 of this feature: it would need
resolution against the target query's full scope, and it invites
policies that break under `@if-present` joins.

## 5. Decisions the spec must make

Each item below changes observable behavior. Options and a
recommendation are given. **All six were settled with the user on
2026-08-02, each per its recommendation**; the settled outcome is
restated at the end of each item.

### D1 — The designated table appears more than once

Self-joins, `orders o1 JOIN orders o2`, or the table appearing both in
the outer query and in a subquery.

- (a) Weave one conjunct per occurrence.
- (b) Weave into the outermost occurrence only.
- (c) Reject the query with a diagnostic; the author must opt out
  explicitly or restructure.

**Recommendation: (a) for occurrences at the same query level, (c) for
occurrences inside subqueries** (see D6). A policy means "every row of
this table you read is scoped"; skipping one occurrence would silently
weaken that, and (c) keeps the unmodeled case loud rather than wrong.

**Settled 2026-08-02: as recommended** — one conjunct per top-level
occurrence; subquery occurrences are rejected (D6).

### D2 — The designated table is on the nullable side of an outer join

Adding `o.tenant_id = :tenant_id` to WHERE for a `LEFT JOIN orders o`
turns the outer join into an inner join: rows that previously survived
with NULLs disappear. The woven query is *more* scoped but computes a
different result than the author wrote.

- (a) Weave into the join's `ON` clause instead of WHERE when the
  relation is on the nullable side.
- (b) Reject with a diagnostic (the author restructures or opts out).
- (c) Weave into WHERE anyway and document the semantics change.

**Recommendation: (b), with (a) as a later refinement.** (c) is a
correctness trap — a compiler silently changing which rows a query
returns is exactly the class of surprise this project exists to avoid.
Note that `rules.CheckResolved` already has `RelRef.Join` and detects
an analogous planner-sensitive case for `FOR UPDATE`
(`internal/rules/resolved.go`), so the detection is cheap.

**Settled 2026-08-02: (b)** — reject with `SQLETCH125`; `ON`-clause
weaving stays a deferred refinement (§10 step 4). Detection uses
`RelRef.NullableSide`, not `RelRef.Join` — see §11.2.

**Refined 2026-08-02 (second settlement, the §10 step 4 follow-up):
(a), automatic.** A designated table on a null-extended side is woven
into its own join's `ON` clause instead of `WHERE`: the outer join's
row set is preserved and only the joined rows are scoped — the
*correct* scoping for an outer join, so it replaces the rejection
rather than hiding behind a config flag. The rejection remains for
the cases `ON`-weaving cannot express: `USING`/`NATURAL` joins (no
`ON` expression to extend), guarded joins (D5, unchanged), and any
occurrence whose computed insertion point does not land in skeleton
text. Enforcement (§6.1) is extended in kind: for a nullable-side
occurrence the matching conjunct must be unconditional skeleton text
of *that join's* `ON` clause.

**Which `ON` that is.** The conjunct has the policy's meaning in two
places:

- the `ON` of the join the occurrence is a direct operand of, when that
  join does not preserve the occurrence's side;
- when the occurrence is the right operand of an inner or cross join
  without an `ON`, the `ON` of an `INNER` or `RIGHT JOIN` that directly
  follows: `a CROSS JOIN o RIGHT JOIN b ON p`. That join takes the whole
  earlier one as its left operand and does not preserve it, so its `ON`
  removes the same rows.

In any other `ON` it leaks out-of-scope rows or drops null-extended ones.
`policy.joinOn`, shared by Weave and Enforce, scans forward from the
relation reference to the first `ON` at its paren depth:

- The `ON` text ends at the next join, tail, `SET` or `WHERE` keyword,
  comma or closing parenthesis, and at a further `ON` or `USING`. A tail
  keyword that is a legal bare column in the dialect (`OFFSET` on MySQL)
  ends it only in operator position; a reserved one
  (`dialect.ReservedClauseKeywords`) always does, so that a column
  spelled like an operator cannot hide it:
  `ON o.k = mod ORDER BY a.id` ends after `mod`. The WHERE scan has the
  same rule.
- With stacked `ON`s, as in `a RIGHT JOIN b LEFT JOIN o ON p ON q`, the
  conjunct goes after `p`, the `ON` of the `LEFT JOIN`.
- The join that owns the `ON` must not preserve the occurrence: it is an
  inner join, a `LEFT JOIN` with the occurrence on the right, or a
  `RIGHT JOIN` with it on the left.

When the owner of the located `ON` is not certain, the weaver refuses
(`SQLETCH125`) and Enforce does not credit a conjunct written there
(`SQLETCH124`):

| Shape | Why the `ON` is not provably the occurrence's |
|---|---|
| a second join keyword precedes the `ON`: `(o JOIN b LEFT JOIN c ON p …)` | the `ON` is the later join's |
| the occurrence is the left operand of a `CROSS JOIN`: `a FULL JOIN o CROSS JOIN b ON p` | on PostgreSQL `CROSS JOIN` has no `ON`, so `p` belongs to the earlier join. MySQL and SQLite accept `CROSS JOIN … ON`; one rule covers every dialect |
| the occurrence is the right operand of a `NATURAL` join: `a NATURAL LEFT JOIN o JOIN b ON p` | the `NATURAL` join is complete and is the left operand of the join that owns `p` |
| SQLite: the occurrence is the right operand of an outer join without an `ON`: `a LEFT JOIN o JOIN b ON p` | SQLite's join chain is left-associative and every qualification is optional (`dialect.TrailingJoinQual`), so `p` belongs to the `JOIN` |
| the text and the frontend report different outer joins for the occurrence | the two do not describe the same join: TiDB rewrites `x JOIN (o RIGHT JOIN o2 ON p) JOIN …` to a `LEFT JOIN` with swapped operands |
| the end of the `ON` text cannot be read: `ON o.x = match LEFT JOIN …` | a bare column spelled like an operator hides the next join keyword |
| the `ON` text goes on after a construct: `ON p @if-present(f) JOIN … @endif OR q` | with the guard off, `q` belongs to the same `ON`, and the `OR` would escape the conjunct. The scanner refuses the layout as well (01 §5, `SQLETCH008`); the weaver does not rely on that |

`NATURAL` is read from the text (`introducingJoin`), because the
frontends report a `NATURAL` join by its inner or outer kind; `OUTER`,
`ONLY` and a schema qualifier may stand between the keyword and the
relation. The compliant rewrite gives every join its own `ON`
(`JOIN b ON TRUE` for `CROSS JOIN b`). Pinned by
`onweave_placement_test.go` and, on real engines, by
`TestPolicyWeave_OnPlacement_Counterexample` and `onEndCases` of the
leak fuzzers.

**Placeholder-free carve-out.** The `ON`-clause rule exists because a
WHERE conjunct that references the null-extended relation's columns
turns the outer join inner (its NULL-extended rows fail the
predicate). A predicate with no `{}` placeholder references no joined
columns at all, so that hazard does not exist: the weaver deliberately
emits it as a single WHERE conjunct scoping every occurrence — the
null-extended rows evaluate it exactly like every other row.
Enforcement mirrors the emission rule: for a placeholder-free
predicate, presence is checked in the WHERE clause for ALL
occurrences, nullable-side ones included (checking the join's `ON`
there would false-reject the weaver's own output).

### D3 — How the woven parameter reaches the call site

The largest open question. `:tenant_id` must get a value at runtime.

- (a) **Ordinary parameter.** It appears in every affected query's
  generated `Params` struct. Simple, consistent with everything else,
  and typed by the oracle. But every call site changes, and the
  ergonomic gain over `@filter-tree!` shrinks to "you cannot forget the
  predicate" (still the main benefit, per §1.1).
- (b) **Ambient value on the Queries handle.** The generated
  constructor takes the policy value once (`gen.New(db,
  gen.WithTenant(id))`) and every woven bind draws from it. Best
  ergonomics; but it introduces hidden state into generated code, and
  the handle becomes request-scoped rather than process-scoped, which
  is a significant change to the generated API's contract.
- (c) **`context.Context` extraction** via a user-supplied function.
  Idiomatic for request scoping, but makes a missing value a runtime
  error and puts an untyped `any` in the middle of a typed pipeline.

**Recommendation: (a) for the first implementation**, with (b)
evaluated afterwards on top of it. (a) keeps the generated API's
current contract intact — which `12-v1.md` freezes — and delivers the
enforcement benefit in full. (b) is a strictly larger change and should
not be a prerequisite.

**Settled 2026-08-02: (a)** — the woven parameter is an ordinary
parameter in the affected queries' `Params` structs, typed by the
oracle (Tier 1) or the policy's `param.type` (Tier 2). (b) remains a
possible later layer (§10 step 4), never a replacement.

**Amended: (a) as an argument, not a params field.** (a) was chosen
partly on the premise, recorded above, that "every call site changes".
It does not. Go has no mandatory struct field: a keyed composite
literal that omits the woven parameter compiles and yields the zero
value, so existing call sites keep building after a policy is added
and send `tenant_id = 0` / `''`. The woven predicate then matches
nothing. The query does not fail — it returns an empty result, which
at a call site like "look the user up by id" is indistinguishable from
"no such row".

Observed by adopting a `users` policy in a downstream service: `go
build ./...` succeeded, every call site compiled unchanged, and
authentication began failing for every user with a 401 that reads
exactly like a wrong password. Only tests running against a real
database caught it.

So the enforcement this document builds — SQLETCH124 proving the
conjunct is present in every reachable shape — was being handed to a
Go boundary that dropped it. The fix keeps (a)'s substance (an
ordinary, oracle-typed value; no ambient state, no context extraction)
and changes only where it sits: the parameter is an argument of the
generated method. Omitting it is then a compile error, which is what
`12-policies.md` already claimed it was.

The cost is that adding a policy breaks every call site of every query
it touches. That is the intended shape of the change: a security
control adoptable without revisiting callers is one whose absence
nobody notices either.

The same reasoning applies to `@filter-tree!`, whose `Scope` field had
the identical hazard — omitted from a keyed literal it was nil, and
only `ErrFilterRequired` at runtime stood between that and an unscoped
read. It is now an argument too.

For the tree the guarantee goes one step further than it can for a
policy parameter. The tree is a value of the query's own struct type,
so `nil` is not a tree:

    q.FilterUsers(ctx, nil, gen.FilterUsersParams{Limit: 20})
    → cannot use nil as gen.FilterUsersScope value in argument to q.FilterUsers

Both shapes a forgotten scope takes — omitting the argument and passing
`nil` — are now compile errors. The one zero left is the type's zero
value (`gen.FilterUsersScope{}`), written out in full, which is not
something a caller produces by accident; `ErrFilterRequired` refuses
it, and `IsZero` keeps it
distinct from `Unscoped()` so that "did not decide" and "decided not to
scope" cannot collapse into each other.

A policy parameter cannot be hardened this way: its underlying type is
an ordinary `int64` or `string`, and Go has no type whose zero is
unrepresentable. "Cannot omit" is the whole of what is achievable
against forgetting.

**Amended: a distinct named type per policy parameter.** What CAN be
hardened is the next failure mode over: two policy arguments of the
same underlying type swapped at a call site — `(orgID, tenantID)` for
`(tenantID, orgID)` compiles with plain `int64`s and scopes each
predicate by the other policy's value. Codegen therefore declares one
named type per woven parameter name in `policy.gen.go`
(`type TenantID int64`, name = the parameter's Go name), used in every
generated signature; the wrong order is then a type mismatch. The
decisions:

- **One type per parameter name, package-wide** — shared by every
  query, and every policy, that binds that name, so the value is
  passable across call sites. Parameters that agree on the name but
  resolve to different Go types are `SQLETCH310`, never a silently
  different second type. Policies woven into one query are compared by
  the types they declare (`codegen.QueryInput.PolicyParamTypes`), since
  the woven template carries one type per name; an unknown type name
  agrees with none. Likewise a policy type name colliding with a
  query-generated type (the check runs after all queries have claimed
  their names, in sorted order for determinism).
- **The driver never sees the named type**: the bind site converts
  back to the underlying type (`int64(tenantID)`), so wire behavior,
  renderings, and the cache fingerprint are untouched.
- **Untyped constants still convert** (`q.AllAudit(ctx, 1, …)`) — Go
  semantics; the protection is against swapping *variables*, which is
  where real values live.
- The zero (`TenantID(0)`) stays representable; presence, not
  correctness, remains the guarantee.

**(b)'s design was settled 2026-08-02 for when it is picked up**
(implementation deliberately not scheduled): a compile-time switch —
`param.binding: ambient` in the policy declaration — excludes the
parameter from the affected queries' `Params` structs; the generated
constructor gains variadic options (`gen.New(db, gen.WithTenantID(v))`,
source-compatible with existing `New(DBTX)` callers) and the option is
mandatory: a handle constructed without it errors on first use of any
affected query, before any SQL is composed. Ambient-as-overridable-
default was rejected: a zero tenant ID and "unset" would be
indistinguishable, which is exactly the failure mode a security
feature must not have.

### D4 — Diagnostic span attribution

A woven fragment can fail R1 (not a complete node), fail to type, or
fail the oracle. The span then points at text that exists in no
template file.

- (a) Attribute to `config.Config.Path` (the `sqletch.yaml` line of the
  policy), following `cli.versionPinDiag`, which already emits
  `SQLETCH200` against the config path.
- (b) Attribute to the target query's `HeaderSpan` with the config
  location in the message.

**Recommendation: (a) for defects in the policy itself** (it is the
config that is wrong, and the same defect will fire for every affected
query — reporting it once against the config is right), **(b) for
defects arising from the interaction** with a specific query. This
requires `diagnostics.Span` to carry config-file spans, which it can
already do (`Span.File` is a path), plus a dedup so a broken policy
does not emit one diagnostic per query.

**Settled 2026-08-02: the hybrid as recommended** — policy-intrinsic
defects (`SQLETCH303`) attribute to `config.Config.Path` once;
per-query interaction defects (`SQLETCH124`/`125`) attribute to the
query's `HeaderSpan` and name the policy and config path in the
message.

### D5 — Guard set of the woven predicate

**Recommendation, not expected to be controversial:** the woven
conjunct has the **empty guard set** — the same discipline
`@filter-tree` predicates follow (spec: "Predicates have empty guard
sets"). It is skeleton text: present in every shape, referencing only
constant-skeleton scope. Consequently it may not reference a relation
introduced by an `@if-present` join, and if the designated table *is*
such a relation, the query is rejected (it cannot be unconditionally
scoped). Nullability is unaffected, since the analyzer's
"never narrow from guarded fragments" rule concerns guarded fragments
and this one is not guarded.

**Settled 2026-08-02: as recommended** — empty guard set. (This falls
out of the implementation for free: a woven `template.Skeleton`
produces no `FragRange`, so `rules.resolver.fragAt` finds no guards.)

### D6 — Subqueries, CTEs, and `INSERT … SELECT`

`Relations()` reports relations in subqueries and CTE bodies, but the
weaver has no modeled insertion point inside them, and R3 already
documents that an unqualified ref inside a subquery scope stays
unreported where its source is not certain (`rules.CheckResolved`).

**Recommendation:** v1 of the feature weaves at the top level only, and
a designated table appearing *only* inside a subquery or CTE is a
diagnostic ("this query touches a policy-designated table in a position
sqletch cannot scope; opt out explicitly or restructure"). Loud and
incomplete beats silent and incomplete. `INSERT … SELECT` is covered
insofar as its `SELECT` is a top-level statement body; a plain
`INSERT … VALUES` cannot be row-filtered at all and is simply not a
policy target (see `applies_to`).

**Settled 2026-08-02: as recommended** — top-level weaving only; a
designated table visible only inside a subquery or CTE body is
`SQLETCH125`. Note the premise correction in §11.1: `Relations()`
does *not* report subquery/CTE relations, so this detection needs a
new `Tree` capability. That correction also narrows the
`INSERT … SELECT` claim above: `Relations()` reports only the INSERT
target, never the select body's tables, so v1 *rejects* (`SQLETCH125`)
an `INSERT … SELECT` reading a designated table rather than weaving
its body — the spec states this.

**Set-operation refinement (owner decision 2026-09-29, §13).** A
statement-level `UNION`/`INTERSECT`/`EXCEPT` branch is not a nested
scope: each leaf core is woven like a top-level statement. Subqueries
and CTE bodies — including those inside a branch, or in the set
operation's own `WITH`/`ORDER BY` — stay rejected.

**Nested-core refinement (owner decision 2026-11-20, §14).** On
PostgreSQL, a non-recursive CTE body and a FROM-position subquery are
eligible cores, scoped at their own WHERE like a branch. Sublinks,
recursive CTEs, and MySQL/SQLite nested positions stay rejected.

**Sublink refinement (owner decision 2026-11-21, §15).** On PostgreSQL, the body of an `EXISTS`/`IN`/`ANY`/
`ALL`/scalar sublink in the WHERE or HAVING of an eligible core of a
SELECT statement is an eligible core too.
Other sublink positions and kinds, DML, and construct bodies stay
rejected.

**Upsert refinement (owner decision 2026-08-21, audit-12 M10).** The
spec only excludes `INSERT … VALUES` as a policy target ("no rows are
filtered"), but an `INSERT … ON CONFLICT DO UPDATE` (PostgreSQL/SQLite;
MySQL `ON DUPLICATE KEY UPDATE`) *does* modify rows: on a cross-tenant
unique-key collision its `DO UPDATE` arm can overwrite another tenant's
row. That arm cannot carry a woven `WHERE` that scopes the conflict, so
weaving cannot make it safe. Fail-closed: an upsert whose target is a
designated table is **refused** (`SQLETCH125`) when the policy covers
the `update` kind (the `DO UPDATE` arm is an update-shaped
modification); `DO NOTHING` modifies nothing and stays a non-target. A
new `Tree.HasConflictUpdate()` capability reports the row-modifying
conflict arm across the three dialects; enforcement (§6.1) mirrors the
refusal as a `SQLETCH124` weaver-regression backstop.

**Data-modifying CTE refinement (owner decision 2026-10-21, security
finding F9).** Applicability used to key on the *outermost* statement
kind only, so a PostgreSQL data-modifying CTE escaped any policy whose
`applies_to` omitted that outer kind: under `applies_to: [update,
delete]`, `WITH d AS (DELETE FROM posts … RETURNING *) INSERT INTO
posts_archive SELECT * FROM d` was neither woven nor refused. A nested
DML modifies rows under its *own* kind, so a new
`Tree.NestedDML()` capability reports every data-modifying statement
nested inside the top-level one (kind, target, and whether an INSERT's
conflict arm is `DO UPDATE`); the PostgreSQL facade walks the whole
statement (WITH bodies at any depth, nested `ON CONFLICT DO UPDATE`
included), and the MySQL/SQLite facades report nothing (their parsers
admit only SELECT CTE bodies — pinned by tests). When a designated
table is the target of a nested UPDATE/DELETE, or of a nested upsert
under a policy covering `update` (the M10 rule), the policy is
**active regardless of the outer kind** and the statement is refused
(`SQLETCH125`; Enforce never credits it and reports `SQLETCH124` as the
backstop). A plain nested INSERT and `DO NOTHING` stay non-targets. The
non-maximal-rendering scan contributes its renderings' nested DML too,
so a wCTE confined to a non-first `@choose` alternative is refused
likewise. Weave and Enforce share `analyzeApplicability`.

A `MERGE … RETURNING` as a WITH body (PostgreSQL 17) is listed once for
each kind of action its WHEN clauses have: `THEN UPDATE` is an update,
`THEN DELETE` a delete, `THEN INSERT` a plain nested INSERT, and
`DO NOTHING` nothing. A MERGE is therefore refused when the policy covers
any action that changes the designated target's rows. (A top-level MERGE
is no statement kind sqletch compiles: SQLETCH103.)

**DML read refinement (owner decision 2026-12-27).** A designated table
that an UPDATE/DELETE reads without writing it decides which rows are
written, so `Policy.governsReads` puts the read under the policy when
`applies_to` covers the statement's own kind **or** `select`. The
statement's target stays under its own kind alone:

| Occurrence | `[select]` | the statement's kind | only the other of `update`/`delete` |
|---|---|---|---|
| the target | not governed | woven | not governed |
| another top-level relation (`FROM`, `USING`, a MySQL join) | woven | woven | not governed |
| a subquery or CTE body | `SQLETCH125` | `SQLETCH125` | not governed |

The target of a data-modifying CTE counts as a CTE-body occurrence here,
as it does under an outer SELECT.

**Reads of a data-modifying CTE.** A nested UPDATE/DELETE is judged like a
top-level one: what it reads answers to its own kind or `select`, whatever
the outer kind. `NestedDML.Reads` lists those relations: everything in the
statement's text but its target, and everything in the bodies of the CTEs
it names, because their rows decide what it writes. A designated one makes
the policy active, and the statement is refused (`SQLETCH125`, Enforce
`SQLETCH124`). `viewReadFor` applies the same rule to views and to tables
that share rows with a designated one.

The non-maximal-rendering scan (`designatedOverread`) follows the same
rule. The facades mark the target with `RelRef.DMLTarget`, and an
unmarked relation counts as read. A MySQL multi-table statement marks a
target only when the text shows that it writes exactly one relation: with
two targets, each one's rows can decide what happens to the other's, and
an unqualified `SET` column needs the catalog. One mark holds for every
shape: the maximal rendering has every `SET` item, and `@choose` cannot
stand in a `SET` list or a target list. Without a mark, a policy
that covers only `select` scopes every designated occurrence, written ones
included.

*MySQL `REPLACE` (security finding F10).* `REPLACE` (any form —
`VALUES`, `SET`, `SELECT`) parses as an `InsertStmt` with `IsReplace`
and resolves a unique-key collision by DELETING the existing row —
whoever owns it — then inserting: with a request-supplied key, tenant
B replaces tenant A's row. It is a row-modifying conflict arm, so the
MySQL facade reports it through `HasConflictUpdate()`. Because the
modification is a deletion, it additionally implements the optional
`dialect.ConflictDeleter` capability (`HasConflictDelete()`), and the
refusal (weave `SQLETCH125`, Enforce `SQLETCH124`) fires when the
policy covers `update` **or** `delete` (`policy.conflictArm.governedBy`,
shared by Weave and Enforce). Each arm answers only to its own kind: a
delete-only policy still leaves `ON DUPLICATE KEY UPDATE` /
`DO UPDATE` alone (they never delete), and a select-only policy governs
neither. `INSERT IGNORE` touches no existing row and stays a
non-target. SQLite's `REPLACE` algorithm is handled the same way
(F17, next paragraph).

*SQLite `REPLACE` algorithm (security finding F17).* `INSERT OR
REPLACE`, `REPLACE INTO` (rqlite `InsertOrReplace` / `Replace`) and
`UPDATE OR REPLACE` (`UpdateOrReplace`) resolve a UNIQUE/PRIMARY KEY
collision by DELETING the existing row — whoever owns it: with a
request-supplied key, one tenant replaces another's row, and an
`UPDATE OR REPLACE` whose `WHERE` is tenant-scoped still deletes the
OTHER tenant's row its new values collide with. The SQLite facade
reports all three through `HasConflictUpdate()` and the optional
`dialect.ConflictDeleter` capability (`HasConflictDelete()`); the
refusal (weave `SQLETCH125`, Enforce `SQLETCH124`) fires when the
policy covers `update` **or** `delete` (`policy.conflictArm.governedBy`,
shared by Weave and Enforce) and the statement's TARGET is designated.
For `UPDATE OR REPLACE` this refusal precedes weaving, and Enforce does
not credit a present scoping conjunct: the conjunct scopes the selected
rows, never the deleted one. Each arm answers only to its own kind: a
delete-only policy still leaves `DO UPDATE` alone (it never deletes),
and a select-only policy governs neither. `OR IGNORE`/`ABORT`/`FAIL`/
`ROLLBACK` touch no existing row: such INSERTs stay non-targets, such
UPDATEs are woven normally. A constraint with `ON CONFLICT REPLACE` makes
a plain INSERT or UPDATE replace too; §11.29 covers it.

## 6. Enforcement

Weaving alone does not prove absence of leaks: a query can name the
table in a position the weaver skipped, or the author can opt out. The
enforcement pass is the second half.

### 6.1 The check

`policy.Enforce` (`internal/policy/enforce.go`; `EnforceWithRelations`
with the catalog checks of §16, §17 and §20) runs on the parsed maximal
rendering of the **woven** template:

> For every relation in `Tree.Relations()` whose table is designated by
> a policy, a conjunct matching that policy must be present in the
> query's WHERE clause in **every** shape.

"In every shape" is what makes this a real check rather than a
formality: a conjunct sitting inside an `@if-present` body satisfies it
in the guard-on shape and not in the guard-off one. Since the woven
conjunct is unguarded by D5, the check reduces to "the conjunct is in
the skeleton", and the interesting cases are hand-written scoping and
opt-outs.

The pass belongs in `cli.resolvedChecks` (`internal/cli/offline.go`),
which is the single shared catalog-dependent pass for `pipeline.Run`
and the LSP's `OfflineChecker` — extend it, do not fork it. Consequence:
**policy violations appear live in the editor.**

### 6.2 Opt-out

A per-query annotation, scanned like `-- @param` / `-- @column`:

```sql
-- name: ListAllOrdersForBackfill :many
-- @policy-optout: tenant_scope (batch job; runs outside any tenant)
SELECT ...
```

Requiring a reason after the policy name makes the annotation
self-documenting in review and in the `explain` report. An opt-out
naming a policy that does not exist, or that does not apply to the
query, is itself a diagnostic — otherwise renaming a policy silently
disarms every opt-out that mentioned it.

Attachment (shared by every `-- @…` directive): a directive belongs to
the query whose body continues past it — the next real SQL token **or
construct** (`@if-present`, `@when`, `@choose`, `@order-by`, `@in`,
`@filter-tree`) of the current query claims it. A directive with only
trivia between it and the next `-- name:` header belongs to that
FOLLOWING query; one after the last query's body belongs to the last
query. An opt-out placed before a trailing construct therefore never
drifts onto the next query (it used to, leaving that query unscoped).

### 6.3 `explain` coverage report

`sqletch explain` gains a per-query policy section: for each query, the
policies that apply, and whether each is woven or opted out (with the
reason). The file it reads,
`.sqletch/explain/<target>/<query>.json`, holds the same data as a
`policies` array, so CI can assert on it.

### 6.4 Proposed diagnostic codes

The codes are in the `1xx` rules band; the `3xx` band covers config.
Every new code must also be added to `docs/manual/08-diagnostics.md` —
`internal/diagnostics/manual_test.go` fails otherwise.

| Code | Meaning |
| --- | --- |
| `SQLETCH124` | A query touches a policy-designated table without the scoping conjunct in every shape, and has no opt-out. |
| `SQLETCH125` | A policy applies to this query but cannot be woven: the designated table is in a position sqletch cannot scope (subquery/CTE per D6, nullable outer-join side whose own `ON` is missing or not certain per D2, guarded-join relation per D5, a set-operation operand with no WHERE slot or a branch split the parser and the weaver do not agree on per §13), it is the target of an upsert or of a `REPLACE` form that the policy governs (D6, §11.29), its bound name is not a bare identifier (§11.3), its columns are renamed by a column alias list (§11.12), or the query already declares the policy's parameter name with a conflicting *type* (§11.4) or uses that name in a conflicting *role* — an `@in` list, an `@if-present` guard, a `@when` value, the control parameter of a `@choose`/`@order-by`/`@filter-tree`, or a `@filter-tree` `@predicate` argument (§11.4). Opt out explicitly or restructure. |
| `SQLETCH126` | `-- @policy-optout` or `-- @policy-apply` names an unknown policy, one that does not apply to this query, or both name the same policy. |
| `SQLETCH127` | A policy with `require_annotation: true` applies to this query, and the query has neither annotation (§12). |
| `SQLETCH134` | The query reads or writes a relation that can show rows of a designated table and that the policy does not designate (§11.28, §16, §17, §20). |
| `SQLETCH136` | A policy designates a table that the schema snapshot does not have and no query names (§19). Reported at the config path. |
| `SQLETCH303` | A policy declaration in `sqletch.yaml` is malformed, or its predicate does not parse as one complete boolean node. |

## 7. Cache impact — none

Verified against the implementation rather than assumed:
`cache.Store.LoadOracle` accepts an entry only when its stored schema
fingerprint and rendered SQL equal the requested ones, and
`cache.Fingerprint` is computed from dialect, server version, and
schema files only. Weaving changes the rendered SQL, so a policy edit
invalidates exactly the affected entries. The catalog snapshot is schema-derived and
unaffected.

**No `FormatVersion` bump is required, and the policy config must not
enter the fingerprint** — putting it there would invalidate the whole
catalog on every policy edit for no benefit.

## 8. Testing plan

Per `CLAUDE.md` §"Working conventions" — test-first, every layer, and
rejected inputs asserted down to their `SQLETCHnnn` code.

- **`internal/config`**: policy decoding, validation, strict-unknown-key
  behavior, `SQLETCH303` cases.
- **Weaver unit tests**: golden woven item streams for each insertion
  case (existing WHERE, no WHERE, DELETE, UPDATE, alias vs. bare table,
  multiple policies, multiple occurrences per D1). Because the woven
  template is an ordinary `QueryTemplate`, the golden artifact is the
  maximal rendering — readable, and it doubles as the D2/D6 rejection
  fixture set.
- **Determinism**: identical inputs produce byte-identical woven
  output; multiple policies weave in declaration order.
- **`internal/rules`**: the enforcement pass, including the every-shape
  quantifier (a hand-written scoping conjunct inside `@if-present` must
  *fail*, and that is the test that proves the check is not a
  formality), plus opt-out handling and `SQLETCH126`.
- **Idempotence**: weaving an already-scoped query (hand-written
  conjunct present) must not double-weave.
- **LSP**: a policy violation surfaces through `OfflineChecker` with the
  right span, and a broken policy degrades the server rather than
  crashing it (doc 10's discipline).
- **E2E (devdb, all three dialects)**: a seeded two-tenant dataset where
  the *unwoven* query would return the other tenant's rows and the woven
  one does not — the test that would actually catch a regression in the
  feature's purpose. Plus an opt-out query that legitimately sees both.
- **Conformance**: `TestComposeConformance` must pass unchanged on woven
  templates; that it needs no modification is the evidence for §2's
  claim that the runtime is untouched.
- **Semantic leak fuzz** (added 2026-10 after the audit series, whose
  silent leaks #118–#124 all came from the hand-written clause scanners
  that Enforce shares): `FuzzPolicyWeaveNoLeak_{SQLite,Postgres,MySQL}`
  in `internal/cli` generate templates structure-aware from the fuzz
  bytes, run them through `scanChecks` + `Enforce` exactly as the
  pipeline does, and then EXECUTE every runtime shape of the woven query
  against the two-tenant dataset above with tid = 1. The oracle is the
  engine, never a re-reading of the text: a tenant-2 marker in a
  projected `secret` (or a changed tenant-2 row after rolled-back DML) is
  a leak, and Weave accepting what Enforce rejects is a failure too.
  Scoping too much is a failure as well: with only tenant 1's rows, and
  with none, the woven statement must do exactly what the unwoven one
  does. The predicate is TRUE for every row present, so scoping changes
  no read, and only a conjunct that also judges null-extended rows can
  make a difference; where a `LIMIT` cuts, only the row count is
  compared. `leakGen.joinTree` generates join trees of up to 4 relations
  (every join kind of the dialect, `NATURAL`, `USING`, `CROSS`, stacked
  `ON`s, with and without parentheses) at the top level, in nested cores,
  sublinks and set-operation branches. Their `ON`s may end in a bare
  column spelled like an operator, and a guarded join may interrupt one.
  Re-injecting the historic bugs (dropped OR flag, the audit-16 bare
  keyword column, a skipped ON conjunct, the removed wrong-join refusal)
  is caught within seconds; `TestPolicyWeaveNoLeak_*Live` keeps the
  generator from drifting into vacuity. SQLite runs in the CI fuzz smoke;
  the server dialects need devdb.

## 9. Relationship to other mechanisms

- **`@filter-tree!`** — complementary, not superseded. Policies express
  invariants the caller may not choose; `@filter-tree!` expresses
  filters the caller *does* choose. A query may have both.
- **Row-level security** — orthogonal defense in depth. Weaving catches
  the error at compile time on every dialect; RLS catches it at runtime
  in the database including for non-sqletch clients. Recommending
  weaving as a *replacement* for RLS would be wrong, and the manual
  should say so.
- **`@if-present` scoping joins** — a policy-designated table reachable
  only through a guarded join cannot be unconditionally scoped (D5) and
  is rejected.

## 10. Phasing

1. Config surface + weaver + golden tests (§3, §4) — no enforcement yet;
   the feature is already useful because woven queries are verified.
2. Enforcement pass + opt-out annotation + diagnostics (§6).
3. `explain` coverage reporting (§6.3) and manual chapter.
4. Deferred: D3(b) ambient parameter binding; D2(a) `ON`-clause weaving;
   subquery/CTE weaving (D6).

Steps 1–2 are the security-relevant core; 3 is what makes it auditable.

Step 4 status (2026-08-02): D2(a) `ON`-clause weaving is
**implemented** (see the D2 refinement note); D3(b) is designed but
unscheduled (see the D3 note). Statement-level set-operation branches
are woven since 2026-09-29 (§13), and on PostgreSQL CTE bodies and FROM
subqueries (§14) and WHERE/HAVING subqueries of a SELECT (§15). Every
other nested position stays rejected.

## 11. Mechanical resolutions (pre-implementation reconnaissance)

Recorded per `CLAUDE.md` §"Document authority": minor mechanical
choices made directly, reflected here. Each was forced by a gap
between this doc's assumptions and the code as it exists.

### 11.1 `Relations()` does not see subqueries — new `Tree` capability

§D6 assumed `Tree.Relations()` reports relations inside subqueries and
CTE bodies. It does not: the PostgreSQL frontend walks only the
statement's own FROM/USING/target relations and emits a placeholder
`RelRef` with empty `Table` for a `RangeSubselect`. A designated table hidden in a subquery
would be *invisible*, so D6's loud rejection needs a new capability:

`dialect.Tree` gains `DeepTables() []TableRef` with
`TableRef{Name string; Loc int}` — every base-table name referenced
anywhere in the statement, including subquery and CTE bodies
(`Loc` is -1 where the parser exposes no offset, e.g. TiDB relation
nodes; the diagnostic then falls back to the query's `HeaderSpan`).
It deliberately includes references to CTE *names*: a CTE shadowing a
designated table is conservatively treated as touching it — a false
positive is a loud diagnostic with an opt-out, never a silent leak.
Extending `Tree` is compile-visible across all three frontends, which
is exactly the property we want for a soundness-relevant capability.

Each frontend's `DeepTables()`/`Relations()` must cover **every**
position a designated table can appear, including on data-modifying
statements. The SQLite facade originally read `CTEs()` from the SELECT
statement only and never walked a DML `WITH` clause or an
`UPDATE … FROM` source, so a designated table inside
`WITH x AS (SELECT … FROM t) UPDATE …` or `UPDATE … FROM t …` appeared
in neither method and was silently un-woven and un-rejected — the exact
leak D6 forbids. The facade now returns DML `WITH` CTEs and walks the
`UPDATE … FROM` source in `Relations()`, `DeepTables()`, `DerivedRels()`,
and `ColumnRefs()`, matching the PostgreSQL (protoreflect) and MySQL
(TiDB `Accept`) walks. A hidden-in-`WITH` occurrence now surfaces in
`DeepTables()` but not `Relations()`, so the per-name count goes
negative and the weaver raises `SQLETCH125` as intended; an
`UPDATE … FROM t` occurrence is a top-level relation and is scoped
normally. SQLite's `x IN t` operand is a table read as well, also when
spelled `x IN t()`: the engine ignores the empty parentheses, so
`DeepTables()` reports `t` for both and the weaver refuses both.

A walk sees only what the tree holds. For `WITH a AS (…) (WITH b AS (…)
SELECT …)` the TiDB parser puts the outer clause in the place of the
inner one, whose bodies are then in no tree, while MySQL runs the
statement. The MySQL facade refuses a statement whose text has more `WITH`
clauses than its tree (`losesWithClause`), as a parse error.

### 11.2 D2 detection uses `RelRef.NullableSide`

`RelRef.Join` describes only how the relation itself was introduced;
`RelRef.NullableSide` is the propagated answer through nested joins
(right of LEFT, left of RIGHT, either side of FULL — the nullability
analysis input). The FOR UPDATE precedent uses `Join` because it cares
about one directly-guarded LEFT JOIN; the policy check needs the
general property, so D2 rejects when the designated relation has
`NullableSide == true`.

### 11.3 `{}` substitution is restricted to bare identifiers

No identifier-quoting facility exists in `internal/dialect`, and
adding one for this feature alone is surface for little gain: aliases
and table names in real templates are bare `snake_case` identifiers.
v1 rule: the name bound to `{}` (alias if present, else table name —
`relInfo.name()`'s exact rule) must match `[A-Za-z_][A-Za-z0-9_]*`;
otherwise the query is rejected with `SQLETCH125`. Likewise a policy's
`tables:` entries must be bare lowercase identifiers (`SQLETCH303`
otherwise). Revisit only if a real schema demands quoted names.

**Case folding (security finding F7, owner decision 2026-10-21).**
The bound name is substituted *unquoted*, and PostgreSQL folds an
unquoted identifier to lower case, while its parser reports a quoted
name case-preserved. A quoted mixed-case alias `"A"` therefore became
`A.tenant_id` ≡ `a.tenant_id` — which binds to any *other* relation
aliased `a` (`FROM orders AS "A" JOIN users AS a …` scoped `users`
twice and leaked every tenant's `orders`). Decision: fail closed, keep
"no quoting facility". On a dialect that does not implement
`dialect.CaseInsensitiveIdents` (PostgreSQL), a `{}`-substituted bound
name that is not already in folded form (`name != lower(name)`, ASCII —
the bare-identifier rule already restricts it to ASCII) is
`SQLETCH125` at weave time, and enforcement never credits a conjunct
built from one (`SQLETCH124`, even for a correctly quoted hand-written
`"A".tenant_id` — the weaver can never produce it). A quoted name
already in folded form (`"a"`) is accepted. Placeholder-less predicates
are unaffected (they substitute nothing). One helper,
`policy.unquotedFoldChanges`, serves both passes. MySQL/SQLite resolve
identifiers case-insensitively and are out of this rule's scope.

### 11.4 The policy parameter's type hint

The woven `:param` flows through the ordinary machinery (it lands in
`ParamsSeq` via `emitVerbatim`, and becomes an argument of the generated
method, see D3). Its `param.type` from the config is injected into the
woven template's `TypeHints` — exactly as if the author had written
`-- @param` — but only when the query does not already hint that name.
An existing hint with the *same* type is fine (idempotent); a
*different* type is `SQLETCH125` (the query and the policy disagree
about one parameter — loud, per-query, opt-out-able). Tier 2 dialects
get their mandatory annotation this way; Tier 1 gets the normal
assert-against-oracle behavior (`SQLETCH213`).

The parameter's *role* must agree too. A policy binds one plain scalar
value, unconditionally, and D3(a) makes it a **required** argument
precisely so a caller cannot omit it and silently send the zero value.
When the query already uses the name, the weaver reuses the author's
declaration rather than overwriting it, and R9 is checked on the
unwoven template (§4.2), so nothing after weaving sees the added bind.
The weaver therefore rejects (`SQLETCH125`) a query in which the name
is already:

- an **optional** `@if-present` parameter or a presence guard — the
  woven conjunct is unconditional, so a `None` caller would bind `NULL`
  in every shape (`tenant_id = NULL`) and silently empty the result
  set: the exact "401 that reads like a wrong password" failure D3
  exists to prevent;
- a `@when` value — a control parameter typed by its literal;
- the **control** parameter of a `@choose`, `@order-by` or
  `@filter-tree` — an enum or a tree, never a SQL value;
- a `@filter-tree` `@predicate` argument — a constructor argument, not
  a value of the call;
- an `@in` list — a slice; the woven scalar placeholder would receive
  the whole list (the mix R9 rejects with `SQLETCH120` when the author
  writes it).

Only a plain value parameter of the same name is sound to share (the
D3(a) case): the policy binds the value the caller already had to
supply. The woven template marks such a parameter (`Param.PolicyBound`)
because the woven conjunct adds no occurrence to it: the nullable
derivation of design 20 judges a parameter by its occurrences, and a
policy-bound parameter stays `T` even when every author-written
occurrence writes a nullable column (`None` would compare the scoping
column to `NULL`).

One helper, `policy.policyParamRoleConflict`, serves both passes: the
weaver refuses on it, and enforcement never credits the conjuncts of
such a query (`SQLETCH124`), hand-written ones included. It keys on
scanner-populated fields (the construct items, `Param.GuardBit`,
`GuardAtoms`, per-occurrence `InFilterTree`/`InIn`), which weaving
does not change, so it does not depend on the R9 `Optional`
classification having run and answers the same for the unwoven and the
woven template.

### 11.5 Wiring: one shared weave point, not two

`pipeline.Run` and `lsp`'s `OfflineChecker.analyzeFile` today
hand-duplicate the per-query catalog-free sequence
(`CheckLexical` → `ast.Renderings` → `CheckR1`). Weaving slots between
`CheckLexical` (which must see the **unwoven** template, §4.2's R6
rule) and `ast.Renderings` (which must see the **woven** one). Rather
than duplicating the weave call too, the sequence is factored into one
shared helper in `internal/cli`, mirroring the `resolvedChecks`
discipline — extend it, don't fork it. Everything downstream of the
helper reads the woven template, so codegen picks up the woven
parameter with no changes.

### 11.6 Every spliced occurrence is parenthesized

The predicate text is trusted config (§threat model) but it is not
precedence-neutral, and the splice site is textual. Two failure modes
of splicing it bare:

- A predicate with a top-level `OR` (`{}.tenant_id = :tid OR :tid IS
  NULL`) spliced as `WHERE p OR q AND <rest>` captures the query's own
  conjuncts under the OR's right arm — leak-shaped SQL, caught only by
  the enforcement pass's depth-0-OR poison (with a misleading
  "missing conjunct" message).
- A predicate carrying a depth-0 `AND` of its own (`{}.a = :x AND
  {}.b`) AND-splits into several segments in
  the woven clause, while the enforcement matcher's wanted token
  sequence keeps its `and` — a guaranteed `SQLETCH124` on the weaver's
  own output.

Both are solved uniformly by wrapping each spliced predicate
occurrence in its own parentheses: `AND (<predicate>)` in an existing
WHERE or `ON`, `WHERE (<predicate>)` when synthesized. `(p OR q)` and
`(a AND b)` are each exactly ONE depth-0 conjunct segment with fixed
precedence. The idempotence pre-check and the enforcement matcher are
symmetric: a segment matches the predicate's normalized token sequence
bare *or* wrapped in one pair of parentheses. Consequences:

- A hand-written parenthesized copy of the predicate, and a bare
  hand-written copy of a single-conjunct predicate, still match — no
  doubling.
- A bare hand-written copy of a predicate that itself carries a
  depth-0 `AND`/`OR` can never equal one AND-split segment; the weaver
  then weaves anyway and the query carries the conjunct twice —
  documented idempotence semantics (doubling is harmless, skipping
  leaks), pinned by test.
- Woven output bytes change for every woven query; oracle entries
  re-key by rendered SQL exactly as §7 describes, and the policy
  config still never enters the cache fingerprint.

### 11.7 "OR" means every operator looser than AND

The query's OWN clause is spliced into textually too: an existing
WHERE (or D2a `ON`) receives `(<predicate>) AND <clause>` unwrapped when
the clause has no depth-0 OR, and is wrapped as `(<predicate>) AND
(<clause>)` otherwise. "OR" there must mean every boolean operator that
binds looser than AND, or the appended conjunct binds below it. MySQL
has three besides `OR` (TiDB grammar: `:=` < `pipes`/`or` < `xor` <
`and`):

- `XOR` — `WHERE a XOR b` woven unwrapped is `((tenant) AND a) XOR b`,
  which returns every tenant's `b` rows (security finding F2/F3).
- `||` — logical OR under the default `sql_mode` (without
  `PIPES_AS_CONCAT`).
- `:=` — assignment to a user variable, whose right side takes every AND
  and OR behind it. `WHERE NOT @v := 0 AND o.tenant_id = :t` is
  `NOT (@v := (0 AND o.tenant_id = :t))`, true for every row, and a
  conjunct appended to an ON that ends in `NOT @v := 0` is taken in the
  same way. MySQL also reads `0 = @v := 0 AND p` so, although the TiDB
  parser ends that assignment before the AND; any depth-0 `:=` counts.
  Inside parentheses, a CASE or a guarded fragment (which is rendered in
  parentheses) it takes nothing from outside.

All of them set the clause scanners' OR flag (`policy.looseOrOperator`, used by
the one WHERE reader `exprScan` and by `joinOn`), so they wrap, poison
idempotence matching, and are not credited by enforcement — exactly
like OR. `XOR` is recognized on every dialect, regardless of operand
position (a SQLite/PostgreSQL column named `xor` only costs a redundant
wrap), and stays clause CONTENT rather than a segment separator so the
wrap's opening parenthesis covers it even as the clause's first token.
`||` is OR-class only where the lexer profile implements
`dialect.PipesOr` (MySQL): on PostgreSQL and SQLite it is string
concatenation, binding tighter than AND, and treating it as OR would
needlessly re-wrap and defeat idempotence for ordinary `name || 'x'`
predicates. Under MySQL `PIPES_AS_CONCAT` the same treatment costs
only a redundant wrap. The MySQL lexer munches operator runs greedily
(`||-`), so any operator token containing `||` counts. The leak is
pinned by execution in `FuzzPolicyWeaveNoLeak_MySQL`'s seeds
(`mysqlLeakSeeds`) and the generator emits both operators on MySQL.

### 11.8 "Depth 0" excludes CASE … END (security finding F14)

A `CASE` expression is one operand, exactly like a parenthesized
expression. The clause readers (`exprScan` for statement and branch
WHERE clauses, `joinOn` for ON expressions) therefore track CASE
nesting at the clause's paren depth (`caseNest`): inside a CASE no
`AND` splits a segment, no `OR` sets the wrap flag, and no keyword ends
the clause. Before this, `WHERE CASE WHEN :mine THEN o.owner_id = :uid
AND o.tenant_id = :t AND o.active ELSE o.is_public END` yielded the
"top-level" segment `o.tenant_id = :t`: the weaver skipped the splice
and Enforce credited it, so `mine = false` read every tenant's public
rows.

- `CASE`/`WHEN`/`THEN`/`ELSE` are reserved on all three dialects. `END`
  is a legal bare column on MySQL and SQLite, so an `END` closes a CASE
  only in operator position (the closer always follows a complete
  value); in operand position it is a column. Dotted names (`o.end`)
  are never counted. `FROM`/`TO` (`IS DISTINCT FROM x`, `SIMILAR TO x`)
  are operand-introducing so a bare `end` there stays an operand.
- Fail-closed: an operator-position `END` with no open CASE, an arm
  keyword outside a CASE, a construct inside a CASE arm, or a CASE
  still open at clause end marks the clause unreadable
  (`clauseScan.lexOK = false`). The weaver refuses with `SQLETCH125`
  (WHERE and ON alike); Enforce credits nothing (`SQLETCH124`).
- An OR inside a CASE arm no longer triggers the wrap — correct, since
  the CASE binds as one operand; an OR after the CASE still does.
- The `AND` that belongs to a `BETWEEN` splits nothing either. MySQL and
  SQLite read `1 BETWEEN 1 AND o.tenant_id = :t` as
  `(1 BETWEEN 1 AND o.tenant_id) = :t`, so `o.tenant_id = :t` is not a
  conjunct there and is not credited.
- Pinned by `internal/policy/case_arm_conjunct_test.go` and the
  `FuzzPolicyWeaveNoLeak_*` CASE-arm seed (the generator now emits a
  hand-written scoping conjunct between two ANDs of one CASE arm, and
  `end` is a quirk column on SQLite/MySQL).

### 11.9 Token comparison and identifier case (security finding F13)

Owner decision 2026-10-21: fail closed. "Normalized" used to mean `strings.ToLower`
on every unquoted identifier. That was unsound twice over: MySQL with
`lower_case_table_names=0` (the Linux default) treats table aliases as
case-sensitive, so a hand-written `a.tenant_id` scoping `users a` was
credited to `orders A` (weaver skipped, Enforce passed, every tenant's
orders shipped); and Unicode lowering folds U+212A KELVIN SIGN to `k`,
which no dialect does. The matcher (`conjTokMatch`, shared by the
weaver's idempotence check and Enforce) now:

- folds ASCII only, on every dialect;
- on PostgreSQL (which folds unquoted identifiers itself) compares
  unquoted identifiers ASCII-case-insensitively;
- on the `dialect.CaseInsensitiveIdents` dialects (MySQL, SQLite)
  compares every unquoted identifier EXACTLY, folding only a fixed set
  of MySQL-reserved keywords (`IS`, `NULL`, `AND`, `IN`, …) and never a
  word directly after `.` (a qualified-name part is an identifier
  position even when reserved). A case-variant-only match is therefore
  ABSENT and the weaver weaves anyway — doubling is harmless, skipping
  leaks. On SQLite this costs only a redundant conjunct;
- compares quoted identifiers and every other token verbatim.

The weaver's own output carries the exact bound name, so Enforce still
credits it, and an exact-case hand-written conjunct is still credited
on all three dialects. No identifier quoting is introduced (§11.3).

### 11.10 Designation and keywords use the engine's keys

Owner decision 2026-11-17 ("fail closed for both", doc 01 identifier
comparison keys), applied to policies 2026-11-19. Two Go Unicode folds
in the policy path did not match any engine:

- **Designation** (`Policy.designates`) used `strings.EqualFold`. On
  MySQL under `lower_case_table_names=1/2` the server lowercases table
  names through utf8mb3_general_ci, so `FROM İTEMS` reads table `items`
  (verified on MySQL 8.4), but `EqualFold("İTEMS", "items")` is false:
  the read went undesignated, unwoven, and Enforce passed it — a
  silent all-tenant read on such servers. In the other direction
  EqualFold joined names no engine joins (`ITEMſ`, the Kelvin sign).
  Designation now compares the profile's "may" relation key
  (`dialect.RelationFolds`): any table name SOME configuration could
  resolve to a designated table is designated. SQLite: ASCII-only;
  PostgreSQL: identity over the facade's folded names, so a quoted
  `"Orders"` is a different table from `orders` and is no longer
  designated (previously refused by §11.3's F7 rule). The per-name
  hidden-read counts and the non-maximal overread set key on "may"
  too. The woven-statement re-parse check (§13) compares table names
  exactly — the weaver never changes them.
- **Keywords** were recognized with `strings.ToUpper`, which maps `ı`→`I`
  and `ſ`→`S`; every engine matches keywords ASCII-only (`lımıt` is an
  identifier, even as an alias). The template scanner placed a missing
  WHERE in front of `lımıt` (unparseable woven SQL), `scanSetOp` split
  a branch at a `unıon` column, and `caſe` opened a CASE nest (a false
  SQLETCH125). All keyword recognition now uses `dialect.ASCIIUpper`.
  No silent leak was found through this path: the operand-position and
  CASE tracking fail closed on every misread probed.

- **Bound-name folding** (2026-11-21): `unquotedFoldChanges` keyed on
  `strings.ToLower`, but PostgreSQL downcases unquoted identifiers over
  ASCII only (PG 16: unquoted `É` names the alias `"É"`). It now uses
  `dialect.ASCIILower`. Enforce also refuses (SQLETCH124) a non-bare
  bound name under a `{}` predicate, as the weaver already did
  (SQLETCH125): before, `"É"` on PostgreSQL was refused only by the
  ToLower accident, with the false rationale "folds to `é`", and a
  hand-written `é.tenant_id = …` was CREDITED on MySQL/SQLite while the
  weaver refused the same occurrence — the passes must agree.

Pinned by `designate_fold_test.go` and `bound_name_fold_test.go`.

### 11.11 A join-group alias hides the bound name (PostgreSQL, SQLite)

Found 2026-11-27 reviewing the §15 implementation. PostgreSQL's alias on a parenthesized
join group, `(orders o JOIN users u ON …) AS j`, hides the member names:
outside the group only `j` is referenceable. The core's WHERE (and any
ON outside the group) is outside it, so the spliced `o.tenant_id = $1`
does not reach the inner `o`:

- at the top level and in a CTE body it fails (`invalid reference to
  FROM-clause entry for table "o"`) — loud, by accident;
- in a LATERAL subquery (§14) or a correlated sublink (§15) it
  resolves to a same-named relation of the ENCLOSING query, the inner
  orders stay unscoped, and Enforce credited the conjunct — a silent
  leak (PG 17: tenant 2's rows decided the tenant-1 answer). The rule
  landed before §15, so sublink cores were covered from the start.

Rule: the PostgreSQL facade marks every relation inside an aliased
join group (`RelRef.JoinAliasHidden`; a USING alias, `JOIN … USING (k)
AS x`, hides nothing and is not marked). A designated occurrence so
marked is refused under a `{}` predicate — SQLETCH125 in Weave,
SQLETCH124 (never credited) in Enforce, through the shared
`joinAliasWhy` — at every level and whatever slot the conjunct would
take, even an ON inside the group where the name is visible: one rule
for both passes, failing closed. The top-level case now gets a
diagnostic instead of SQL that fails at run time. A predicate without
`{}` is unaffected (top level only, §14.1). MySQL cannot alias a join
group. The compliant rewrite drops the group's alias.

SQLite accepts an alias on parentheses. Around a join, `(orders o JOIN
users u ON …) AS j`, the members' names stay visible: a conjunct on `o`
reaches orders, and a second `o` in the FROM clause makes it ambiguous,
which SQLite rejects. Such a group is woven. Around one table,
`(orders AS o) AS j`, the alias replaces the table's own name, and `o`
can be another FROM item. Of nested aliases the outermost counts:
`((orders AS o) AS j) AS o` is `o` again. The SQLite facade sets
`JoinAliasHidden` for that table, unless the outermost alias is the
table's own name, so the rule above refuses it.

Pinned by `weave_joinalias_test.go`, `TestFrontend_JoinAliasHidden`,
and the devdb counterexample
`TestPolicyWeave_JoinAliasHidden_Counterexample`.

### 11.12 A column alias list renames the policy's column (PostgreSQL)

PostgreSQL accepts a column list after a table alias,
`orders AS o(x, y)`, and after the alias of a join group,
`(a JOIN b) AS j(x, y)`. The list renames the columns in order, and
columns beyond it keep their names. The predicate's column name may
therefore name another column than the one the policy means.

Rule: the PostgreSQL facade reports both forms
(`RelRef.ColumnAliases`, `RelRef.JoinColumnsRenamed`), and a designated
occurrence that has either is refused — SQLETCH125 in Weave, SQLETCH124
(never credited) in Enforce, through the shared `columnAliasWhy` — at
every level and slot: the statement, a join's ON, a set-operation branch,
a CTE body, a FROM subquery, a sublink, `UPDATE … FROM` and
`DELETE … USING`.

- A list that keeps the policy's column is refused too. Which column a
  position names is catalog knowledge, and neither pass reads the catalog.
- A predicate without `{}` is refused too: its bare column name goes
  through the same list.
- A list on anything else is accepted: an undesignated table, a derived
  table, a CTE definition (`WITH c(x, y) AS (…)`), a CTE reference, a table
  function. A designated table read inside a derived table or CTE body
  is scoped in that body, where its own column names apply; the outer
  list renames only the body's output. The one exception is a reference
  to a CTE that has a designated table's name: such a reference counts as
  touching the table, so a list on it is refused.
- An occurrence the policy does not cover for the statement kind, or that
  the query opts out of, is not affected.

The compliant rewrite drops the list and renames the columns in the
select list: `SELECT o.id AS order_id FROM orders AS o`. Around a join
group it drops the group's whole alias, because an alias without a list
is refused by §11.11.

The MySQL and SQLite parsers accept such a list on no table and no join
group.

Pinned by `weave_columnalias_test.go`, `TestFrontend_ColumnAliases`,
`TestPolicyWeave_ColumnAlias_*` on a real server, and the
`columnListSeeds` of `FuzzPolicyWeaveNoLeak_Postgres`.

### 11.13 Square brackets and braces nest like parentheses

"Depth 0" in every clause scanner (`whereClause`, `joinOn`, the
set-operation scan) counts three kinds of brackets, through the one
function `nesting`:

| Brackets | Where they occur |
|---|---|
| `(` `)` | every dialect |
| `[` `]` | PostgreSQL: `ARRAY[…]`, subscripts and slices |
| `{` `}` | MySQL: the ODBC escape `{name expr}` |

A comma, AND, OR or clause keyword between such brackets belongs to the
bracketed expression. It neither ends a join's ON, nor splits the
clause's conjuncts, nor asks for the OR wrap. The woven conjunct is
therefore placed outside the brackets, and policy text written inside
them is not credited: Weave weaves the query and Enforce reports
SQLETCH124.

A closing bracket without an opening one inside an ON makes the ON
unreadable (SQLETCH125/124). SQLite's `[name]` is a quoted identifier
to its lexer and is never a bracket here.

Pinned by `bracket_nesting_test.go` and, on real servers,
`TestPolicyWeaveNoLeak_Brackets_Postgres` and
`TestPolicyWeaveNoLeak_Braces_MySQL`.

### 11.14 `@in` is an operator, not a conjunct boundary

A construct in a conjunct slot brings its own `AND`, so the WHERE reader
(`exprScan`) ends the conjunct before it. `@in(:param)` is an infix
operator: the text before it is its left operand, and the text after it
(`IS NOT TRUE`, `= …`) continues the same expression. The reader keeps
all of it in one segment, with a token for the construct that matches
nothing. In `(o.tenant_id = :tenant_id) @in(:flags)` the policy text is
therefore not credited: a list that holds `0` selects the rows of every
other tenant. Weave weaves the query and Enforce reports SQLETCH124.
A conjunct of its own beside an `@in` one stays credited.

Pinned by `in_operand_conjunct_test.go` and, by execution on SQLite and
MySQL, by the `@in` entries of `ineffectiveConjuncts`
(`TestPolicyWeaveNoLeak_Statements_*`).

### 11.15 A keyword that is part of a name ends no clause

The clause scanners end a WHERE or ON at a reserved clause word. Such a
word is not a keyword in three places, and a scan that stops there does
not see an OR behind it:

| Form | Dialect | Rule |
|---|---|---|
| `@limit`, `@a.order`, `@@session.x` | MySQL | The lexer returns the variable with its name as one token (`dialect.KindVariable`). |
| `group.status` | MySQL | A word directly before a dot is a qualifier (`qualifies`). With white space before the dot the server reads a keyword. The dot of a number (`OR.5` on PostgreSQL and SQLite) does not count. |
| `f(…) WITHIN GROUP (…)` | PostgreSQL | GROUP between WITHIN and `(` belongs to the aggregate (`withinGroup`). GROUP BY after a column named `within` ends the clause. PostgreSQL accepts one in the WHERE of a sublink in a HAVING, over the outer query's columns. |

Pinned by `keyword_name_test.go` and, by execution, by the entries for
these forms in `hiddenReadsMySQL` and `hiddenReadsPostgres`
(`TestPolicyWeaveNoLeak_Statements_*`).

### 11.16 A word after AS is a label, not a clause keyword

PostgreSQL accepts every reserved word as an output label:
`SELECT o.id AS where, …`. A reader that takes the label for the clause
keyword reads the rest of the select or RETURNING list as the WHERE, and
policy text between two ANDs there would be credited although it filters
nothing. `dialect.NameAfterAS` is the one test of this. The template
scanner's clause tracking, `whereClause` and the set-operation scan
(statement cores, CTE bodies, FROM subqueries, sublinks) use it; the last
one also for the labels `from`, `union` and `group`. `AS` itself is a
name after a dot (`o.as`) and after another AS (`o.id AS as`), and the
word behind it is a keyword again.

Pinned by `label_keyword_test.go` and, by execution, by the label entries
of `hiddenReadsPostgres` (`TestPolicyWeaveNoLeak_Statements_Postgres`).

### 11.17 A join word ends an ON only where a join follows

PostgreSQL accepts LEFT, RIGHT, FULL, INNER, CROSS and NATURAL as
function names, and SET as a column name. The operand position does not
always tell such a name from the keyword: the reader does not know every
form that expects an operand (`x AT TIME ZONE left(…)`, `BETWEEN
SYMMETRIC right(…)`, `x OPERATOR(s.=) left(…)`). A scan that ends the ON
there does not see an OR behind it.

- A join modifier ends the ON only if another word of a join
  introduction follows it (`startsJoin`): `LEFT JOIN`, `FULL OUTER JOIN`,
  `NATURAL LEFT JOIN`. Otherwise it is part of the expression. If a join
  was missed that way, its JOIN makes the ON unreadable.
- SET ends the ON only where the dialect reserves it. It follows an ON in
  MySQL's multi-table UPDATE alone.

Pinned by `join_word_call_test.go` and, by execution, by the entries for
these forms in `hiddenReadsPostgres`.

### 11.18 An AND inside an INTERVAL's quantity is no conjunct boundary

MySQL takes a whole expression between INTERVAL and its unit:
`t < NOW() - INTERVAL 1 AND o.tenant_id = :t AND 1 DAY` is one
comparison, and the tenant comparison in it scopes nothing. The clause
readers count the INTERVALs whose unit has not been read yet
(`segCollector.intervals`; the units come from
`dialect.IntervalQuantity`, which only the MySQL profile implements). An
AND read while one is open sets the OR flag of §11.7: nothing in the
clause is credited and it is wrapped when it is woven. An interval that is
wrongly counted as open, such as MySQL's function `INTERVAL(a, b, c)`,
costs a redundant conjunct. An ON that ends with an INTERVAL or BETWEEN
open is wrapped too, because the conjunct woven behind it would read as a
part of that form.

A unit closes the interval only in operator position: in `INTERVAL day
DAY` the first word is a column.

Pinned by `interval_quantity_test.go` and, by execution, by the INTERVAL
entries of `hiddenReadsMySQL`.

### 11.19 Text behind a clause construct that can emit nothing

A `@choose` over whole ORDER BY/GROUP BY clauses and an `@order-by` end
the WHERE, like the keyword they emit. If one can emit nothing (an empty
`@default`, an `@order-by` without one), the text behind it follows the
WHERE expression in that shape: the `OR TRUE` in
`WHERE o.paid @order-by(sort) … @end OR TRUE` belongs to the sort key in
one shape and to the WHERE in the other. Parentheses cannot scope both.
The WHERE reader therefore requires that the next token behind such a
construct ends a WHERE (a clause keyword, LOCK, a further clause
construct, `;`, or the end of the statement or branch). Otherwise the
clause is unreadable: Weave refuses the query (SQLETCH125) and Enforce
credits nothing (SQLETCH124). The same holds for a statement or branch
without a WHERE, since the one that weaving adds stands in front of the
construct. Behind a construct that always emits its
clause, text such as `, o.k` stays legal. The ON reader applies the same
rule to every construct (`onEndsBefore`). The template scanner refuses text
behind an `@order-by` or an omissible `@choose` before (SQLETCH008); the
readers do not rely on it.

Pinned by `omissible_clause_test.go` and, by execution, by the last
entries of `constructCases`.

### 11.20 An `@in` in an ON makes the ON unreadable

The template scanner accepts `@in` in a WHERE or HAVING only. It follows
the clauses by keyword, so the ON reader does not rely on it: an `@in`
that stands in an ON all the same is part of the expression (§11.14), not
its end. A conjunct woven in front of it would become its left operand,
`… AND o.v AND (o.tenant_id = ?) IN (…)`, and a list that holds `0`
would select every other tenant's rows. The ON is unreadable then: Weave refuses
the query (SQLETCH125) and Enforce credits nothing (SQLETCH124).

Pinned by `TestInOperandConjunct_On`.

### 11.21 A predicate may end in a line comment

A predicate is spliced as `(predicate)` into a line of the query. When
its last token is a line comment (`-- …`, `# …` on MySQL), the weaver
writes a newline before the closing parenthesis
(`dialect.CloseLineComment`, which construct bodies use too), so the
comment ends with the predicate. Otherwise it would take in the
parenthesis and the rest of the template's line, and the engine would run
another statement than the one Enforce reads.

Pinned by `TestPolicyWeaveNoLeak_PredicateComment_*`, by execution on
every dialect.

### 11.22 `{}` in a literal is text

`Policy.bind` substitutes `{}` everywhere except in string literals.
PostgreSQL writes an empty array or jsonb object as `'{}'`, and
`{}.tags <> '{}'` must not compare with the relation's name. In a quoted
identifier `{}` is the placeholder (`"{}".tenant_id`). A predicate whose
only `{}` stands in a literal counts as one without a placeholder (§D2's
carve-out, §14.1). A `{}` in a comment is substituted and counts: it keeps
the conjunct in the `ON` clause of an outer join.
Validate, Weave and Enforce all take the bound text from `bind`.

### 11.23 No engine placeholder in a predicate

Validate refuses an engine placeholder in a predicate (`$1`, `?`, and
SQLite's `?1`, `$x`, `@x`, `:1`) with `SQLETCH303`. It would be numbered
together with the query's own binds: in `h.tenant_id = $1 AND h.id > $1`
the caller's `after` value selects the tenant. MySQL's `@x` is a session
variable, no placeholder, and stays legal. The scanner refuses the same
tokens in a template (`KindPositionalParam`).

### 11.24 Relation locations on MySQL

A null-extended occurrence is scoped in the `ON` that the weaver finds
from the occurrence's place in the text. The TiDB parser gives relations
no offsets, so the MySQL facade reads them from the token stream
(`mysql/locate.go`). A location at another word spelled like the table
would put the conjunct into an `ON` that does not scope the table, and
Enforce, which starts from the same location, would credit it. So the
facade assigns locations only when two readings agree:

1. The text is read as MySQL's `table_references`: table names with
   qualifier and alias, derived tables, groups, the ODBC join
   `{ OJ … }`, and after a name its partitions and index hints. A word
   that is part of a name (`m.from`, `group.id`, `@from`) or quoted is no
   keyword. A derived table can start with further parentheses
   (`((SELECT …) UNION …) AS d`) and is skipped whole. In a set
   operation, the `FROM` of every operand is read, and the name in an
   operand `TABLE t`.
2. The result must hold the same table references as the tree: as many of
   them, each with the same qualifier, name and alias. The order is the
   same too, except below a parenthesized `RIGHT JOIN` that TiDB turned
   into a `LEFT JOIN` with swapped operands; there each relation is
   matched by its qualifier, name and alias, which must be unique.

When they do not agree, no relation of the statement has a location. The
weaver then refuses a null-extended occurrence (`SQLETCH125`), Enforce
does not credit one (`SQLETCH124`), and R1 refuses a guarded join.

Pinned by `locate_refs_test.go` (random table references whose writer
records where each name stands), `mysql_relation_location_test.go` and,
by execution, entries of `hiddenReadsMySQL`.

### 11.25 Column names that start with a digit (MySQL)

MySQL reads `o.1limit` as the column `1limit`. The lexer returns it as one
name (design 01 §1), so the digits do not split off a clause word, a
`CASE` or an `OR` that the clause scanners would act on, and a reserved
word before the dot (`group.1`) is a qualifier (§11.15). Pinned by
`keyword_name_test.go`, `TestMySQLLexer_DigitNameMatchesServer` and, by
execution, by the entries for these names in `hiddenReadsMySQL`.

### 11.26 A virtual table read in function form (SQLite)

SQLite passes the arguments of `docs(…)` to the hidden columns of the
virtual table `docs`: with FTS5, `FROM docs(:q)` is
`FROM docs WHERE docs MATCH :q`, and `x IN docs(:q)` reads the same rows.
The text does not tell such a name from a table-valued function
(`json_each`), and the parser classifies both as a function.

`DeepTables()` therefore reports every name in function form, marked
`TableRef.Call`, and `Relations()` keeps it as an opaque source. A
designated name is a hidden read and is refused with `SQLETCH125`; a
function carries no designated name and stays accepted. The form that can
be woven is `FROM docs WHERE docs MATCH :q`.

The record of what a view reads (§16.2) holds such a name only where the
catalog has a relation of that name. SQLite catalogs with views state
version 2 of that record; version 1 has no name in function form.

The policy predicate itself may call a table-valued function
(`{}.tenant_id IN (SELECT j.value FROM json_each(:ids) AS j)`). Only the
engine's own functions that read no relation are accepted
(`dialect.TableFunctions`: `json_each`, `json_tree`, `jsonb_each`,
`jsonb_tree`, `generate_series`, without a schema name). Any other name in
function form can be a virtual table's and is `SQLETCH303`. SQLite reads
a relation of the schema before a function of the same name, so the run
compares the called names with the snapshot too
(`policy.ShadowedTableFunctions`, `SQLETCH303`).

Pinned by `policy_fts5_test.go` (executed on the bundled engine) and
`tvf_source_test.go`.

### 11.27 A MERGE table returns its members' rows (MySQL)

A MySQL table with `ENGINE=MERGE` stores nothing: a read returns the rows
of the MyISAM tables in its `UNION` list, and an UPDATE or DELETE changes
them. With `orders_2025` designated, `SELECT … FROM all_orders` would
return its rows with no conjunct.

The MySQL snapshot records each member as inheriting from the MERGE table
(`cache.Catalog.Inherits`), and the rule of §17.1 refuses the query with
`SQLETCH134`: a MERGE table over a designated member, a member of a
designated MERGE table, and two MERGE tables that share a member, each
also through a view. The member list is read from `SHOW CREATE TABLE`; no
`information_schema` table holds it. The text is read by tokens, since a
name can hold a line break. A list that cannot be read fails the
snapshot. A MERGE table the server itself cannot open (ER_WRONG_MRG_TABLE)
is left out, because no statement can read it.

A MySQL catalog without the current relations record (§17.2) can hold a
MERGE table whose members it does not name, so every undesignated name is
refused on it, and every designated one, which can be a MERGE table that
gives a column another name.

MySQL maps the columns of a MERGE table to a member's by position and
compares only how they are stored. With a member `(tenant_id, account_id)`
and a MERGE table `(account_id, tenant_id)`, `tenant_id = 1` on the MERGE
table selects the rows of account 1, whatever their tenant, so a conjunct
on a designated MERGE table scopes nothing. A query on a designated MERGE
table, or on a designated view over one, is therefore refused with
`SQLETCH134` unless the MERGE table and every member have the same number
of columns with the same names, types and collations in the same order
(`policy.mergeColumns`). Names are compared as the server does
(`dialect.ColumnFold`).

The type matters because the server opens a MERGE table over a member whose
bytes mean something else. Where the member has `ENUM('a','b')` and the MERGE
table `ENUM('b','a')`, `tenant_id = 'a'` on the MERGE table selects the
member's rows of `'b'`. The order of `SET` labels, `BIGINT` against `BIGINT
UNSIGNED` or `DOUBLE`, and `INT` against `BINARY(4)` act alike. With
`utf8mb4_bin` in the member and a case-insensitive collation in the MERGE
table, `'a'` also selects the rows of `'A'`. The declared types are compared
as `information_schema` prints them, so a harmless difference is refused too.
They do not state the character set or the collation: the snapshot records
the collation, which names the character set too, for the columns of a MERGE
table and its members (`cache.Column.Collation`). A schema without MERGE
tables records none.

The whole list counts, not the columns of the predicate alone: the
predicate is SQL text, and a view can give a column another name. What the
snapshot does not show is refused too: a member of another database, a
column the account has no right on, and a designated view of unknown reads
in a schema with such a MERGE table. A hidden column leaves a gap in the
positions, or, at the end of the list, a visible list shorter than the one
`SHOW CREATE TABLE` prints for the MERGE table
(`cache.Table.ColumnsHidden`). The server opens no MERGE table whose member
has another number of columns, so a complete list of the MERGE table and
one of the same length for the member are both complete. A query on a
member is not affected.

Nullability does not read this record. MySQL opens no MERGE table with a
member that allows NULL in a column the MERGE table declares `NOT NULL`,
so a `NOT NULL` of the MERGE table holds for the members' rows too.

The native catalog builder refuses such a table in the schema files
(`SQLETCH215`): it accepts only the engines that store their own rows, and
no `UNION` or `CONNECTION` option.

Pinned by `merge_table_test.go`, `enforce_merge_test.go` and, on a real
server, `TestMySQLPolicyMergeTableCLI`, `TestMySQLPolicyMergeTableColumns`,
`TestMySQLPolicyMergeTableTypes` and `TestMySQLMergeTableHiddenColumns`.
The relation model (testing.md §7.5) draws the order of the columns too.

### 11.28 A virtual table over another table (SQLite)

An FTS5 table with external content stores an index alone: with
`CREATE VIRTUAL TABLE docs USING fts5(body, content='notes',
content_rowid='id')`, a read of `docs` returns the rows of `notes`. An
`fts5vocab` table returns the words of an FTS5 table, and the shadow tables
in which a virtual table keeps its data (`docs_data`, `docs_content`) hold
the text or its index.

The SQLite snapshot records for each of these tables what it reads
(`cache.Table.Reads`, as for a view, closed over views and over each other):
for a virtual table the relations its stored `CREATE VIRTUAL TABLE`
statement names, for a shadow table its virtual table. Only the modules
`fts5` and `fts5vocab` are known. Another module, an option that is not
written with its full name (FTS5 takes `c=notes` for `content=notes`), a
comment or a U+FEFF among the arguments and a content table outside the
snapshot make the table unknown (`ReadsUnknown`), and so does a kind of
relation that `PRAGMA table_list` does not report as a table, view, virtual
or shadow table. The snapshot uses PRAGMA statements alone: in a query, a
table of the schema named `pragma_table_list` hides the table-valued form.

A query that reads such a table over a designated one, or an unknown one,
is refused with `SQLETCH134`, unless the policy designates the table it
names. One form is accepted, because the policy scopes it:

```sql
SELECT n.id, d.body
FROM docs AS d JOIN notes AS n ON n.id = d.rowid
WHERE d.body MATCH :q
```

Each row of `docs` is the row of `notes` with the same rowid, and `notes`
carries the conjunct. The snapshot records the content table and the
columns that hold its rowid (`cache.Table.ContentRowid`): the `INTEGER
PRIMARY KEY` column, and `rowid` unless a column has that name. It does so
only when the content is an ordinary table and `content_rowid` names such a
column. `policy.contentJoined` accepts the read when all of this holds:

- The statement is a SELECT without a set operation, a CTE or an outer
  join, and its FROM clause names every relation the statement reads, each
  under a name of its own.
- It reads the virtual table once, and that table is not named `rowid`: FTS5
  adds a hidden column of the table's own name, which hides the rowid.
- One whole conjunct of its WHERE clause or of an ON clause is the equality
  of the two rowids (`dialect.ColumnEqualities`), in every shape that holds
  the virtual table.

Everything else is refused, `n.id IN (SELECT d.rowid FROM docs …)`
included. What FTS5 computes over the whole index (`bm25`, the `rank`
column) depends on the rows of every tenant, as it does for a designated
FTS5 table.

Pinned by `virtual_table_test.go` and `TestPolicy_SQLiteFTS5Content`, whose
answers the engine judges (with and without the rows of another tenant), and
`TestPolicy_SQLiteFTS5RowidNames`.

### 11.29 A constraint that deletes the colliding row (SQLite)

A SQLite table can say how a violated UNIQUE or PRIMARY KEY constraint is
resolved. With `slug TEXT UNIQUE ON CONFLICT REPLACE`, a plain INSERT or
UPDATE deletes the row it collides with, like `INSERT OR REPLACE` (§5), and
no conjunct reaches that row.

The snapshot records per table whether such a constraint exists
(`cache.Table.ConflictReplace`), from the stored `CREATE TABLE` statement.
Shadow tables are read too: the engine gives that type to a user's own table
whose name fits, such as `f_content` beside a contentless FTS5 table `f`.
A statement without the words `CONFLICT REPLACE` has none. Unknown
(`ConflictUnknown`), and treated as having one, is a statement that has them
and that the SQLite frontend cannot parse, one that the lexer cannot read,
and one with a symbol after `CONFLICT` that the lexer does not know. `NOT NULL ON CONFLICT REPLACE` puts the
default in place of a NULL and deletes nothing.

`policy.constraintReplaces` refuses the statement with `SQLETCH125` when it
writes such a table, the policy designates the table and covers `update` or
`delete` (`conflictArm.governedBy`), and the statement leaves a collision to
the constraint (`dialect.ConstraintConflicts`). It does not when it has an
`OR` clause (`OR REPLACE` is refused by §5) or `ON CONFLICT DO NOTHING`
without a target. `ON CONFLICT (id) DO NOTHING` covers that key alone. The
weaver has no catalog, so the check runs in `EnforceWithCatalog`. A catalog
of an older relations version (§17.2) did not look: every such statement on
a designated table is refused until `generate` takes the snapshot again.

Pinned by `conflict_constraint_test.go` and
`TestPolicy_SQLiteConstraintReplace` (`_ShadowTable`), where the engine shows
for every case whether the other tenant's row is deleted.

## 12. Mandatory acknowledgment (`require_annotation`)

**Status: settled 2026-09-16 (D7).** §6.2 made *disabling* a policy
explicit; enabling it stayed implicit. This section makes both sides
explicit, under a per-policy configuration key.

### 12.1 The asymmetry being closed

Today a query that touches a designated table is scoped by writing
nothing at all, and exempted by writing `-- @policy-optout`. That is
the right default — §1.1's inversion depends on it — but it means the
template file is silent about the most security-relevant fact about
the query. A reviewer reading `audit.sql` cannot tell a scoped query
from an unscoped one without holding `sqletch.yaml` in the other hand
and re-deriving the weaver's applicability rule. §1.6 offers `explain`
as the audit surface; this section brings the same information into
the artifact review actually looks at, the diff.

```yaml
policies:
  - name: tenant_scope
    tables: [orders, audit_logs]
    predicate: "{}.tenant_id = :tenant_id"
    require_annotation: true
```

With that key set, every query the policy applies to must carry one of
the two annotations:

```sql
-- name: CountAuditLogs :one
-- @policy-apply: tenant_scope
SELECT count(*) AS total FROM audit_logs;

-- name: AllAuditActions :many
-- @policy-optout: tenant_scope (ops dashboard; aggregates across tenants)
SELECT a.action, count(*) FROM audit_logs AS a GROUP BY a.action;
```

A query with neither is `SQLETCH127`.

### 12.2 The annotation is an acknowledgment, never a switch

`-- @policy-apply` changes **nothing** about what is woven. Weaving is
decided by the policy's table set and statement kinds exactly as
before, whether or not the annotation is present and whether or not
`require_annotation` is set. The annotation's only effect is to
satisfy the requirement.

This is load-bearing and deliberately narrow. Making the annotation
*enable* weaving would invert §1.1: a query added next month would be
unscoped until someone remembered to annotate it, which is precisely
the failure mode this feature exists to remove. The requirement is
therefore expressed as "absence is an error", not as "presence is
required for scoping" — the query is scoped either way, and the
compiler refuses to proceed until the author has said so out loud.

Consequence worth stating: `require_annotation` buys review
legibility, not a soundness property. The soundness argument of §6 is
unchanged and does not depend on this key.

### 12.3 Scope of the requirement

The requirement fires on exactly the predicate that already decides
whether an opt-out is legitimate — `analyzeApplicability(...).active`,
plus the non-maximal overread set (`designatedOverread`). That is not
a convenience: it is what makes the two annotations exhaustive. If the
requirement used a wider predicate than SQLETCH126 uses, a query could
be obliged to annotate and simultaneously forbidden from doing so.

Per policy, not per query: three policies applying to one query need
three annotations, the same granularity opt-out already has. A policy
without `require_annotation` never contributes an obligation.

### 12.4 Symmetry with SQLETCH126

`-- @policy-apply` is subject to the same sanity rules as
`-- @policy-optout`, and shares its code:

- naming an unknown policy is `SQLETCH126`;
- naming a policy that does not apply to the query is `SQLETCH126`;
- carrying both `@policy-apply` and `@policy-optout` for one policy is
  `SQLETCH126` — the query cannot be both acknowledged and exempt, and
  silently preferring one would make the annotation pair unreviewable.

The reason is the one §6.2 gives for opt-outs: renaming a policy must
never silently disarm the annotations that mention it. An
acknowledgment left behind by a rename is exactly as misleading as an
opt-out left behind by one — it tells a reviewer the query is scoped
by a policy that no longer exists.

Like `@policy-optout`, the annotation admits an optional trailing
`(reason)`. It is optional here because an acknowledgment carries no
exemption: "this query is scoped" needs no justification, while "this
query is not" does.

### 12.5 Where the check runs

In the weaver (`policy.Weave`, via `cli.scanChecks`), not in
`policy.Enforce`.

The obligation is a function of the policy set and the statement's
relation list, both of which the weaver already has in hand at the
point where it decides applicability — `apply()` computes
`a.active` and immediately afterwards consults `optOutFor`. No
catalog is involved, so placing it here means the LSP reports a
missing annotation on a cold cache, like every other lexical and
structural diagnostic, instead of only when the committed cache holds
every rendering of the query.

The SQLETCH126 extensions of §12.4 stay in `Enforce`, beside the
opt-out sanity checks they generalize: those exist to survive a weaver
regression, and re-deriving them independently is the whole point.

**Known interaction from that split.** A stale `-- @policy-apply` left
behind by a rename, on a policy that also sets `require_annotation`,
surfaces as SQLETCH127 rather than SQLETCH126: the weave-time error
stops the pipeline before `Enforce` runs. The author is not left
stuck — 127's hint spells the current policy name — but the fix takes
two rounds, the second reporting the dead annotation. Accepted rather
than fixed: validating annotation names in the weaver too would put
the policy-name table in two passes that must then agree, which is the
coupling `Enforce` exists to avoid.

### 12.6 The config-dependence carve-out

CLAUDE.md and §4.2 record a rule this section breaks: *template
validity must not depend on configuration*. R6's anchor check runs on
the unwoven template precisely so that adding a policy cannot change
whether a template compiles.

The rule is kept for its reason rather than its letter. R6's hazard is
a config change **silently making an invalid template valid** — the
author's anchor obligation quietly discharged by a conjunct they did
not write, so a template that reads as broken compiles anyway.
`require_annotation` runs the other way: it makes a valid template
invalid, loudly, with a diagnostic naming the annotation to add and
the policy that demands it. That is the same direction as
`overrides` naming a column the query does not project (SQLETCH312) or
a `queries:` pattern matching nothing (SQLETCH316) — configuration
stating a requirement the sources must then meet.

Stated as the narrower invariant that survives: **no configuration
may make a template compile that would not compile without it.**
Weaving satisfies it because R6 runs unwoven; `require_annotation`
satisfies it because it only ever subtracts.

### 12.7 Rollout

The key is a plain `bool` with no warning tier (owner decision
2026-09-16). Turning it on fails every touching query at once, which
is the intended shape of the change: the annotations are the work, and
a warning tier would leave a codebase indefinitely half-annotated
while reading as compliant. `sqletch explain` already lists, per
query, which policies apply — that is the worklist, and it is
available before the key is set.

### 12.8 Cache impact

The annotation is a comment and stays in the skeleton verbatim, like
every other directive (§11.1), so adding one to a query changes its
rendered SQL and re-keys that query's oracle entries — the ordinary
§7 behavior for any template edit. The config key itself never enters
the fingerprint, consistent with the rest of `policies:`.

## 13. Set-operation branch weaving

**Status: IMPLEMENTED (2026-09-29, owner decision "A" of the D6
follow-up).** D6 rejected every designated read outside the statement's
own FROM, set-operation branches included. This section lifts that
rejection for **statement-level set operations only**; `INSERT …
SELECT` stays `SQLETCH125` as D6 settled, and so do subqueries and CTE
bodies except where §14 and §15 lift it.

### 13.1 Semantics — every branch is a top-level statement

A policy means "every read of a designated table sees only in-scope
rows". A leaf `SELECT` core of `UNION`/`INTERSECT`/`EXCEPT` is an
ordinary statement with its own FROM and WHERE slot, so it is scoped
exactly as §4 scopes a top-level statement: a WHERE conjunct per
designated occurrence (D1), an `ON` conjunct for a null-extended
occurrence (D2a), idempotence and OR-wrapping per branch WHERE, and a
`{}`-less predicate as one conjunct per *branch* that reads a
designated table. Scoping the operands, rather than the set
operation's result, is the only placement that respects the meaning:
an `EXCEPT`'s right operand is read — the rows it removes must be the
tenant's — and filtering the result could not scope it. `INTERSECT`
and `EXCEPT` therefore need no special case.

Set-level clauses (`WITH`, `ORDER BY`, `LIMIT` of the whole operation)
belong to no branch. A designated read there is a subquery or CTE read
(rejected, except in a CTE body that §14 covers);
the Relations/DeepTables count comparison already
catches it because the branch sub-facades exclude those clauses. An
operand without a WHERE slot (`TABLE t`, `VALUES`) that reads a
designated table is rejected.

### 13.2 Two independent views of the branch structure

Placement needs template offsets, and the parser alone cannot supply
them (PostgreSQL SelectStmt nodes carry no location; TiDB relation
nodes none at all). So the branch structure is derived twice:

1. **AST** — `dialect.Tree.SetOpBranches()` (new facade capability,
   compile-visible across all three frontends): the leaf cores in
   document order, nested/parenthesized operands flattened, each a
   sub-facade whose `Relations()` are that core's own relations with
   locations in the original SQL. PostgreSQL walks `larg`/`rarg`;
   SQLite follows the `Compound` chain and strips the set-level
   clauses rqlite hangs on the first core; MySQL flattens
   `SetOprSelectList` and locates every branch's relations in one
   lexical pass that treats a paren in set-operation operand position
   as transparent (a quantified `> ALL (SELECT …)` is not in operand
   position).
2. **Lexical** — `policy.scanSetOp`: a small recursive descent over
   the template's token stream (`query := [WITH …] operand {setop
   [ALL|DISTINCT] operand} tail`, `operand := '(' query ')' | core`)
   recording, per core, its lead keyword, its WHERE clause (via the
   same `exprScan` state machine `whereClause` uses — one WHERE reader
   for statements and branches), and its insertion points (after
   `WHERE`; before the first post-WHERE clause keyword; at the core's
   end). It also maps every original token offset to its core.
   Set operators are reserved in every dialect, so only a dotted
   `t.union` needs excluding; anything off the modeled shape is
   `ok=false`.

The weaver requires the two to agree before it inserts anything: the
same number of branches, and every designated occurrence's name token
lying in the lexical core of the index the parser assigned it. After
splicing it re-parses the woven maximal rendering and requires the
same branches with the same relations. Any disagreement is
`SQLETCH125` — a mis-split can be loud, never a conjunct in the wrong
branch.

### 13.3 Enforcement

`Enforce` credits a designated occurrence only with a conjunct in its
**own** branch's WHERE (or its own join's ON), found through the
lexical split and attributed through the parser's branch index — the
same two-view agreement, re-derived from the woven template. A
conjunct in one branch never vouches for another.

### 13.4 The pre-§13 SQLite leak this closes

SQLite's whole-statement `Relations()` of a compound SELECT is the
FIRST core's. The weaver therefore treated a designated table in the
first branch as a plain top-level occurrence and spliced its conjunct
at the scanner's `WhereKwEnd` — the statement's first WHERE keyword,
which belongs to a LATER branch when the first has none. With both
branches aliasing `o` and the later table carrying the scoping column,
the result was valid SQL scoping the wrong table, and `Enforce`
(reading the same first WHERE) passed it: a silent all-tenant read,
confirmed against the real engine (tenant 1 received tenant 2's rows).
PostgreSQL and MySQL were unaffected (their whole-statement
`Relations()` is empty for a set operation, so D6 refused). The
branch path replaces the whole-statement path for every set operation;
`TestWeave_SQLite_CompoundBranchLeakRegression` and the devdb
`TestSQLitePolicySetOpWeaving`/`…LeakedShapeRejected` pin it.

### 13.5 Tests

Facade conformance (`dialecttest.CheckSetOpBranches`, all three
dialects); `scanSetOp` unit tests; golden woven renderings incl.
parenthesized operands with their own LIMIT, nested operands, per-branch
OR-wrap and idempotence, ON-weave inside a branch, `{}`-less
predicates; the refusals (subquery in a branch, statement-level CTE,
set-level ORDER BY subquery, `TABLE` operand, guarded join, USING);
per-branch enforcement incl. the wrong-branch alias shape; the offline
pipeline (R1 on the woven statement, PostgreSQL and SQLite); and
row-level devdb proofs on real PostgreSQL (UNION ALL, parenthesized
first/last-row operands, an EXCEPT whose tenant-1 answer is empty) and
real SQLite (the §13.4 shape, every-branch, EXCEPT).

### 13.6 MySQL

MySQL maps a top-level set operation to `StmtOther`, so R1 rejects it
(`SQLETCH103`) before weaving matters, and the nullability soundness
suite relies on that. `SetOpBranches` is implemented and tested for
MySQL, but admitting MySQL set operations is a separate decision
(nullability attribution, the native oracle), pinned by
`TestFrontend_SetOperationIsNotADMLKind`.

## 14. Nested-core weaving (CTE bodies and FROM subqueries)

**Status: IMPLEMENTED (2026-11-20, owner decision on the D6
follow-up: scope "CTE and FROM subqueries", PostgreSQL only).** §13
lifted D6 for statement-level set-operation branches. This section
lifts it for two more positions, on PostgreSQL:

- the body of a **non-recursive** `WITH` list entry whose body is a
  query (`SELECT`, a set operation, a parenthesized query), and
- a **FROM-position subquery** (`FROM (SELECT …) AS d`, `JOIN (…) d
  ON …`, `LATERAL (…)`),

recursively: a CTE body or derived table inside either of those is
itself eligible, and a set operation inside one is split into its
leaf cores exactly as §13 does. Everything else D6 rejected stays
`SQLETCH125`:

- subqueries in the SELECT list, `ORDER BY`, … of any core — such a
  sublink is not walked, so a designated table there is still a hidden
  read (§15 covers the ones in `WHERE` and `HAVING`);
- every body of a `WITH RECURSIVE` list (the flag covers the whole
  list in PostgreSQL; a recursive term reads its own output, and
  scoping it is left to a later decision);
- data-modifying CTE bodies (F9, unchanged);
- `INSERT … SELECT` bodies (unchanged);
- MySQL and SQLite: their facades report no nested cores, so a nested
  designated read stays hidden and refused (the capability exists in
  all three so that enabling them is a compile-visible change).

### 14.1 Semantics — every eligible core is a statement

The §13.1 argument carries over unchanged: a policy means "every read
of a designated table sees only in-scope rows", and a leaf `SELECT`
core with its own FROM and WHERE slot is scoped where it reads. A CTE
body or derived table is such a core. Scoping it at its own WHERE is
the only placement that respects the meaning: the outer statement may
aggregate, join, or anti-join the nested rows, and only a filter at
the read site makes each of those operate on in-scope rows. This is
also what PostgreSQL's row-level security does — it scopes every
reference to the table, whatever its depth.

An occurrence on the null-extended side of an outer join *inside* a
nested core is woven into that join's ON clause (D2a), located by the
same forward scan from the relation's template offset; a derived
table that is itself on a null-extended side of the OUTER statement
needs nothing extra — the conjunct inside it removes out-of-scope rows
before the outer join null-extends the group, exactly the
inner-join-group equivalence §D2 already relies on.

A `{}`-less predicate is refused in a nested core (`SQLETCH125`): it
references no relation, and inside a correlated (LATERAL) derived
table or a CTE body an unqualified column could resolve to an outer
or a different relation than the designated one. The top-level and
set-operation-branch behaviour of such predicates is unchanged.

A CTE whose name shadows a designated table keeps the conservative
treatment of §11.1: references to the CTE name are counted as touching
the designated table and are woven like one. That never leaks — it
filters the CTE's rows by the scoping column, or fails verification
when the CTE has no such column — so it needs no new rule.

### 14.2 The AST view — `Tree.NestedCores`

`dialect.Tree` gains `NestedCores() []Tree`: every eligible leaf core
nested under the statement, as located sub-facades like
`SetOpBranches` returns, in a deterministic walk order (WITH list
before the operand cores, set-operation `larg` before `rarg`, a core's
FROM items in order). The statement's own cores (the statement, or its
`SetOpBranches`) are NOT listed. The PostgreSQL facade walks
`SelectStmt.WithClause` (skipped entirely when `Recursive`) and
`RangeSubselect` FROM items (through `JoinExpr`/`RangeTableSample`);
it enters a `SubLink` only as §15.3 describes. MySQL and SQLite return nil.

`topRelations` appends every nested core's own relations after the
top-level cores', tagging each with its core index. The
`Relations`/`DeepTables` count comparison (§11.1) therefore turns a
designated read in an eligible nested position into an ordinary
occurrence, and leaves one in any other position hidden.

### 14.3 The lexical view, and how the two are matched

`scanSetOp` (now the core scan for every multi-core statement — a set
operation, or any statement with a nested core) additionally parses,
after the flat pass, every parenthesized region that starts with
`SELECT` or `WITH` — a WITH body, a FROM subquery, a LATERAL subquery,
or a sublink — as a query of its own, recursively. The flat pass is
unchanged, so a core's WHERE still sees every token of its
parenthesized subexpressions; the nested pass only re-attributes the
inner tokens (`branchOf`) to the innermost core. The tokens of a region
that does not parse as a query belong to no core, so a designated read
in it is `SQLETCH125` (Enforce: `SQLETCH124`). They do not stay with the
enclosing core: when that core reads only derived tables, it has no
relation of its own that could collide under rule 2 below, and its WHERE
would be credited for the nested read.

The lexical scan finds cores the AST does not list (sublinks), so the
two lists cannot be matched by index as §13.2 does. They are matched
by **relation location** instead:

1. For every AST core, the set of lexical cores holding its located
   relations' name tokens. The core maps to a lexical core when that
   set has exactly one member.
2. A designated occurrence is woven (or, in Enforce, credited) only
   when its AST core maps to a lexical `SELECT` core, and no OTHER AST
   core has a relation in that same lexical core.

Rule 2 is what makes a mis-split loud: if the lexical scan did not
recognize a nested core, its relations land in the enclosing lexical core,
two AST cores collide, and the occurrence is `SQLETCH125` (Enforce:
`SQLETCH124`) — never a conjunct in the enclosing core's WHERE. The
woven statement is re-parsed and must yield the same cores with the
same relations (`verifySetOpWeave`, now run for every multi-core
statement).

Top-level statements without nested cores keep the pre-§14 path
(whole-statement WHERE, or §13's index-matched branches is subsumed
by the location match), so their woven output is byte-identical.

### 14.4 Tests

Golden woven renderings (CTE body, set operation inside a CTE body,
FROM subquery, LATERAL subquery, nested-in-nested, ON-weave inside a
derived table, idempotence inside a CTE, untouched queries); the
refusals (sublink outside §15, recursive CTE, `{}`-less predicate in a
nested core, guarded join inside a CTE, MySQL/SQLite CTE); Enforce per core
(a conjunct in the outer WHERE never vouches for a CTE body, and vice
versa); facade conformance for `NestedCores`; the row-level devdb
proof on real PostgreSQL and the Postgres leak fuzzer's nested seeds.

## 15. Sublink weaving, phase 1 (WHERE/HAVING subqueries)

**Status: IMPLEMENTED (2026-11-21, owner decisions §15.9).** §14 left every sublink `SQLETCH125`. This section lifts
that for the most common sublink positions, on PostgreSQL only, and
only in SELECT statements. Later phases are listed in §15.8 so the
boundary is explicit.

### 15.1 Scope

Phase 1 makes a sublink's body an **eligible core** (§14) when:

1. **The sublink kind** (pg_query `SubLink.SubLinkType`, raw parse
   tree) is one of:
   - `EXISTS_SUBLINK` — `EXISTS (…)`, and `NOT EXISTS (…)` (a
     `BoolExpr NOT` around it);
   - `ANY_SUBLINK` — `x IN (…)`, `x NOT IN (…)`, and `x op ANY (…)` /
     `x op SOME (…)` for any operator;
   - `ALL_SUBLINK` — `x op ALL (…)`;
   - `EXPR_SUBLINK` — a scalar subquery `(SELECT …)` used as a value.
     A row comparison `(a, b) = (SELECT …)` is an `EXPR_SUBLINK` in the
     raw parse tree as well (`ROWCOMPARE_SUBLINK` only appears after
     parse analysis), so it is scoped too. Scoping is correct for it in
     the same way as for a scalar subquery: it compares against the
     in-scope row. This is a mechanical refinement made during
     implementation.
2. **The sublink lies in the WHERE or HAVING clause of an eligible
   core.** An eligible core is the statement itself, a set-operation
   branch (§13), a CTE body or FROM subquery (§14), or another
   eligible sublink body (this section). The rule applies recursively.
   Anywhere inside the clause's expression counts, at any depth:
   under `AND`/`OR`/`NOT`, inside `CASE`, function arguments, or the
   left operand of another sublink. The rule is about the clause, not
   the expression's shape.
3. **The top-level statement is a SELECT.** §14 does not walk a DML
   statement's WITH/FROM, and phase 1 does not walk its WHERE either.
4. **The sublink's tokens are template skeleton text**, outside every
   `@if-present`/`@when`/`@choose`/filter-tree body (§15.5).

The body is then woven exactly like a §14 nested core. Each leaf core
gets a WHERE conjunct per designated occurrence, or an ON conjunct
for a null-extended one (D2a). Idempotence and OR-wrapping work per
core. A set operation inside the body is split into its operands
(§13), and CTE bodies and FROM subqueries inside it are eligible
(§14).

Everything else stays `SQLETCH125`. That is the same hidden-read
refusal as today: the `Relations`/`DeepTables` count comparison of
§14.2 reports any designated read that `NestedCores` does not list.
The positions that stay refused are:

- **Sublinks in other clauses:** the SELECT list, `ORDER BY`,
  `GROUP BY`, a join's `ON`, `LIMIT`/`OFFSET`, window definitions,
  `VALUES` rows, and FROM-position function arguments;
- **Other sublink kinds:** `ARRAY(…)` and `MULTIEXPR`
  (`UPDATE … SET (a, b) = (SELECT …)`, which is DML anyway);
- **Any sublink in an UPDATE/DELETE/INSERT statement**;
- **A sublink inside a template construct body** (§15.5);
- **Shapes already refused:** a `WITH RECURSIVE` list inside a
  sublink, a `TABLE t`/`VALUES` operand reading a designated table,
  and a `{}`-less predicate in a sublink core (the §14.1 rule
  carries over);
- **MySQL and SQLite**, which keep returning no nested cores.

### 15.2 Semantics — scoping the read site

The §13.1/§14.1 argument carries over. A policy means "every read of a
designated table sees only in-scope rows". A sublink body is a read
with its own FROM and WHERE slot, so it is scoped where it reads. This
is the placement PostgreSQL row-level security uses. The effect per
kind:

| Form | Woven meaning |
|---|---|
| `EXISTS (…)` | true iff an **in-scope** row satisfies the body |
| `NOT EXISTS (…)` | true iff no **in-scope** row satisfies the body |
| `x IN (…)` / `x op ANY (…)` | true iff `x op v` for some **in-scope** row's `v` (three-valued) |
| `x NOT IN (…)` / `x op ALL (…)` | true iff `x op v` for every **in-scope** row's `v`; vacuously true when there are none (three-valued) |
| scalar `(…)` | the value computed over **in-scope** rows (NULL when none) |

These semantics are the documented behaviour (owner decision Q3). Two
consequences must be stated in the manual (12):

- **Anti-joins can return more outer rows.** A `NOT EXISTS`, `NOT IN`
  or `op ALL` over a designated table sees fewer rows once it is
  scoped, so more rows of the enclosing query qualify. Those rows
  belong to a non-designated table, or to a designated one that is
  scoped in its own core. Out-of-scope rows used to decide the answer,
  which was the leak; now they do not.
- **NULLs come only from in-scope rows.** A NULL in an out-of-scope
  row no longer turns `NOT IN` / `op ALL` into UNKNOWN. RLS gives the
  same answer.

**Correlation and name resolution.** Sublinks are usually correlated.
`{}` is substituted with the bound name of the sublink's own
relation. PostgreSQL resolves a qualified reference to the innermost
scope that has that range-table name, so the woven `o.tenant_id`
binds to the sublink's `o` even when the outer query also has an `o`
or an unaliased table of the same name. That is the binding we want,
and the reason a `{}` predicate is safe here. A `{}`-less predicate
has no such anchor: an unqualified column could resolve outward. It
stays refused, as in §14.1.

### 15.3 The AST view — `NestedCores` enters eligible SubLinks

The PostgreSQL `NestedCores` walk gains one step. For each leaf core
it already visits, after the FROM items, it walks the core's
`WhereClause` and `HavingClause` expression trees:

- On a `SubLink` whose type is `EXISTS`, `ANY`, `ALL` or `EXPR`, it
  recurses into `query(SubLink.Subselect, emit=true)`. A set operation
  there is flattened, and the body's own WITH, FROM subqueries and
  WHERE/HAVING sublinks follow recursively.
- On a `SubLink` of any other type, it does not enter the body. Its
  relations stay hidden and are refused.
- In both cases it walks the sublink's `Testexpr`, because that is an
  outer-scope expression of the same clause
  (`(SELECT …) IN (SELECT …)`). A `Subselect` is never reached through
  an expression walk.
- It never walks the target list, sort, group, window or limit
  expressions.

The walk order extends §14.2's rule deterministically: WITH list,
then operand cores, then FROM subqueries, then WHERE sublinks before
HAVING sublinks, each in document order. A sublink core is a located
sub-facade like any other, so `topRelations`, `coreTrees` and
`verifySetOpWeave` need no change. A facade conformance test pins the
eligible/ineligible split (§15.7).

### 15.4 The lexical view — already in place

`scanSetOp` already opens every parenthesized region that starts with
`SELECT`/`WITH`/`TABLE`/`VALUES`, sublinks included (§14.3), and gives
each region its own insertion points: after `WHERE`, before the first
tail keyword, and at the core's end, which for a sublink is just
before its closing `)`. Matching by relation location, the
"one parser core per lexical core" rule, and the post-weave check
that the parser finds woven conjuncts in exactly the cores that
needed one (`verifySetOpWeave`) all apply unchanged. Before §15 these
lexical sublink cores existed only so that collisions were detected.
Now they are also weaving targets.

The enclosing core's flat WHERE scan still sees the sublink's tokens
at depth > 0, so they never count as top-level conjuncts of the
enclosing core. That keeps idempotence and Enforce credit within one
core: a correlated `o.tenant_id = :tenant_id` written *inside* a
sublink never vouches for the outer `o` (`weave_nested_test` already
pins this shape), and an outer conjunct never vouches for a sublink
read.

### 15.5 Template constructs — refused in phase 1

`setOpElems` turns every non-skeleton item into one opaque element. A
sublink inside an `@if-present` body is therefore invisible to the
lexical view. Its relation's token is in no lexical core, `locate`
fails, and the occurrence is refused. That is fail-closed, and phase 1
keeps it (owner decision Q2: construct bodies are phase 2).
`checkSetOpOccurrences` refuses a nested occurrence whose relation
lies inside any construct's emission with a message that names the
construct body, rather than with the guarded-join or "cannot be
located" diagnostics. The reverse nesting, a construct inside a
subquery, is already an R1 scan error (`SQLETCH006`). The
limitation matters in practice: an optional filter `@if-present(tag)
AND o.id IN (SELECT order_id FROM order_tags WHERE tag = :tag)
@endif` over a designated `order_tags` stays `SQLETCH125`. The author
can opt out and scope the read by hand.

Lifting this means splicing into a construct's `Body`. The woven
conjunct must inherit the construct's guard set: it exists exactly
when the read exists, which differs from D5, where a conjunct is
always unconditional. Enforce would then credit it per shape.

### 15.6 Examples (designated `orders`, `order_items`, `users`; `{}.tenant_id = :tenant_id`)

```sql
-- IN
SELECT u.id FROM users u WHERE u.id IN (SELECT o.user_id FROM orders o)
-- woven
SELECT u.id FROM users u WHERE (u.tenant_id = $1) AND u.id IN (SELECT o.user_id FROM orders o WHERE (o.tenant_id = $1))

-- correlated NOT EXISTS, existing inner WHERE
SELECT o.id FROM orders o
WHERE NOT EXISTS (SELECT 1 FROM order_items i WHERE i.order_id = o.id)
-- woven
SELECT o.id FROM orders o
WHERE (o.tenant_id = $1) AND NOT EXISTS (SELECT 1 FROM order_items i WHERE (i.tenant_id = $1) AND i.order_id = o.id)

-- op ALL
SELECT a.id FROM acc a WHERE a.limit_amount >= ALL (SELECT total FROM orders)
-- woven
SELECT a.id FROM acc a WHERE a.limit_amount >= ALL (SELECT total FROM orders WHERE (orders.tenant_id = $1))

-- scalar subquery in WHERE, inner tail clauses
SELECT o.id FROM orders o WHERE o.total > (SELECT total FROM orders ORDER BY created_at DESC LIMIT 1)
-- woven
SELECT o.id FROM orders o WHERE (o.tenant_id = $1) AND o.total > (SELECT total FROM orders WHERE (orders.tenant_id = $1) ORDER BY created_at DESC LIMIT 1)

-- HAVING sublink (HAVING itself is still no policy slot; the sublink body's WHERE is)
SELECT a.kind, count(*) FROM acc a GROUP BY a.kind
HAVING count(*) > (SELECT count(*) FROM orders)
-- woven
SELECT a.kind, count(*) FROM acc a GROUP BY a.kind
HAVING count(*) > (SELECT count(*) FROM orders WHERE (orders.tenant_id = $1))

-- set operation inside IN, inside a CTE body
WITH x AS (SELECT id FROM acc WHERE id IN (SELECT user_id FROM orders UNION SELECT id FROM users))
SELECT id FROM x
-- woven
WITH x AS (SELECT id FROM acc WHERE id IN (SELECT user_id FROM orders WHERE (orders.tenant_id = $1) UNION SELECT id FROM users WHERE (users.tenant_id = $1)))
SELECT id FROM x

-- OR around a sublink: the outer conjunct wraps, the inner one is independent
SELECT o.id FROM orders o WHERE o.flag OR o.id IN (SELECT order_id FROM order_items)
-- woven
SELECT o.id FROM orders o WHERE (o.tenant_id = $1) AND (o.flag OR o.id IN (SELECT order_id FROM order_items WHERE (order_items.tenant_id = $1)))
```

Still refused (`SQLETCH125`):

```sql
SELECT u.id, (SELECT count(*) FROM orders o WHERE o.user_id = u.id) FROM users u   -- SELECT-list sublink (phase 2)
SELECT a.id FROM acc a WHERE a.ids @> ARRAY(SELECT id FROM orders)                 -- ARRAY sublink (phase 2)
SELECT a.id FROM acc a JOIN users u ON u.id IN (SELECT user_id FROM orders)        -- ON sublink (phase 2)
DELETE FROM acc WHERE id IN (SELECT user_id FROM orders)                           -- DML (phase 3)
SELECT u.id FROM users u WHERE EXISTS (SELECT 1 FROM orders WHERE true)            -- with a {}-less predicate configured
SELECT u.id FROM users u WHERE u.id > 0
@if-present(tag) AND u.id IN (SELECT user_id FROM orders WHERE tag = :tag) @endif  -- construct body (phase 2)
```

### 15.7 Tests

Implemented as: `TestFrontend_NestedCores` (facade);
`TestWeave_Sublink_Golden`, `TestWeave_Sublink_Unweavable`,
`TestEnforce_Sublink_PerCore` and `TestWeave_Sublink_SQLiteStillRefused`
(`internal/policy/weave_sublink_test.go`); and, in the leak fuzzer,
`leakGen.sublinked` (raw[0] 0xEA..0xF1), the `tenant2Influence` oracle,
`sublinkLeakSeeds`, and the devdb `TestPolicyWeaveNoLeak_SublinkSeedsAreLive`.
The oracle has two perturbations: deleting tenant 2's rows, and moving
them to values tenant 1 never holds. `leakData` is symmetric, so
deletion alone cannot move IN/EXISTS membership.

- **Facade:** `NestedCores` lists the bodies of EXISTS, NOT EXISTS,
  IN, NOT IN, `op ANY`/`SOME`, `op ALL` and scalar sublinks in WHERE
  and HAVING, including nested sublinks, sublinks in a CTE body or
  FROM subquery, a set operation inside IN, and sublinks inside
  `CASE` or function arguments. It lists nothing for
  SELECT-list/ORDER BY/ON/LIMIT sublinks, `ARRAY` sublinks, or DML. The walk order is pinned.
- **Golden weaves:** the §15.6 shapes, plus idempotence inside a
  sublink, an ON-weave inside a sublink's outer join, a parenthesized
  body `IN ((SELECT …))`, and untouched shapes (a sublink over a
  non-designated table).
- **Refusals:** every §15.1 exclusion, plus a sublink inside each
  construct kind.
- **Enforce:** credit stays per core in both directions, including
  the correlated outer-alias conjunct written inside a sublink.
- **Leak oracle (new — the marker oracle is not enough).** The
  existing fuzzer counts a leak when a tenant-2 marker appears in a
  tenant-1 result. A WHERE sublink leaks through *influence*: tenant-2
  rows change which tenant-1 rows qualify, and no marker is ever
  projected. Phase 1 adds a differential oracle. Inside a rolled-back
  transaction, run the woven tenant-1 query on the seeded data, then
  again after deleting (or mutating) every tenant-2 row. The two
  results must be identical. The seed data is asymmetric enough that
  an unscoped EXISTS, NOT EXISTS, ALL or scalar subquery changes the
  answer, and a pinned test checks that the oracle is live: the
  unwoven query must fail it.
- **Fuzzer:** new selector bytes add the IN, NOT IN, ANY, ALL,
  EXISTS, correlated NOT EXISTS, scalar and HAVING shapes, alone and
  inside a §14 nested core. Existing seeds decode unchanged, as in
  §14.
- **devdb:** a row-level proof on real PostgreSQL for each kind in
  §15.2.

### 15.8 Later phases (not settled)

- **Phase 2:** sublinks inside template construct bodies (§15.5);
  sublinks in the SELECT list, `ORDER BY`, a join's `ON`, and `CASE`
  in those positions; `ARRAY(…)`. A scalar SELECT-list subquery
  projects designated data, so the marker oracle applies there as
  well.
- **Phase 3:** sublinks in UPDATE/DELETE WHERE, and `MULTIEXPR`.
- **Orthogonal:** `WITH RECURSIVE`, and MySQL/SQLite nested positions.

### 15.9 Owner decisions (2026-11-21)

- **Q1 — `op ANY`/`op ALL` in phase 1: yes.** They read exactly like
  `IN`/`NOT IN`; §15.1 admits `ANY_SUBLINK` whatever its `OperName`,
  and `ALL_SUBLINK`.
- **Q2 — construct-body sublinks: phase 2**, not a phase 1b (§15.5,
  §15.8).
- **Q3 — the §15.2 semantics are adopted** as the documented
  behaviour (RLS-equivalent; anti-joins may return more outer rows).
- **Q4 — the `SQLETCH125` wording changes.** The current text names
  "a WHERE/SELECT-list subquery" as unscopable, and that is no longer
  true once phase 1 lands. The implementation PR rewrites it as
  follows, and keeps the code, manual and spec in step:
  - `internal/policy/weave.go` (the hidden-read refusal): "a
    designated table appears inside a subquery or CTE body sqletch
    cannot scope (a subquery outside a WHERE/HAVING clause, an
    ARRAY subquery, a WITH RECURSIVE body, a
    subquery inside a template construct, or a nested position this
    dialect or statement kind does not support)".
  - `docs/manual/08-diagnostics.md` SQLETCH125: "inside a SELECT-list,
    ORDER BY, ON or other non-WHERE/HAVING subquery, an `ARRAY`/row
    comparison subquery, a subquery inside an `@if-present`/`@when`/
    `@choose` body, any subquery of an UPDATE/DELETE/INSERT, a `WITH
    RECURSIVE` body, or — on MySQL/SQLite — any subquery/CTE".
  - `docs/manual/12-policies.md`: the refused-positions list is
    reworded to match, a sublink bullet with an example joins the
    §14 bullet, and it states the §15.2 consequences.
  - `docs/spec.md` "Cross-Query Policies", the
    `internal/dialect/frontend.go` `NestedCores` doc comment, and
    CLAUDE.md are updated to match.

  These texts describe phase 1 behaviour, so they shipped with the
  implementation and not with the design change. In the final wording,
  `weave.go` names "a subquery outside a WHERE/HAVING clause, an ARRAY
  subquery, a WITH RECURSIVE body, or a nested position this dialect or
  statement kind does not support". A subquery inside a construct body
  has its own diagnostic (§15.5).

## 16. Views over designated tables

A policy designates tables by name, and the weaver sees the names a
query writes. A view over a designated table is another name for the
same rows: without a rule for it, `SELECT … FROM recent_orders` reads
`orders` with no conjunct. The conjunct cannot be woven into the view,
whose body belongs to the schema, so the query is refused.

### 16.1 The rule

For a policy P and a relation name N of the query that resolves to a
view V:

| V and P | Result |
|---|---|
| P designates V | V is a designated relation: woven and enforced like a table (§D1–§D6) |
| V reads a table P designates, directly or through other views | `SQLETCH134` |
| V reads a relation the snapshot does not hold, directly or through other views | `SQLETCH134` (§20) |
| the snapshot does not say what V reads | `SQLETCH134` |
| otherwise | nothing |

The rule looks at every relation name of the statement, at any depth,
and at the names only a non-maximal rendering reads (`overreadDeep`).
Whether P governs the occurrence follows the rules for a designated
table: a read needs `governsReads`, a write target the statement's own
kind, an INSERT target a row-modifying conflict arm
(`conflictArm.governedBy`), the target of SQLite `UPDATE OR REPLACE`
also delete coverage, and the target of a data-modifying CTE that CTE's
own kind (`Policy.coversNested`), as do the relations it reads.

A query that carries `-- @policy-optout` for P is exempt, and a view
read makes P apply to the query, so that opt-out is not `SQLETCH126`.
`sqletch explain` lists it as opted out, like an opt-out on a table.

Names are matched through the "may" relation key, against every view of
the catalog whatever its schema, and a CTE of the same name does not
hide the view. Each choice can refuse a query that reads no designated
row; none can accept one that does.

### 16.2 Where the reads come from

The catalog snapshot records, for every view, the relations it reads
(`cache.Table.Reads`), closed over views by `Catalog.SetViewReads`:

| Dialect | Source |
|---|---|
| PostgreSQL | `pg_depend` rows of the view's rewrite rule (materialized views included) |
| MySQL | `information_schema.VIEW_TABLE_USAGE`, and the relations named in the stored body (`information_schema.VIEWS`) |
| SQLite | the stored `CREATE VIEW` text, parsed by the SQLite frontend |

`Catalog.ViewReads` states that the snapshot made this record. Two
states mean "unknown" and are refused: a view marked `ReadsUnknown`
(SQLite: the frontend cannot parse the body; MySQL: the view names a
relation that the snapshot does not hold, or its body is hidden) and a
catalog that holds views without `ViewReads` (written before the record
existed). The next run replaces such a catalog (§17.3).

A dialect whose snapshot changed how it determines the reads states the
version of its rules (`dialect.ViewReadsRecord`,
`Catalog.ViewReadsVersion`). A record of an older version can leave out a
relation, so it counts as no record: the view is refused until the
snapshot is taken again. A dialect with its first rules states no version,
and its catalogs keep their bytes.

MySQL answers by the rights of the account. Without `SHOW VIEW` on a view
it returns no usage row and an empty body, and without any right on a
table it leaves out the row that names the table. A missing row is
therefore no proof: the relations of the body complete the rows, and a
view without a readable body is unknown. In the stored body every table
and view carries its database, so a bare name is a CTE's. A body that
the bundled parser refuses (`JSON_TABLE`) is read by its tokens. Every
`FROM` and `JOIN` outside `EXTRACT(…)` and `TRIM(…)` must lead to a
qualified name, a CTE of the body, a subquery or `JSON_TABLE`, and no
other place may name a relation of the database; otherwise the view is
unknown. That includes a body of this kind with an alias equal to the
name of the database, which reads like the database: rename the alias. So is a view whose body has a bare name that is no CTE of it.
For an account that sees everything, both sources name the same
relations, and the usage rows also the members of a MERGE table (§11.27).
A name of the body that
differs from a relation of the snapshot in case alone is that relation
only on a server that compares table names without case
(`lower_case_table_names` 1 or 2); elsewhere the view is unknown. MySQL
catalogs with views state version 2 of the record; version 1 takes a
hidden row for none.

A view that the current rules call unknown does not make `generate`
connect, because every later run would connect too. The hint of the
refusal says to delete `catalog.json`, which the next `generate` then
takes again with the rights the account has by then.

All three fields are `omitempty` and set only when the schema has a
view, so the catalog of a view-free schema keeps its bytes. The native
MySQL oracle refuses `CREATE VIEW`, so its catalogs hold no view.

A PostgreSQL view can have no column (`CREATE VIEW v AS SELECT FROM
audit_logs`), and `count(*)` still counts its rows. The snapshot holds
such a view, and such a table, with an empty column list, so the rule
applies to it.

A function called in a view's body is not a dependency in any of the
three sources. What it reads is not recorded.

### 16.3 Where the check runs

`policy.EnforceWithCatalog`, called from `cli.resolvedChecks`, the pass
`pipeline.Run` and the LSP share. The weaver has no catalog and is
unchanged; `policy.Enforce` is the same pass without the view rule.

### 16.4 Tests

- `internal/cache`: closure through views, cycles, unknown
  propagation, view-free bytes.
- `internal/dialect/sqlite`: reads from view bodies (subquery, CTE,
  `IN table`, view over view, unparsable body).
- `internal/policy` (`enforce_view_test.go`): every position, kind
  coverage, designated view, opt-out, unknown reads, old catalog.
- `internal/e2e` (`Test*PolicyViewCLI`, devdb): the CLI on each
  dialect, from the snapshot to the offline check.

## 17. Inheritance children and partitions

PostgreSQL returns the rows of a child table (table inheritance) and of
a partition when a query reads the parent, and a query can also name
the child itself. A child can inherit from several tables, and then a
read of each of them returns its rows. A policy on one name therefore
leaves the other names unscoped: `SELECT … FROM orders_2026` reads rows
of the designated `orders` with no conjunct, and with only
`orders_2026` designated, `SELECT … FROM orders` returns its rows
unscoped.

### 17.1 The rule

Two relations share rows when one inherits from the other, directly or
through other children, or when a third relation inherits from both.
For a policy P and a relation name N of the query that resolves to a
relation T that P does not designate:

| T and P | Result |
|---|---|
| T shares rows with a table P designates | `SQLETCH134` |
| the catalog carries no relations record of the current version (§17.2) | `SQLETCH134` |
| otherwise | nothing |

T is any relation the inheritance record names, whether or not the
catalog holds it as a table: a foreign table can be a child or a
partition.

The same holds for a view that reads such a T: the view is refused.
Which occurrences P governs, the opt-out, and the name matching are
those of §16.1. A table that P designates as well is woven like any
table, so a hierarchy is scoped by listing in `tables:` every table of
it that queries name. `FROM ONLY` on a parent is not taken into
account: the rule refuses it too.

```
            orders (designated)      audit_records
              │        │                  │
        orders_2026    └──── orders_audit ┘
              │
      orders_2026_q1

refused unless designated: orders_2026, orders_2026_q1, orders_audit
                           (they inherit from orders)
                           audit_records (orders_audit inherits from both)
```

### 17.2 Where the parents come from

The PostgreSQL snapshot reads `pg_inherits`, which holds inheritance
children and partitions alike, and records every child with its direct
parents (`cache.Catalog.Inherits`, written by `Catalog.SetInherits`;
`Catalog.InheritedFrom` gives the closure). The record covers every
kind of table (ordinary, partitioned, foreign), also those the catalog's
tables leave out; the edges `pg_inherits` holds between indexes are not
recorded. The MySQL snapshot records the members of MERGE tables in the
same fields (§11.27). MySQL partitions and SQLite have no separately named
child relation.

Every snapshot also states the version of the rules under which it listed
the relations and the edges (`Catalog.Inheritance`; the current version of
a dialect is `dialect.RelationsVersion`), in the catalog of a schema
without an edge too:

| Dialect | Version | The snapshot holds |
|---|---|---|
| PostgreSQL | 1 | the edges of `pg_inherits` |
| | 2 | also the relations without columns |
| MySQL | 1 | the members of every MERGE table |
| SQLite | 1 | every table and view but those named `sqlite_…` |
| | 2 | also what a virtual table reads (§11.28) |
| | 3 | also which tables delete a colliding row (§11.29) |

A catalog without the field, or with an older version, was written under
other rules. Nothing in it tells what it leaves out (a partitioned parent,
a MERGE table and a missing view carry no mark), so the second row of
§17.1 refuses every read of an undesignated relation by a query the
policy governs. That includes a name the catalog holds a harmless view
for (the query can read a relation of that name in another schema, which
the catalog lacks) and a name the catalog's tables do not hold: a foreign
table, and the name of a CTE, whose body can read the table that carries
the same name. The version of a dialect rises with every
change that lets its snapshot list a relation or an edge it left out.
The nullability analysis needs the edges of version 1 only, so an older
version alone does not make it distrust a catalog.

The closure and the relations behind each name depend on the snapshot
alone. They are read once per snapshot (`policy.CatalogRelations`), at
the first policy that is judged against it, and every query and policy
is judged with that value. The editor's checker keeps the value beside
the catalog it memoizes, so an edit that leaves the snapshot in place
computes nothing again; a snapshot that replaces the catalog is read
again. A project without policies never computes them.

### 17.3 Replacing a catalog without a record

The refusals for a missing record (§16.2, §17.2) tell the author to run
`sqletch generate` against the dev database. A run whose cache is warm
does not connect, so `generate` treats a committed catalog that lacks a
record the declared policies read, or has it in an older version, as missing
(`cli.catalogPredatesPolicyRecords`): it connects, takes the snapshot
again and re-describes every rendering. Without policies the catalog is
used as it is. `check` and the LSP report the refusal: an old committed
cache does not make them need a database.

### 17.4 Tests

- `internal/cache`: sorted edges, closure over several levels and
  through a relation outside the tables; the record's mark with and
  without inheritance.
- `internal/policy` (`enforce_child_test.go`): child, grandchild,
  partition, view over a child, parent of a designated child, a child
  shared by two parents, a foreign-table child, designated hierarchy,
  opt-out, a catalog without the record (table, view, partitioned
  parent, designated child, a name outside its tables), a dialect
  without inheritance.
- `internal/policy` (`FuzzPolicyRelationCoverage`, testing.md §7.5):
  generated schemas, policies and queries against a model that hands
  rows to direct parents; `TestPolicyRelationCoverage_Postgres` (devdb)
  judges the model, the snapshot and the refusals with the engine;
  `TestPolicyRelationCoverage_PostgresSnapshotLeavesIndexEdgesOut`
  (devdb): a partitioned table with an index, ordinary and multiple
  inheritance and a foreign child give table edges only.
- `internal/cli`: which catalogs count as missing;
  `TestPolicy_OldRelationsRecord` (MySQL, PostgreSQL) and
  `TestPolicy_SQLiteOldRelationsRecord`: `check` and the LSP refuse an
  older version offline, `generate` connects, and without a policy the
  cache stays warm.
- `internal/e2e` (devdb): `TestPostgresPolicyViewCLI`, a child table, a
  view over it and a child of two parents through the CLI, and on a
  catalog stripped of a record `check` refuses and `generate` replaces
  it; `TestPostgresPolicyForeignChildCLI`, a foreign-table child and a
  view over it, in a container of its own.

## 18. Functions

A function that a query calls (`FROM recent_orders()`, or a call in an
expression) can read a designated table. PostgreSQL records no
dependency for a function whose body is a string, so no snapshot states
what a function reads, and the policy pass does not look at function
calls. A read through a function is outside what policies cover.

## 19. Designated names the schema does not have

A policy designates tables by name, and the weaver has no catalog. A
name in `tables:` that no relation of the schema carries (a
misspelling, a table that was renamed or dropped) scopes nothing, and
no query-level check notices: the queries that read the intended table
touch no designated name.

### 19.1 The rule

A designated name that matches no relation of the schema snapshot and
that no query of the run names is `SQLETCH136`, an error. The finding is about the declaration, not
about a query, so it is attributed to the config path like
`SQLETCH303`: one diagnostic per (policy, name), in declaration order,
naming the policy and the name. The hint lists up to three relation
names within two edits of the designated one, each in a spelling that
`tables:` accepts and that designates the relation: lower case where
the dialect matches the name that way, and no suggestion for a name
that has no such spelling (a PostgreSQL quoted mixed-case table, a name
that needs quoting).

A name matches when a relation of the snapshot shares its "may" key
(`dialect.RelationFolds`), in any schema. This is the comparison
`Policy.designates` applies to the names a query writes, so a name is
reported only when no query can designate anything through it: on
MySQL a table whose name differs in case matches (it is the same table
under `lower_case_table_names=1`), on PostgreSQL a quoted mixed-case
table does not match the lowercase name a policy can spell. The
relations are the snapshot's tables and views (a policy may designate a
view, §16) and the relations only the inheritance record names (§17).

The snapshot does not hold every relation a query can read: a
PostgreSQL foreign table that is no inheritance child, a MySQL table of
another database. A name the snapshot lacks is therefore still known
when a query of the run reads or writes it, anywhere in the statement:
the "may" keys of `Tree.DeepTables()` over every verification
rendering of every query, whatever the schema qualifier. A name that
certainly stands for something the statement itself defines
(`TableRef.Local`) is not counted: a CTE where it is in scope, or a FROM
item that `FOR UPDATE OF` or the list of a multi-table `DELETE` names
again. It is no relation of the database, and the CTE's body can read the
table a misspelled designation was meant for. The target of a write, and
a reference outside the CTE's scope (the body of a non-recursive CTE of
that name), do count. A misspelled
name stays refused, because no query names it. A designated relation
of that kind that no query names yet is reported; the entry is added
together with the first query that reads it.

### 19.2 Where the check runs

`policy.UnknownDesignations` reads the same `CatalogRelations` value
as the view and inheritance rules. It judges the policy set against a
snapshot and all queries, not one query, so it runs once beside the
`cli.resolvedChecks` loop of both callers: `pipeline.Run` once per run
after the catalog is settled, and the `OfflineChecker` on every Check
that has the catalog, publishing the result at the config file.
Without a catalog (a cold cache in the editor) nothing is judged. A run
that reports it generates nothing.

The queries are read only when the snapshot lacks a designated name.
`cli.queriedRelations` is the one function both callers collect a
query's names with (`policy.AddQueriedRelations` over its renderings);
the `OfflineChecker` keeps the names of each file with the file's
memo. The judgement needs every query: when the editor cannot see all
of them (a file with scan errors, a query without renderings) it
reports nothing, as the pipeline does, which stops at those errors
before the check.

### 19.3 Tests

- `internal/policy/designation_test.go`: the refusal and its hint,
  tables, views and inheritance-only relations accepted, the name
  comparison per dialect, no catalog and no policies, determinism; a
  name a query reads or writes is known on each dialect, and nothing
  is judged without all queries.
- `internal/cli/policy_unknown_table_test.go`: `generate` and `check`
  refuse at the config path and generate nothing; a designated table
  and view pass; the editor reports it with a committed catalog only,
  and not while a query names the table or a file does not scan.
- `internal/e2e/policy_unknown_table_devdb_test.go`: a policy on a
  standalone PostgreSQL foreign table is woven, in `generate` and in
  the editor; a misspelled name beside it and a foreign table no query
  reads are refused.

## 20. Relations the snapshot does not hold

The snapshot holds the tables and views of one MySQL database, of
SQLite's `main` database, and of a PostgreSQL database without its
foreign tables. A query can name more: a view of another MySQL
database, a foreign table. Each can return the rows of a designated
table, and nothing in the snapshot says whether it does.

### 20.1 The rule

A governed occurrence (§16.1) of such a name is `SQLETCH134`, unless
one of these holds:

| The name | Why it passes |
|---|---|
| is designated by P | it is scoped like a table |
| stands for something the statement defines (`TableRef.Local`) | a WITH entry in scope, whose body is judged itself; an item of the FROM clause that `FOR UPDATE OF` or the list of a multi-table `DELETE` names |
| certainly is a relation of the engine (`dialect.SystemRelations`) | it holds no table of the schema |
| is a table-valued function of the engine, in function form (`dialect.TableFunctions`, §11.26) | its rows are made from its arguments |

The opt-out works as in §16.1. Every rendering is read, so a name that
only one `@choose` case has counts.

The snapshot holds a name when one of its tables or views shares the
"may" key and, if the query writes a schema, has that schema under the
"must" key: on MySQL `reporting.users` is not the local `users`. An
unqualified PostgreSQL name that both a foreign table and another
relation carry can be either, and is refused; a qualified one is not.

Occurrences are told apart by schema and name: `INSERT INTO reporting.t
SELECT … FROM app.t` only writes `reporting.t`, which no policy governs
without a row-modifying conflict arm, and passes when `app.t` is held.
The target of an `INSERT` in a PostgreSQL `WITH` entry is only written
too (a `MERGE` there matches its target's rows, so it reads them), and a
name the statement defines is no read of a target of that name (`WITH t
AS (…) INSERT INTO t … SELECT … FROM t`). A target that the statement
also reads, in any clause, is refused.

A view of the snapshot that reads such a relation is refused for the
same reason: a PostgreSQL view over a foreign table, or over a user's
view in `information_schema`, which the snapshot leaves out. A
sequence is no table of the snapshot either, so a view that calls
`nextval` on one is refused. A MySQL view that reads another database is
`ReadsUnknown` (§16.2), and a view in SQLite's `main` cannot read a
TEMP relation.

### 20.2 Names in scope

The facades follow the WITH clauses by each engine's rule:

| Dialect | An entry is visible to |
|---|---|
| PostgreSQL | the statement and the later entries; with `RECURSIVE`, every entry |
| MySQL | the statement and the later entries; with `RECURSIVE`, itself too |
| SQLite | the statement and every entry |

The target of a PostgreSQL or SQLite `INSERT`, `UPDATE` or `DELETE` is
never a WITH entry.

### 20.3 System relations

| Dialect | Names |
|---|---|
| PostgreSQL | every name in `pg_catalog`; the listed names of `information_schema`; unqualified, the listed names of `pg_catalog` |
| MySQL | every name in `information_schema` and `performance_schema`; the listed names of `mysql` and `sys` |
| SQLite | `sqlite_master`, `sqlite_schema`, their `temp` forms, `sqlite_sequence`, `sqlite_stat1` to `sqlite_stat4`; without a schema or in `main`, the engine's own `pragma_…` names except `pragma_foreign_key_check`, `pragma_integrity_check` and `pragma_quick_check`, which report on rows |

A schema counts as a whole where the server lets no user create a
relation in it. In the others a user's view can stand beside the
engine's, so the names are listed.

### 20.4 Limits

A SQLite TEMP table or view hides one of the same name in `main`. A
schema file cannot create one (`SQLETCH322`, design 04 §2.0), but an
application can at run time, on its own connection. The snapshot does not
show that, and a query that reads the name is accepted.

A read of a PostgreSQL table returns the rows of its children and
partitions, and a foreign one among them can return the rows of a
designated table. An undesignated parent is accepted all the same: the
rule looks at the names a query writes and at what views read. Listing
the parent in `tables:` scopes the read, the foreign rows included.
Listing only the foreign child makes the read of the parent
`SQLETCH134` (§17.1).

### 20.5 Tests

- `internal/dialect/*/table_ref_local_test.go`: the names in scope.
- `internal/policy/enforce_outside_test.go`: refused and accepted names
  per dialect, and a name only another rendering has.
- `internal/policy` (`FuzzPolicyRelationCoverage`): a name outside the
  generated schema.
- `internal/e2e` (devdb): `Test*PolicyOutsideSnapshotCLI`, the CLI on
  each dialect; `Test*SystemRelations_MatchServer`, the lists against
  the servers.
