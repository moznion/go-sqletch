# Testing policy

Status: normative for every change to this repository.
Companion to `CLAUDE.md` §"Working conventions" (which this document
expands) and `docs/spec.md` (whose soundness argument the tests exist to
defend). Where a rule here and the spec disagree, the spec wins and
this document is fixed.

sqletch's product is a guarantee: every reachable query shape is
statically verified, generated code never narrows a column the engine
can return NULL in, a policy-designated table is never read unscoped.
A guarantee is only as strong as the evidence that it holds, so the
test suite is not a quality aid here — it is the specification of the
guarantee in executable form. The rules below are written to keep it
that way. "MUST" is mandatory; "SHOULD" requires a written reason in
the PR to deviate.

## 1. Principles

1. **Tests are the specification.** Behavior without a test is
   undefined behavior; a reviewer may treat it as a bug.
2. **Test first, and see it fail.** A new test MUST be observed failing
   against the code it is meant to guard before the change that makes
   it pass — for a bug fix, against the unfixed code. A test that has
   never been red has not been shown to test anything.
3. **Soundness is asymmetric.** sqletch may under-report (stay nullable,
   refuse a query, warn less) but must never over-claim (narrow, accept,
   scope less). Every rule that *grants* something — narrowing,
   acceptance, crediting a conjunct — MUST have a must-stay test that
   pins the refusal side, and must-stay tests are permanent: they are
   never deleted or relaxed to make an implementation easier (review
   counterexamples F1a/F1b are the model).
4. **Oracles must be independent of the code under test.** A check that
   re-reads the output with the same scanner, walker or rule that
   produced it inherits that code's blind spots. Prefer, in order: a
   real engine; a second, structurally different implementation
   (protobuf reflection, brute force); a hand-written expected value.
5. **Determinism.** Identical inputs produce byte-identical outputs, and
   tests assert it where output is pinned (renderings, cache JSON,
   generated Go, composed SQL). Tests themselves are deterministic: no
   unseeded randomness, no wall-clock dependence, no map iteration into
   an assertion.

## 2. What every change must carry

| Change | Required tests |
|---|---|
| New or changed diagnostic / rejection | The rejected input asserted down to its `SQLETCHnnn` (or `SQLETCHLnnn`) code **and** its span; the accepted neighbor that must not fire. Assert codes and spans, not message prose. |
| Rule granting narrowing / acceptance / credit | Positive cases, plus must-stay cases for each way the grant could be wrong (ambiguity, null-extension, guarded fragments, set operations, provenance through derived tables/CTEs/views). One per dialect whose frontend differs. |
| Claim about engine behavior (nullability through attribution, planner index use, driver error shape) | Evidence against the real engine in the devdb suite (§5; e.g. `nullability_soundness_devdb_test.go`, `perf_rewrite_devdb_test.go`, `TestQueryTimeout*`). A claim that only a unit test supports is an assumption. |
| Hand-written walker or lexical scanner over a third-party AST/token stream | A position-coverage table: one case per node kind / syntactic position the walker must reach, each planting a sentinel and asserting it comes back (with offset and scope marking). `TestASTRegistry_*` (SQLite, MySQL) enumerates the parser package's node kinds and node-holding fields from its compiled type information and fails on one that `ast_registry_test.go` does not register, and on an entry the parser no longer has. An entry says that the field is walked, which a position case must show, or why it is not: it holds nothing to report, the engine refuses it, or it is a gap with its consequence. SQLite registers every field a walked statement can contain; MySQL, whose facade walks with TiDB's `Accept`, registers the fields `Accept` skips and the places that switch on node kinds or read tokens. PostgreSQL has no registry: its walkers use protobuf reflection, so a new node kind is entered without code, and `FuzzProvenanceFlags` checks derived tables, CTEs, set operations and grouping sets against a second reading. A name the parser stores as a plain string is invisible to that walk; the known case, the columns of `JOIN … USING`, is pinned by `TestColumnRefs_UsingColumnsAreAGap`. |
| Emission change (renderer, fragments, runtime composer) | Both sides of the Compose conformance invariant (`TestComposeConformance`, `FuzzComposeConformance`) plus regenerated examples. Never change one side alone. |
| Cache / layout / oracle bytes | Byte-identity tests and, for oracle backends, a corpus case (`internal/corpus`) re-derived against the real server. |
| Runtime behavior visible to generated code | Unit tests in `runtime/`, alloc tests where a hot path's allocation count is pinned, and the generated-module devdb loop (§5.1). |
| Bug fix | A regression test that reproduces the bug (red before the fix), with a comment naming the audit/issue and the failure it prevents. |
| Fuzz crasher | The crashing input committed under the package's `testdata/fuzz/<Target>/`. That file is the regression test; do not convert it into something weaker. |

## 3. Testing the tests

A soundness test that passes for the wrong reason is worse than none:
it certifies the hole. For every test guarding a soundness-relevant
branch, the author MUST check that it actually guards it:

- **Mutation check.** Break the guarded line (delete the call, invert
  the condition, widen the predicate) and confirm the test fails;
  restore. State in the PR which mutations were checked. A survivor
  means the test is mis-aimed — fix the test, not the mutation list.
- **Watch for coincidental passes.** Iteration order, a fixture that
  happens to make both outcomes agree, or a catalog where the wrong
  candidate is also non-null all produce tests that survive the very
  bug they name. Example: an ambiguity test whose *last* candidate is
  the null-extended one passes even under a "take the last match"
  bug; order the fixture so the bug would choose the wrong answer.
- **Equivalent mutants are documented, not ignored.** If a mutation
  cannot be killed on some dialect because the input space cannot reach
  it (SQLite has no RIGHT/FULL join), say so and name the suite that
  kills it on the dialects that can.

## 4. Test design rules

- **Seed data is adversarial**: NULL in every nullable column, empty
  results, multibyte text, symmetric data across tenants (so a leaked
  predicate is observable rather than vacuously empty).
- **Per-dialect where the frontend differs.** PostgreSQL (pg_query),
  MySQL (TiDB parser + lexical relation recovery) and SQLite (rqlite +
  hand walkers) disagree in exactly the places bugs live; a behavior
  claimed for all three is tested on all three.
- **White-box tests are allowed for invariants no public path can
  reach** (an encoder collision, a weaver regression that Enforce must
  catch). Fault-inject by mirroring the internal construction exactly,
  and say so in a comment, so the test breaks when the internals move.
- **Never weaken an assertion to go green**, never `t.Skip` a soundness
  test, and never delete a must-stay test. Environment-dependent tests
  use the `devdb` build tag, not skips.
- **Naming.** `Test<Unit>_<Behavior>`; must-stay tests say so
  (`…NeverNarrows`, `…NeverServed`, `…Rejected`). Comments state the
  property and why it matters, not what the code does.

## 5. Real-database E2E

Unit tests prove the compiler is consistent with itself. Only a real
engine proves the guarantee: that every shape sqletch accepts PREPAREs,
that a column it calls non-null never yields NULL, that the SQL and
binds the generated code hands the driver are the ones that were
verified, and that a committed cache lets everything run offline. The
devdb suite (`-tags devdb`: `internal/e2e`, `internal/corpus`, and the
devdb-tagged tests in other packages) is therefore first-class, not an
optional extra: a red devdb run blocks exactly like a red unit run.

### 5.1 The standing suites

These MUST stay green on every dialect that has them. A change that
breaks one is not done, whatever the unit suites say.

| Suite | Property | PostgreSQL | MySQL | SQLite |
|---|---|---|---|---|
| Shape property | every enumerable shape of the fixture templates PREPAREs and EXPLAINs, with the types of the verified renderings | `TestPropertyAllShapesPrepareAndPlan` | `TestMySQLPropertyAllShapesPrepareAndPlan` | `TestSQLitePropertyAllShapesPrepareAndPlan` |
| Accepted ⇒ every shape sound | generated templates that `check` accepts have no shape that fails to PREPARE or EXPLAIN or that changes a type, and templates that only the interaction renderings reject have such a shape; without those renderings the same inputs must yield findings | `TestShapesSound_Postgres*`, `FuzzShapesSound_Postgres` | — | — |
| Verdict soundness property | every shape runs on NULL-heavy data; no column judged non-null returns NULL | `TestPropertyVerdictSoundness` | `TestMySQLPropertyVerdictSoundness` | `TestSQLitePropertyVerdictSoundness` |
| Nullability counterexamples | the proven unsound narrowings stay nullable against the real engine | `TestNullabilitySoundnessAdversarial`, `TestNullabilitySoundness_ChooseBlocksCombine`, `TestLateralOuterColumn_Postgres` | `TestMySQLNullabilitySoundnessAdversarial`, `TestMySQLNullabilitySoundness_ChooseBlocksCombine`, `TestNullabilityNameFold_MySQL*`, `TestLateralOuterColumn_MySQL` | `TestSQLiteNullabilitySoundnessAdversarial`, `TestNullabilityNameFold_SQLite` |
| Generated-module full loop | real CLI generates cold, the generated package is compiled as its own module and run against the live database, scanning NULL-heavy seed data into generated structs | `TestGeneratedModuleEndToEnd` | `TestMySQLCLIAndGeneratedModule` | `TestSQLiteCLIAndGeneratedModule` |
| Cold → warm offline round trip | after the cache is committed, `check`/`generate` succeed with an unreachable DSN | `TestCLIColdWarmRoundTrip` | inside the full loop | inside the full loop |
| SQL-shape conformance | the exact SQL text and binds each generated call hands the driver, through the public API | `TestSQLShapesPostgres` | `TestSQLShapesMySQL` | `TestSQLShapesSQLite` |
| Policy weaving | the woven query hides the other tenant and keeps every own row; leak harness liveness + seeds | `TestPolicyWeavingEndToEnd`, `FuzzPolicyWeaveNoLeak_Postgres`, `TestPolicyWeaveNoLeak_Conjuncts_Postgres` (§7.9) | `TestMySQLPolicyWeaveCLI`, `FuzzPolicyWeaveNoLeak_MySQL`, `TestPolicyWeaveNoLeak_Conjuncts_MySQL` | `TestSQLitePolicyWeaveCLI`, `FuzzPolicyWeaveNoLeak_SQLite`, `TestPolicyWeaveNoLeak_Conjuncts_SQLite` |

Cross-cutting suites with the same standing: the oracle ground truth
(`TestMySQLCorpusGroundTruth`, `TestNativeDifferential` — the ONLY
check that server-derived bytes equal the committed cache), the native
oracle's registered gaps (`TestASTRegistry_ServerRefusesNativeGaps`), the seams
two consumers share (`TestLSPWarmCacheAgreesWithPipeline`,
`TestLintParity*`, `TestGoSourceInputEquivalence`,
`TestMultiTargetGeneratedModules`), and the documented driver/planner
behaviors (`TestQueryTimeout*`, `TestPerfRewrites*`, `TestCLIServerDrift`,
`TestCLIDestructiveResetGuard`).

### 5.2 When E2E MUST be extended

- **A new construct, annotation, or generated API** goes into the
  generated-module loop and the SQL-shape case table of every dialect
  that supports it. A dialect that does not support it asserts the
  refusal (its `SQLETCHnnn`) instead — "unsupported" is behavior too.
- **A change to what is accepted or how shapes are enumerated** gets a
  fixture template that uses it: the shape and verdict properties only
  quantify over the fixtures they are given.
- **Nullability / provenance: counterexample first.** A suspected
  unsound narrowing is first written as an adversarial devdb case that
  fails against the current code (the real engine returning NULL where
  sqletch said non-null), then fixed. The case stays forever.
- **Oracle backends or cache bytes**: a corpus case
  (`internal/corpus/testdata/<case>/`), re-derived against the server.
- **A claim about engine or driver behavior** in the manual or a
  diagnostic hint (index use, error shape on timeout, EXPLAIN output)
  is pinned by a devdb test; changing the claim means changing that
  test in the same PR.
- **A runtime or codegen change visible to callers** runs through a
  compiled generated module, not only through `runtime` unit tests.

### 5.3 Rules for writing E2E tests

- **Through the public surface.** Drive the real CLI pipeline and
  compile the generated package as a separate module; do not reach
  into internals. E2E exists to catch the wiring that unit tests
  mock away.
- **Adversarial seed data.** NULL in every nullable column, rows that
  make each outer join null-extend, queries with empty results,
  multibyte text, more than one tenant. Seeding only happy rows proves
  nothing about nullability or scoping.
- **Engine as oracle.** Assert what the database actually returned or
  accepted, not what sqletch predicted it would.
- **Disposable databases only.** Tests own their schema. With a
  user-supplied `SQLETCH_TEST_DSN` / `SQLETCH_TEST_MYSQL_DSN`, schema
  reset requires `AllowDestructive`; never point these at a database you
  care about. Tests that share one server across processes isolate
  themselves (own schema or own tables), as the leak fuzz does.
- **Pinned engines.** Tests pin the server version they ran against
  (`ServerVersion: "16"` PostgreSQL, `"8.4"` MySQL, `"3"` for the SQLite
  embedded in the ncruces module); a behavior that depends on a finer
  version says so and pins it.
- **No skips.** Database-dependent tests sit behind the `devdb` build
  tag, so plain `go test ./...` never needs a database; under the tag, an
  unavailable database fails the run instead of quietly passing it. The
  one sanctioned exception is an opt-in regeneration tool that is not a
  test of behavior (`TestCaptureAdversarialCase`, run only with
  `SQLETCH_UPDATE_CORPUS=1`).
- **Byte identity where pinned.** Cold vs warm runs, `.sql` vs
  `//sqletch:query` input, server vs native oracle backend: the outputs
  are compared byte for byte, never "equivalently".

### 5.4 Where it runs

The `ci.yml` e2e job runs on every PR, under `-tags devdb`:

- `internal/e2e` and `internal/corpus` in full;
- in `internal/cli`, the policy-leak, nullability and shape harnesses and
  `TestUntypedOutputRef*` (SQLETCH135);
- `TestPolicyRelationCoverage_Postgres*` in `internal/policy`;
- `TestASTRegistry_Server*` in `internal/dialect/mysql`.

It also checks the committed caches of `examples/` offline. Except for
the PostgreSQL replay of §7.4, no workflow runs the other devdb-tagged
tests. `fuzz-nightly.yml` fuzzes the
server-dialect leak, nullability and shape targets. Locally,
`go test -tags devdb ./...` (part of the done gates, §8) needs Docker or
the DSN environment variables.

## 6. Coverage

Coverage is a map for finding untested behavior, not a target. There is
no percentage gate; there is a review obligation.

Measure the real number — cross-package and with the engine suites:

```console
PKGS=$(go list ./... | grep -v '/gen$\|/examples\|/spike' | paste -sd, -)
go test -tags devdb -coverpkg=$PKGS -coverprofile=cover.out ./...
go tool cover -func=cover.out | tail -1          # 90.2% at 2026-10-03
```

Per-package `go test -cover` under-reports badly here (74% at the same
commit): rules are exercised through the dialect facades, and the
oracles only under devdb.

**Obligation:** in the soundness-critical packages —
`internal/nullability`, `internal/rules`, `internal/policy`,
`internal/dialect/*` (frontends and native oracle), `internal/ast`,
`internal/codegen`, `runtime` — a block that no test executes MUST be
either tested or justified in a comment as unreachable/defensive. A
zero-execution branch that grants or refuses something is a finding.

**Out of scope** (do not chase): error returns from I/O and connection
failures, defensive bounds checks on values the parser guarantees,
`String()`/debug helpers, and paranoid inputs outside the threat model
(`docs/spec.md` §"Threat model / trust boundary": self-authored config
and template DoS is a known limitation).

## 7. Fuzzing

### 7.1 What must have a fuzz target

1. Every scanner/parser of authored text (`FuzzScan`, `FuzzPattern`).
2. Every differential invariant between two implementations
   (`FuzzComposeConformance`: runtime composer vs reference renderer;
   `FuzzLexerVsPgScan`: PostgreSQL lexer profile vs `pg_query.Scan`;
   `FuzzFormat`: a template before vs after `sqletch fmt`).
3. Hand-written readers over a third-party AST, against an independent
   reading of the same AST (`FuzzProvenanceFlags`: facade vs protobuf
   reflection).
4. Soundness properties an engine can decide
   (`FuzzPolicyWeaveNoLeak_*`: woven SQL executed against two tenants, and
   against one tenant alone, where it must equal the unwoven SQL;
   `FuzzShapesSound_*`: every shape of an accepted template prepares, with
   the verified types, and
   `FuzzNullabilitySound_*`: a column judged non-null never returns NULL
   on generated queries over NULL-heavy data).
5. Rules that depend on the schema's structure, against a model of that
   structure (§7.5; `FuzzPolicyRelationCoverage`: a query is refused
   exactly when it reads a designated table's rows under another name).
6. What the runtime composes from a caller's value, against the rows the
   logical parameters ask for (§7.6; `FuzzPolicyWeaveTreeBinds_SQLite`).
   The same expectation judges a set of policies in every order of its
   declarations (§7.7; `FuzzPolicySetOrder_SQLite`).
7. That a run is a function of the project's files: an edited project
   against a fresh one (§7.8; `FuzzWarmCold_SQLite`).
8. Robustness/determinism of offline oracles (`FuzzNativeDescribe`).

Inputs crossing the trust boundary (LSP inbound frames, committed cache
files) SHOULD have robustness targets.

### 7.2 What a target must contain

- **A property beyond "no panic"**, stated in the target's doc comment.
- **Structure-aware generation when raw bytes rarely reach the logic.**
  If a byte-mutated input almost never survives the front end (measured:
  2 % of a 30 s compose corpus nested two constructs), decode the fuzz
  bytes as production choices so every input is a plausible program
  (`leakGen`, `nullGen`).
- **A liveness test for every generator**, failing when the share of
  inputs that reach the property drops (`TestPolicyWeaveNoLeak_*Live`,
  `TestNullabilitySound_*Live`).
  A generator that drifted out of what the pipeline accepts passes
  forever.
- **A deterministic enumeration of every small closed dimension the
  generator does not draw**, judged by the same oracle. For the leak
  property these are names (aliases that collide with each other or with
  a table name, or differ only in case or quoting, under every scope that
  can rebind a name) and statement positions
  (`TestPolicyWeaveNoLeak_NameCollisions_*`,
  `TestPolicyWeaveNoLeak_Statements_*`). The server dialects run a
  thinned enumeration; `SQLETCH_LEAK_FULL=1` runs all of it.
- **Execution of what the runtime composes, for every dimension the
  reference renderer cannot produce.** A `@filter-tree` value is built by
  the caller, so no enumerated shape contains it: the leak property runs
  each tree a caller can build from a template's predicates through
  `runtime.ComposeTreeStyle` over the woven template's fragments
  (`TestPolicyWeaveNoLeak_FilterTrees_*`).
- **Distinct values for distinct parameters** wherever the property
  depends on bind order: with one value for all of them, a rendering
  whose placeholders and bind order disagree runs as intended
  (`bindOrderLeak`, `mutatingBindOrderLeak`,
  `checkFilterTreeBindOrder`; §7.6 draws every value separately).
- **No execution outside a rolled-back transaction for a statement that
  can modify rows**, decided from the statement (its kind, a
  data-modifying CTE), never from whether it returns rows: `DELETE …
  RETURNING` returns rows and empties the table. Such a statement is
  judged by the rows it returns and by the data it leaves behind
  (`checkMutatingShape`), and the oracle asserts after every case that
  its fixture is unchanged (`requireFixture`): on changed data every
  later case passes for the wrong reason.
- **PostgreSQL's row-level security is a second, independent judge**
  (`rlsDiff`). The harness creates a role for which the engine itself
  scopes the designated table to tenant 1. For every shape, the unwoven
  statement run under that role and the woven statement run without it
  must return the same rows and leave the same data behind, with tenant
  2's rows present. One comparison covers a leak, an over-restriction
  and a write that reaches another row, and the expected result comes
  from the engine, not from the harness. The PostgreSQL enumerations
  assert how many statements were compared and that most of them
  returned rows (`requireRLSComparisons`).
- **Seeds** for every historic bug in the target's class, in generator
  form where the target has a generator.
- **A demonstrated kill.** When a target is added, re-inject at least
  one known bug of its class and record the time to detection in the
  PR. A target that cannot find a known bug is not yet a target.

### 7.3 Where fuzzing runs

| Lane | Targets | Budget | Corpus |
|---|---|---|---|
| PR smoke (`ci.yml`) | the plain targets except `FuzzWarmCold_SQLite` (twelve) | 30 s each | empty every run |
| Nightly (`fuzz-nightly.yml`) | all eighteen, server dialects included | 10 min each (dispatchable) | committed to the `fuzz-corpus` branch, compounding |
| Seeds in `go test` | every target | — | `f.Add` + `testdata/fuzz/` |

The SMT check of §7.4 is a separate nightly workflow
(`smt-nightly.yml`).

A nightly crasher fails the run and is uploaded as an artifact; it is
committed (see §2) together with the fix.

### 7.4 Bounded exhaustive checking with an SMT solver

Fuzzing samples queries and runs them on fixed data. One decision is
checked for every case instead: where the policy weaver puts a scoping
conjunct inside a join tree (design 14 §D2). A conjunct in the wrong
join's ON clause leaks, and one in WHERE instead of ON removes the
tenant's own rows; both are silent.

`tools/placement-smt` enumerates every join tree of up to four
relations, weaves each with `policy.Weave` (`TestSMTPlacement_Dump`),
and asks Z3 whether any tables of two rows and any ON/WHERE predicates
make the woven query leak or over-restrict.

Rules for this check, and for any further use of a solver:

- **The solver judges the implementation's output**, never a
  restatement of its rules. A model of the weaver can agree with itself
  while the weaver is wrong.
- **The model of the engine is tested against the engine** in the same
  run (SQLite and PostgreSQL replay), and a dialect whose join grammar
  the model does not reproduce is out of scope (MySQL).
- **Deliberately wrong inputs must be found** in the same run.
- **The solver is not a build or test dependency.** It runs in
  `smt-nightly.yml` and on demand (`tools/placement-smt/run.sh`).
  `TestSMTPlacement_Bridge` keeps the Go half working in `go test`.

A finding is reproduced on the real engine, fixed in the weaver, and
added to the leak tests like a fuzz crasher.

### 7.5 Model-based checks of schema-dependent rules

Some rules depend on how the relations of a schema are connected: a
policy must refuse a read that returns a designated table's rows under
another name (design 14 §16, §17). The queries the leak fuzzers generate
run on one fixed schema, so they never vary those connections.
`FuzzPolicyRelationCoverage` (`internal/policy`) generates the schema
too, a PostgreSQL or a MySQL one. On PostgreSQL tables share rows through
inheritance and partitions, on MySQL through MERGE tables: a MERGE table
returns the rows of the tables in its UNION list, and gives their columns
other names when it declares them in another order.

```
fuzz bytes ──decode──▶ model: tables, direct inheritance edges, partitions,
                              MERGE tables and their members, views and the
                              relations they name, policies, one query, the
                              catalog's age
                         │                              │
             hand rows to parents until            build the catalog with
             nothing changes (the model)           the production closures
                         │                              │
                  expected reports  ◀── compared ──▶  Weave + EnforceWithCatalog
```

Rules for such a target:

- **The expectation starts from direct edges and shares no code with the
  rule.** The model gives every table a row of its own and hands rows to
  direct parents until nothing changes; two relations share rows when
  their row sets meet. It never calls `cache.SetInherits`,
  `InheritedFrom`, `SetViewReads` or a helper of `viewReadFor`.
- **Where only the snapshot knows an edge, the catalog is the snapshot's.**
  The MySQL snapshot reads a MERGE table's members from its `SHOW CREATE
  TABLE` text. A catalog written from the model would hold them whether
  the snapshot finds them or not, so a MySQL model is served by
  `modelServer`, which answers the snapshot's statements over the wire
  protocol, and `Oracle.Snapshot` builds the catalog. `modelServer` fails
  on a statement it does not know: a new snapshot statement gets its
  answer there.
- **Both directions are compared**, and the reports in their order: an
  implementation that never refuses and one that always refuses both
  fail. Where the specification allows a conservative refusal (a name the
  catalog does not hold, with a catalog that lacks the inheritance
  record), the model states that case instead of loosening the
  comparison.
- **The weaver's record is read too**: the enforcement pass skips an
  opted-out policy, so its reports cannot show a conjunct woven for one.
  An opted-out policy must record no conjunct, and every other policy
  that applies by name must record one.
- **Every edge points to an earlier relation**, so each byte string
  decodes to a legal schema and a shrunk input stays one. Edges
  PostgreSQL would refuse (a partition with two parents, an ordinary
  table under a partitioned one) are dropped by the decoder. Cycles are
  given only to the closures themselves
  (`TestCatalogClosures_EveryGraphOnThreeNodes`).
- **The fixed cases are models, stored as seeds through the encoder**,
  and a test requires that each seed decodes to the model it was written
  as (`TestPolicyRelationCoverage_FixedCases`).
- **What must not matter is varied in every case**: OIDs, the order of
  tables and of edges, a repeated edge. The closures and the reports
  must be the same.
- **The engine judges the model** (`TestPolicyRelationCoverage_Postgres`
  and `TestPolicyRelationCoverage_MySQL`, devdb, each in a container of
  its own; each replays the models of its engine): each model is created from its DDL,
  the rows a read of each relation returns must be the model's, the real
  snapshot's closures must be the model's, and a relation that returns a
  designated table's row is refused whatever the model says.
  `TestPolicyRelationCoverage_PostgresWithoutColumns` takes the columns
  away and requires the same closures: a relation without columns still
  returns rows.
- **The liveness test counts structures, not only reach**: multiple
  inheritance, a shared descendant, partitions, views over views,
  unknown reads, a name in two schemas, MERGE tables, a shared member, a
  view over a MERGE table, each catalog age and each query
  form have a floor (`TestPolicyRelationCoverage_GeneratorIsLive`).

### 7.6 Rows computed from the logical parameters

A `@filter-tree` value is built by the caller, so the statement that
runs exists only after `runtime` composed it, and its binds come from
three places: the policy's parameter, the template's own parameters and
each leaf's arguments. `FuzzPolicyWeaveTreeBinds_SQLite`
(`internal/cli`, with `TestPolicyWeaveNoLeak_TreeBinds_*` on PostgreSQL
and MySQL) checks the result of that statement, not its text.

- **The expectation is the result, computed in Go**: the fixture's rows
  are mirrored as Go values (`fixtureOrders`, compared with the engine's
  table by `TestTreeBinds_FixtureMirror_*`), and a three-valued
  evaluator applies the tenant, the template's conjuncts and the tree to
  them. It reads neither the composed SQL nor the bind plan.
- **Every value is drawn separately**: the tenant, each template
  parameter and each argument of each leaf. A plan that hands one value
  to another placeholder returns other rows. Templates put parameters
  before the tree, inside a join's ON and after the tree, use one
  parameter twice, and declare predicates with two parameters, with one
  parameter in two places and with none. A parameter that occurs twice
  is drawn from two ranges, each of which excludes a row through one
  occurrence only, so each occurrence's bind is observed. The draw
  favors a key the query can return (the tenant's own rows, the join's
  preserved side), and the corpus check counts, per occurrence, the
  cases whose expected rows differ from those of the same case with a
  value that matches no key: a value in range that the tenant or the
  tree hides anyway shows nothing.
- **The statement is composed the way generated code composes it**:
  `codegen.BuildFrags` on the woven template, one shared
  `runtime.ComposedCache` for all cases (a plan cached for one tree is
  served to the next tree of the same structure), `runtime.ResolveArgs`
  with nil in the slots the tree owns. The cached composition is
  compared with a fresh one.
- **One fuzz input reproduces what it finds**: the fuzz target starts
  every input from an empty cache, fills it with the input's tree
  repaired to the arguments its predicates take, then asks for the tree
  itself, twice. A plan cached for a valid tree and served to a tree of
  the same structure that must be refused fails from that input alone.
  The cache shared across cases stays in the deterministic corpus.
- **Trees the runtime must refuse are part of the space**: the zero tree
  where one is required, trees past the caps (the generator goes to
  depth 10 and 40 nodes), an undeclared predicate, a wrong number of
  arguments. The expected error is computed from the tree as the caller
  wrote it.
- **Placeholder styles are both run**: numbered on PostgreSQL, one `?`
  per occurrence on SQLite and MySQL.

### 7.7 A set of policies, in every order

`sqletch.yaml` declares a list of policies, and the weaver and `Enforce`
walk that list. `FuzzPolicySetOrder_SQLite` (`internal/cli`, with
`TestPolicyWeaveNoLeak_PolicySet_*` on PostgreSQL and MySQL) checks that
each policy is judged on its own and that the list's order decides
nothing.

- **Generated**: one to three policies out of five with independent
  predicates (three on `orders`, two on `acc`; one without a parameter),
  each with its own kinds and `require_annotation`; a statement (SELECT
  on one table, inner and outer join, subquery, UPDATE, DELETE, INSERT);
  up to two `@policy-optout` / `@policy-apply` annotations naming a
  declared policy, an undeclared one, or no policy at all.
- **The expectation is computed in Go**, per policy: it governs the
  statement when it names a table the statement uses in a kind it
  lists, and then its predicate, a Go function over the mirrored rows,
  filters them unless the query opts out. For a statement that changes
  rows the expectation is both tables afterwards; the statement runs in
  a transaction that is rolled back. The expected reports are
  (code, position, policy) triples: SQLETCH126 at an annotation that
  names an unknown or inapplicable policy or contradicts another,
  SQLETCH127 at the query's header for each policy that asks for an
  annotation and has none.
- **Every permutation of the declarations is run** and compared with
  that one expectation: rows or resulting state, the reports as a
  multiset of those triples, and what the weaver records per policy.
  The woven text and the placeholder numbers may differ between orders.
- **A refusal instead of rows** (SQLETCH125/124) is accepted only where
  a restricting policy's table is read in a subquery, and it must then
  be the outcome in every order. The refusal hides nothing: without
  the SQLETCH125/124 reports themselves, the reports beside it are the
  expected annotation reports.
- **An opted-out policy records no conjunct**, in every order, refused
  or not; a restricting policy records at least one.

### 7.8 An edited project against a fresh one

The committed cache and the generated files outlive the run that wrote
them, so a run can be wrong only because of what an earlier run left.
`FuzzWarmCold_SQLite` (`internal/cli`; SQLite, so no container) walks a
project through edits and compares every state with a fresh project.

- **Generated**: a starting state (one of four schemas, one of four
  policy sets, nine queries each absent or in one of two texts) and up
  to three edits, each changing exactly one element: the schema, the
  policy set, or one query (added, removed, rewritten). States that are
  refused are part of the space: a missing column, a view no policy
  designates, an opt-out naming no policy, a subquery no policy can
  scope.
- **The expectation is a fresh project with the same files**, generated
  cold. The edited project, which still holds the cache and the output
  of every earlier state, must report the same diagnostics in the same
  order and hold the same generated files and the same cache tree, byte
  for byte. Only the project directory's path is taken out of the
  diagnostics.
- **A repeated run** (`check`, `generate`, `check`) on an accepted state
  is offline, has no miss, reports the same diagnostics in the same
  order and changes no file.
- **A refused run keeps what it found**: the generated files of the
  last accepted state are read before every `generate`, and after a
  refused one they must be the same, byte for byte. The cache is not
  part of this: a run may save entries before it reports an error.
- **The fixed trajectories state every step**: the project after the
  start and after each edit, and which of these states a run refuses
  (`TestWarmCold_FixedTrajectories`), so a seed cannot come to mean
  another trajectory.
- **Packages of no target are the one difference**: an accepted state
  without any query leaves the earlier package in place (design 07
  §2.1). `generate` must warn about exactly the files that were there and
  change none, and `check` must report the same files as errors. In every
  other state such a report is a failure.

One run of a trajectory is about ten `generate` runs, so the target runs
nightly only; `TestWarmCold_FixedTrajectories` and
`TestWarmCold_GeneratorIsLive` (60 trajectories) run in `go test`.
PostgreSQL's catalog epoch, which needs a database whose OIDs change, is
`TestCatalogEpoch_ResetDevDBKeepsNullability`.

### 7.9 Every small expression around the policy conjunct

§7.4 varies the join tree and keeps the predicates simple. The other way
to misplace a conjunct is to misread the text of the WHERE or ON: an
operator looser than AND, an AND that joins no conjuncts, a name taken
for a clause keyword, a construct taken for the end of the clause.
`TestPolicyWeaveNoLeak_Conjuncts_*` (`internal/cli`) fixes the joins and
enumerates the expression.

- **Generated**: every text of a small grammar per dialect
  (`conjGrammarFor`), in each place of `conjContexts` (WHERE, the ON of
  LEFT, RIGHT and inner joins, the ON of a join that preserves the table, a
  UNION branch, and on PostgreSQL the select list behind a label spelled
  `where`), with each continuation of the clause. Three families: chains
  of operators with at most one unusual form; names and calls spelled like
  keywords behind each operator that expects an operand; template
  constructs behind or in front of an expression. The policy's own text is
  one of the operands, so crediting is judged as well.
- **The grammar adds no parentheses**, so a text can bind in another way
  than it was built. Only the engine says what it means.
- **The engine judges** each shape: the answer for tenant 1 is the same
  whatever rows tenant 2 has, and it is the unwoven answer where no other
  tenant has a row. A statement that fails only as woven is a failure
  too, whether the engine refuses it or `ast.RenderShape` does. An
  optional parameter takes the caller's tenant number and another one,
  so a mixed-up bind changes the answer. No scanner of `internal/policy`
  takes part.
- **Statements run in batches**, each one a derived table of a UNION ALL.
  Every context returns the same columns and all of them are compared;
  `TestConjunctBatches_*` checks that an answer does not depend on the
  batch.
  The first finding of each kind and form is repeated with the statement
  on its own.
- **What was not judged is counted** per context: refused by another
  rule, refused by the engine as written, refused by the weaver or the
  enforcement. A refusal is a *needless* one when the engine accepts the
  same statement with the conjunct in front of the parenthesized
  expression. Refusals are logged and fail nothing.
- **Liveness**: each context has a floor of judged shapes, most of them
  must read tenant 2 unwoven, and every production must reach a judgment
  unless `conjNeverJudged` names it with its reason.

SQLite runs in `go test`, the server dialects under `devdb`.
`SQLETCH_LEAK_FULL=1` adds one production to the longest text, every
surrounding of a keyword-like name and every continuation; run it with
`-run NoLeak_Conjuncts -timeout 60m`. A construct, operator or spelling
that a clause reader learns to handle goes into the grammar first, and the
test must fail without the change.

## 8. Gates before a change is "done"

All of these, with zero findings:

```console
go test ./...
go test -tags devdb ./...                  # Docker or SQLETCH_TEST_DSN / SQLETCH_TEST_MYSQL_DSN
golangci-lint run --build-tags devdb ./...
tools/maporder/run.sh                      # map-order check, §8.1
goimports -l .                             # prints nothing
```

plus, when the change touches a fuzzed package, its target for at least
the CI duration locally. A task is never reported complete with a
failing, skipped or missing test.

CI also runs `govulncheck` over the three modules (the root,
`contrib/otel`, `tools/maporder`; `vulncheck.yml`) on
every change and once a day, with the latest stable Go toolchain. The
scan includes test files (`-test`) and the `devdb` build tag, so the
real-database suites and test-only dependencies are covered. It
fails when the code can reach a known vulnerability of a dependency or
of the standard library; the fix is the dependency update, never an
exclusion.

### 8.1 Static checks of invariants

Some invariants are properties of the code that a test observes only by
chance: an import that crosses a package boundary changes no behavior,
and a loop in map order differs between two runs only when the runtime
draws two orders. These are checked on the source, in the `lint` job of
every pull request.

| Invariant | Check |
|---|---|
| pgx and pg_query stay in `internal/dialect/postgres` (`internal/devdb` opens the connection it hands to that driver; tests use pgx as an independent client) | depguard `postgres-libraries` |
| Scanner (and `gosrc`), rendering, shapes, rules, lints, policy, nullability, cache, codegen, `pathpat`, diagnostics and `internal/lsp` take the dialect through the `internal/dialect` interfaces | depguard `dialect-implementations` |
| `internal/lsp` imports the standard library, `diagnostics`, `template` and `config` only | depguard `lsp-stdlib-only` |
| `runtime` imports the standard library only | depguard `runtime-stdlib-only` |
| The module-root package imports neither go-optional nor `encoding/json` | depguard `root-package` |
| No Unicode case folding or classification (`strings.ToLower`, `strings.EqualFold`, `unicode.IsSpace`, …) outside the files that spell generated Go identifiers (`naming.go`, `enums.go`, `generate.go` in `internal/codegen`); no `strings.Fields` anywhere | forbidigo |
| Codegen resolves types through `queryGen.resolveType` | forbidigo |
| Each dialect's SQL parser is called in one place, where its depth is bounded (design 02 §3) | forbidigo |
| A loop over a map does not decide an output | `tools/maporder` |

The depguard and forbidigo rules are in `.golangci.yml`; the map-order
analyzer and the forms it accepts are in `tools/maporder/README.md`.
The analyzer judges a loop by the shape of its statements and reads no
callee, so it is a check of the forms that README lists, not a proof:
its "Limits" section names what passes unseen, and the determinism
tests (byte-identical output over repeated runs) stay required.

Rules for these checks:

- A new invariant of this kind (a package that MUST NOT import another,
  a function that MUST NOT be called) is added to the table and to the
  check in the change that introduces it.
- A finding is fixed in the code. `//nolint` for depguard or forbidigo
  and `//maporder:ok` both need a reason on the same line, and the
  reason says why the invariant holds there, not that the check is
  wrong.
- A changed rule is shown to report: plant one violation per rule,
  observe the finding, remove it. The analyzer's own forms are pinned
  by `go test -C tools/maporder ./...`.
- The exemptions are part of the rule. `strings.TrimSpace` is not
  forbidden: it is used on text no engine compares (config values,
  directive reasons, statement emptiness); text an engine compares is
  trimmed with `dialect.ASCIITrimSpace`.

## 9. Reviewer checklist

- [ ] Each new test was shown red first (bug fixes: against the unfixed code).
- [ ] Rejections asserted to code and span; accepted neighbors present.
- [ ] Every granting rule has must-stay tests; none were relaxed.
- [ ] Mutation checks listed for soundness-relevant tests; survivors explained.
- [ ] Oracles are independent of the code under test.
- [ ] Dialects whose frontends differ are each covered.
- [ ] The devdb standing suites are green, and E2E was extended where §5.2 requires (construct → generated-module loop + SQL-shape table per dialect; nullability → counterexample first).
- [ ] Zero-execution branches in soundness-critical packages are tested or justified.
- [ ] New generators have a liveness test; new fuzz targets a demonstrated kill.
- [ ] Crashers committed; design docs updated where the tests encode a decision.
