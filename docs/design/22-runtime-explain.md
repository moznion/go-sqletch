# sqletch Design — 22: Runtime EXPLAIN (`Explain<Query>`)

Status: **implemented** (2026-10-02). Adds to design 06 (generated API)
and the runtime package's USER API. Additive: no existing generated
signature changes (one `argIdent` reservation, §6).

## 1. Problem

`sqletch explain --analyze` plans every shape against the *dev*
database with all parameters NULL. What it cannot show is the plan of
the statement an application actually sends, with the application's
values, against a real (staging, production-like) database — the plan
that matters when a query is slow. Today a user reproduces that by
copying `OnQuery`'s SQL by hand, re-deriving the bind values, and
prefixing `EXPLAIN` themselves.

## 2. Decisions (owner, 2026-10-02)

| Question | Decision |
|---|---|
| Shape of the feature | **Explicit call API**: every query gets a generated `Explain<Query>` method that EXPLAINs instead of executing. (Not an auto-explain hook.) |
| `ANALYZE` | **Supported**; statements run inside a transaction (or savepoint) that is **always rolled back**. |
| Output | **Text or JSON**, a closed choice. |
| Generation | **Always emitted** (no config knob, no build tag). |

## 3. Generated API

For a query `SearchUsers` the generator emits, next to the query method:

```go
func (q *Queries) ExplainSearchUsers(ctx context.Context, /* required args… */
	arg SearchUsersParams, opts runtime.ExplainOptions) (runtime.Plan, error)
```

The parameter list is the query method's, plus a trailing `opts`.
Required arguments (policy-woven parameters, `@filter-tree!`) stay
required: an explain of a policy-scoped query is an explain of the
scoped statement.

`Explain<Query>` methods are **not** part of `Querier`: `Querier`
exists for mocking, and adding methods to it would break every
existing mock implementation. They are a diagnostic surface.

### 3.1 Runtime types (USER API)

```go
type ExplainFormat uint8
const ( ExplainText ExplainFormat = iota; ExplainJSON )

type ExplainOptions struct {
	Analyze bool          // execute (inside a rolled-back tx) and report actuals
	Format  ExplainFormat // zero value = text
}

type Plan struct {
	Query     string        // query name
	ShapeKey  string        // canonical shape key (same as OnQuery's)
	SQL       string        // composed statement — byte-identical to what Query() sends
	Statement string        // what was sent: the EXPLAIN prefix + SQL
	Format    ExplainFormat
	Analyzed  bool
	Output    string        // the plan (text or a JSON document)
}

var ErrExplainUnsupported // option combination the dialect cannot express
var ErrExplainNoTx        // Analyze, but the DBTX cannot open a tx/savepoint
var ErrExplainRollback    // the rollback after an Analyze failed (§6.2)
var ErrExplainRollbackAbandoned // beside it: that rollback is still running

const ExplainRollbackTimeout = 30 * time.Second // deadline of that rollback
```

`runtime.ExplainStatement(dialect, opts, sql)` builds `Statement`; it,
`ExplainDialect`, `SQLitePlan` and the functions of §6
(`ExplainSavepoint`, `ExplainOwnTx`, `ExplainRollback`,
`ExplainDetachedRollback`) are part of the GENERATED-CODE CONTRACT.

### 3.2 Codegen plumbing

`codegen.Options.Explain` (a `runtime.ExplainDialect`) selects the
db.gen.go back end; the CLI driver table sets it per dialect. Zero is
accepted only with `StyleDollar` (PostgreSQL) — MySQL and SQLite share
`StyleQuestion`, so a zero there is an internal error rather than a
guess — and a dialect that contradicts the style is refused likewise.

## 4. Soundness: the EXPLAIN statement is still constant composition

The statement sent is `prefix + SQL` where

- `SQL` comes from **the same generated preamble** the query method
  uses (codegen emits both from one writer, `writePreamble`): the
  same shape-key derivation, the same `@choose`/`@order-by`/
  `@filter-tree!` rejections, the same `q.cache` lookup, the same
  bind resolution. So `Plan.SQL` is byte-identical to the SQL the
  query method would execute for those arguments, and the bind list is
  identical too. A codegen test pins the textual identity of the two
  preambles per query kind.
- `prefix` is one of a **closed set of constants** in
  `runtime.ExplainStatement`, selected by `(dialect, Analyze, Format)`.
  There is no free-form option string: a caller cannot inject SQL
  through `ExplainOptions`. Invalid enum values are
  `ErrExplainUnsupported`.

So the runtime premise "deterministic composition of pre-verified
constant fragments, user values only through binds" is preserved. The
prefix is not oracle-verified per shape, but the oracle's plan check
already EXPLAINs every verified rendering (PG `GENERIC_PLAN`, MySQL
`EXPLAIN`, SQLite `EXPLAIN QUERY PLAN`), so the wrapped statement is
known to be explainable.

## 5. Dialects

| | Text | JSON | Analyze |
|---|---|---|---|
| PostgreSQL | `EXPLAIN ` | `EXPLAIN (FORMAT JSON) ` | `EXPLAIN (ANALYZE) ` / `EXPLAIN (ANALYZE, FORMAT JSON) ` |
| MySQL | `EXPLAIN FORMAT=TREE ` | `EXPLAIN FORMAT=JSON ` | `EXPLAIN ANALYZE ` / `EXPLAIN ANALYZE FORMAT=JSON ` |
| SQLite | `EXPLAIN QUERY PLAN ` | same, rows rendered as JSON | `ErrExplainUnsupported` (no such facility) |

- PostgreSQL output rows are joined with `\n` (text) or are the single
  JSON document. Real binds: no `GENERIC_PLAN` needed (that was for
  the param-less oracle).
- MySQL text uses `FORMAT=TREE`, matching `sqletch explain --analyze`.
  Measured on 8.4: single-table `UPDATE`/`DELETE` print
  `<not executable by iterator executor>` in TREE form — use JSON for
  those. `EXPLAIN ANALYZE FORMAT=JSON` is refused by 8.4's default
  `explain_json_format_version=1` (ERROR 1235); sqletch does not
  second-guess the server, the driver error is returned as-is.
- SQLite `EXPLAIN QUERY PLAN` rows `(id, parent, notused, detail)` are
  rendered by `runtime.SQLitePlan`: text = `detail` indented two spaces
  per tree depth (rows in engine order); JSON =
  `[{"id":…,"parent":…,"detail":…}]`. Deterministic for identical rows.

## 6. ANALYZE always runs inside a rolled-back transaction

The owner decision was "DML is rolled back". The implementation
**wraps every `Analyze` call**, not only DML: a `SELECT` can call a
volatile function with side effects, and statement-kind detection would
be one more thing to get wrong. The cost (a transaction around a
diagnostic call) is irrelevant.

- pgx, Conn / Pool / pgxpool.Conn: the DBTX is asserted to
  `interface{ Begin(context.Context) (pgx.Tx, error) }`; `Begin` +
  `Rollback`.
  `pgx.Tx` (checked first, since it has `Begin` too): `SAVEPOINT` /
  `ROLLBACK TO SAVEPOINT` / `RELEASE SAVEPOINT` on the caller's
  transaction, never `Tx.Begin`. pgx names the savepoint of
  `Tx.Begin` `sp_<n>` and leaves it set after the rollback, where it
  hides a savepoint of that name the caller holds.
- database/sql (`*sql.DB`, `*sql.Conn`): `BeginTx` + `Rollback`.
  `*sql.Tx`: `SAVEPOINT` / `ROLLBACK TO SAVEPOINT` /
  `RELEASE SAVEPOINT`, so the caller's transaction stays usable.
- Both savepoint paths take their three statements from
  `runtime.ExplainSavepoint`, which names the savepoint anew on every
  call: `sqletch_explain_` followed by 32 random hexadecimal digits (48
  bytes, an unquoted identifier within PostgreSQL's 63-byte and MySQL's
  64-character limits). MySQL replaces a savepoint whose name is set
  again, and PostgreSQL hides the older one until the newer is
  released, so a fixed name would take away a savepoint of that name
  the caller holds. Like the EXPLAIN prefix, the statements are built
  by the runtime from a constant and characters it generates, never
  from caller text, and generated code holds no savepoint SQL of its
  own. The prefix `sqletch_explain_` is reserved for sqletch.
- The savepoint sequence is three statements on the caller's
  transaction, and neither driver makes a sequence atomic: `*sql.Tx`
  serializes single calls only. The contract is therefore the
  caller's: during an `Analyze` call on a `WithTx` value the
  transaction is used for nothing else — no query, no other `Explain`,
  no `Commit` or `Rollback` — until the call returns. The generated
  `WithTx` and `Explain<Query>` comments and `ExplainOptions.Analyze`
  state it.
- Any other DBTX: `ErrExplainNoTx` — never an un-wrapped ANALYZE.
- Every scope ends through `runtime.ExplainRollback` (§6.2).

Rollback does not undo non-transactional effects (sequence advances,
MyISAM tables, external side effects of functions). Documented.

### 6.1 The query's deadline applies (design 23)

`Explain<Query>` emits the same `-- @timeout` / `query_timeout.default`
deadline as the query method (`queryGen.writeTimeout`, one writer),
after the preamble and the `key.Trees` assignment and right before the
`q.explain` hand-off — so it bounds the transaction begin, the EXPLAIN
round trip and the row scan. With `Analyze` the statement really runs:
an ANALYZE must not be the one way to execute a deadline-bound query
without its deadline. It applies to plain EXPLAIN as well, for one
rule rather than a mode-dependent one. `@timeout none` (or no
effective deadline) emits nothing, as for the query method (design 23
D6). Expiry surfaces exactly as design 23 §5 tabulates per driver, and
the rollback still runs (§6.2). Where the driver keeps the connection
(pgx with `CancelRequestContextWatcherHandler`), the rollback succeeds
and the expiry error is all the caller sees. Where the driver closes
the connection on expiry (pgx by default, go-sql-driver/mysql), the
rollback cannot be sent: the server discards the transaction with the
connection, and the caller gets the expiry error joined with
`ErrExplainRollback`. A caller's `*sql.Tx` that was begun under the
expired context is ended by database/sql itself; the savepoint
statements then return `sql.ErrTxDone`, which is reported the same way
(§6.2).

### 6.2 The rollback is bounded and its failure is always reported

The generated `explain` helper hands the rollback to
`runtime.ExplainRollback(ctx, err, rollback)`, which decides the
call's error. Generated code holds no cleanup logic of its own.

- **The cleanup context.** The rollback runs under
  `context.WithTimeout(context.WithoutCancel(ctx),
  runtime.ExplainRollbackTimeout)`: a cancelled or expired call still
  rolls back, and a connection that hangs does not hold the call
  forever.
- **A rollback that takes the context is waited for.** The savepoint
  statements on a caller's `pgx.Tx` or `*sql.Tx` and pgx's
  `Tx.Rollback` take the cleanup context, and `ExplainRollback` calls
  them on the caller's goroutine. When the call returns, the rollback
  has returned: sqletch never uses a caller's transaction or connection
  from a second goroutine (a `pgx.Tx` does not allow concurrent
  calls). The deadline holds because pgx and database/sql drivers end
  a statement whose context expires.
- **Only sqletch's own database/sql transaction can be abandoned.**
  `sql.Tx.Rollback` takes no context, so the generated code wraps it
  in `runtime.ExplainDetachedRollback`, which runs it on a goroutine
  and returns at the deadline. The call then carries
  `ErrExplainRollbackAbandoned` beside `ErrExplainRollback`, and the
  rollback is still running; it ends when the driver returns. Nothing
  but sqletch holds that transaction, so no caller can use it
  meanwhile. Its connection stays in use until then: database/sql
  makes the next call on a caller's `*sql.Conn`, and `DB.Close`, wait
  for it. The sentinel is what tells this case apart; a
  `context.DeadlineExceeded` in the joined error can come from the
  EXPLAIN itself.
- **The deadline is 30 seconds** (`runtime.ExplainRollbackTimeout`, a
  constant, not configurable). A rollback is one round trip on
  PostgreSQL, while InnoDB undoes the statement's writes row by row, so
  the deadline must cover the rollback of what a diagnostic ANALYZE
  wrote. It is not derived from `-- @timeout`: that deadline has
  usually expired when the cleanup starts.
- **A failed rollback is always reported.** When the rollback (or, on
  a savepoint, its `ROLLBACK TO SAVEPOINT` or `RELEASE SAVEPOINT`)
  returns an error or does not finish by the deadline, the call
  returns `ErrExplainRollback` wrapping that error, joined with the
  EXPLAIN's error when the EXPLAIN failed as well. `errors.Is` and
  `errors.As` reach every one of them; no `Plan` is returned. The
  sentinel means: the explained statement may not have been rolled
  back. Inside a caller's transaction the caller must not commit and
  rolls that transaction back itself, which is an ordinary sequential
  call because the failed rollback has returned.
- **A rollback that succeeds changes nothing**: the EXPLAIN's error is
  returned as the driver produced it (design 23).
- **database/sql never ends sqletch's own transaction.** When the
  context a `*sql.Tx` was begun under ends, database/sql rolls the
  transaction back on a goroutine of its own and drops that rollback's
  error; it keeps the connection in the pool when the driver can reset
  a session (`driver.SessionResetter` and `driver.Validator`, as
  go-sql-driver/mysql). A failed rollback would then go unreported.
  The generated code therefore begins its own transaction through
  `runtime.ExplainOwnTx`: `BeginTx` gets a context that carries the
  call's values and follows the call's context only until `BeginTx`
  has returned. Afterwards only the generated rollback ends the
  transaction, and its result reaches `ExplainRollback`. The EXPLAIN
  statement and the row scan still take the call's context, so they
  are cancelled when it is. When the call's context ends before
  `BeginTx` has returned, the call returns that context's error and
  uses no transaction; one that was begun is rolled back by
  database/sql, and nothing ran in it.
- **`sql.ErrTxDone` is reported like any other error.** It says that
  the transaction has ended, not how: a caller's `*sql.Tx` may have
  been committed from another goroutine while the EXPLAIN ran, or
  rolled back by database/sql when the context it was begun under
  ended, with that rollback's error dropped. When a savepoint
  statement returns it, the call returns `ErrExplainRollback` wrapping
  `sql.ErrTxDone` and no `Plan`. sqletch's own transaction cannot
  return it (previous item).

## 7. Observability

`Explain<Query>` calls neither the `OnQuery` hook nor the observer's
exec/reject events: it is not an execution of the query. It does go
through the composed cache (that is what makes `Plan.SQL` identical),
so a cache observer sees its compose hit/miss like any lookup.

## 8. Name space

- A query `Foo` generates method `ExplainFoo`. A second query literally
  named `ExplainFoo` would declare the method twice: SQLETCH310
  (`CodeNameCollision`), pointed at the `ExplainFoo` query's header.
- The db.gen.go helpers `explain` and `explainTx` join
  `queriesMethodNames` (SQLETCH307 for a query of that name).
- `opts` joins `argIdent`'s reserved locals (a required argument named
  `opts` becomes `optsArg`, in both methods — the query method's
  signature changes only for that spelling).

## 9. Tests (written first)

- runtime: `ExplainStatement` table over dialect × Analyze × Format,
  invalid enums, SQLite analyze refusal; `SQLitePlan` text/JSON.
- codegen: methods emitted for every annotation and every preamble kind
  (plain, `@choose`/`@order-by`, filter-tree / filter-tree!, static
  expansion, question style); preamble textual identity with the query
  method; not in `Querier`; SQLETCH310 for `Foo` + `ExplainFoo`;
  `opts` reservation; generated packages compile.
- devdb E2E per dialect through the generated module: `Plan.SQL`
  equals the `OnQuery` SQL of the real call; text and JSON (valid JSON)
  outputs; PG ANALYZE of an `UPDATE` leaves the row unchanged, from a
  Conn and from inside a caller's Tx (which stays usable); MySQL
  ANALYZE from `*sql.DB` and `*sql.Tx`; SQLite ANALYZE →
  `ErrExplainUnsupported`. The rollback rules (§6.2):
  `TestExplainRollback_*` and `TestExplainDetachedRollback_*`
  (runtime: joined errors, the cleanup context, a context rollback
  that has returned when the call returns, an abandoned rollback that
  is still running after the call returned and finishes later),
  `TestExplainOwnTx_*` (the context sqletch's own database/sql
  transaction is begun under) and
  `TestGenerate_ExplainRollbackFaults` (generated code run against a
  fake pgx DBTX and a database/sql driver stub, all four scopes, plus
  a caller's `*sql.Tx` that ends with the call's context or is
  committed while the EXPLAIN runs);
  `TestQueryTimeout{Postgres,MySQL}` pin the lost rollback after an
  expiry that closed the connection. The deadline (§6.1) is pinned in codegen
  (`TestGenerate_ExplainTimeout`) and against real engines in
  `TestQueryTimeout{Postgres,MySQL}` (an ANALYZE of the slow statement
  expires with the driver's documented error).
