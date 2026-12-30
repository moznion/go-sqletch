# Diagnostics reference

Every sqletch diagnostic carries a stable code. **Codes are part of
the v1 compatibility surface — their meanings do not change**; message
wording may improve between releases
([compatibility](11-compatibility.md)). `--json` emits machine-readable
diagnostics with the same codes; the LSP server reports them as you
type.

Severity is `error` unless noted. Errors stop the pipeline before
code generation; the CLI exits 1 (see the CLI chapter for exit
codes).

## SQLETCH0xx — template scanning

| Code | Meaning |
| --- | --- |
| SQLETCH001 | Malformed or unterminated construct (`@if-present` without `@endif`, bad argument list, `@in` without `(:param)`, …). |
| SQLETCH002 | Guard, case, key, predicate, and parameter names must be `snake_case` identifiers. |
| SQLETCH003 | A statement without a `-- name: Name :annotation` header. Every query needs one. |
| SQLETCH004 | Two queries share a name. Names are global across all template files. |
| SQLETCH005 | A query contains more than one SQL statement. One statement per query. |
| SQLETCH006 | A construct inside parentheses or a subquery. Constructs live at the top level of the statement (rule R1); write the dynamic part as a top-level slot instead. |
| SQLETCH007 | A construct at a clause that is not one of its slots (e.g. `@if-present` in a projection, `@in` inside a guarded body). The message names the slot rules. |
| SQLETCH008 | An optional WHERE/HAVING conjunct whose body does not start with `AND`; or a `@filter-tree` that does not directly follow an unconditional `AND`, or whose conjunct continues after `@end` (its empty tree renders `TRUE`, which must substitute one whole conjunct). |
| SQLETCH009 | Malformed `@choose`/`@order-by`/`@filter-tree` structure (a `@case` outside `@choose`, empty case list, duplicate `@default`, …). |
| SQLETCH010 | A construct exceeds the shape key's encoding: more than 64 guard atoms in one query (the bitmask is 64 bits wide), more than 64 `@order-by` keys in one block, or more than 255 `@choose` cases in one block (the `@default` body counts). These are fixed compiler limits — split the query rather than expecting a knob. |
| SQLETCH011 | A positional placeholder (`$1`, `?`) in a template. Templates use `:name` parameters; the compiler owns placeholder emission. |
| SQLETCH012 | A guarded construct inside another guarded body (rule R5). Flatten: multi-param `@if-present(a, b)` expresses conjunction. |
| SQLETCH013 | More than 32767 parameters in one query. Bind plans index the params struct with an int16; a fixed compiler limit, like SQLETCH010, not a knob. |
| SQLETCH014 | An `@when` integer literal that is ambiguous or unrepresentable. A leading zero (`010`) would be read as a Go octal in the generated guard — a different value than the decimal written — so it is rejected; drop the leading zero. Likewise a run that does not fit a 64-bit signed integer is rejected. Only plain decimal integers are accepted (no `0x`/`0o`/`0b` prefixes). |
| SQLETCH015 | An `@when` string literal that is not a plain single-quoted SQL string. E-strings (`E'…'`), dollar-quoted strings (`$$…$$`), double-quoted strings (`"…"`), blob literals (`x'…'`), and backslash escapes (`'a\'b'`) keep their delimiters or escapes in the stored guard value, so the generated comparison would never match the runtime value and the guarded fragment would be silently dead. Write the intended value as a plain `'…'` literal, doubling an embedded quote to escape it (`'it''s'`). |
| SQLETCH016 | A `-- @nolint` directive that is malformed, or names a code that is not a performance lint (SQLETCHL001–L005) or that does not exist. Structural, oracle, and configuration diagnostics cannot be suppressed per query, and a suppression of nothing must not pass silently. The directive records none of its codes. |
| SQLETCH017 | A malformed `-- @timeout`: not a positive Go duration (`500ms`, `2s`) or the keyword `none`, or a second `@timeout` on the same query. Rejected rather than ignored: falling back to "no deadline" (or to `query_timeout.default`) would leave unbounded a query its author believes is bounded, and with two directives the effective deadline would depend on source order. |
| SQLETCH018 | A malformed `-- @nullable`: not `-- @nullable column_name: true` or `: false` (one lowercase result-column name per directive, a lowercase boolean), or a second `@nullable` for the same column of a query — even one that agrees. Rejected rather than ignored: silently keeping the analyzer's verdict would generate a type its author believes was overridden, and with two directives the effective one would depend on source order. |
| SQLETCH020 | A `.go` file listed in a target's `queries:` does not parse. Templates are read syntactically, so the file must at least be valid Go syntax (it need not type-check). |
| SQLETCH021 | `//sqletch:query` on something other than a `const` declaration. A const is what makes the verified SQL the SQL that runs. |
| SQLETCH022 | A `//sqletch:query` const whose value is not a single raw (backquoted) string literal. Interpreted strings process escapes and concatenations have no contiguous source range, so template spans could not point back at the file. |
| SQLETCH023 | A `//sqletch:query` const that declares no value, or more names than values. |
| SQLETCH024 | A lone carriage return (a CR not followed by LF) outside a string literal or quoted identifier, on any dialect. Database engines disagree on whether it ends a `--` line comment (PostgreSQL ends it there; MySQL and SQLite read on to the next LF), so text after it could be live SQL to sqletch but a comment to the engine — a policy conjunct sqletch credits or weaves would silently not apply. Convert the file's line endings to LF (CRLF is also accepted); a CR inside a string literal is fine. |

## SQLETCH1xx — structural rules

| Code | Meaning |
| --- | --- |
| SQLETCH100 | A verified rendering does not parse under the dialect grammar. The span maps back to the template text at fault. |
| SQLETCH101 | An optional join is neither `INNER` nor `LEFT` (rule R2): `RIGHT`/`FULL`/`CROSS` would change other rows' presence or nullability per shape. |
| SQLETCH102 | A fragment is not exactly one complete AST node for its slot (rule R1) — e.g. two conjuncts in one `@if-present`, a sort key that parses as two. |
| SQLETCH103 | The query is not exactly one `SELECT`/`UPDATE`/`INSERT`/`DELETE`. |
| SQLETCH110 | A `@if-present` guard names a parameter that is required anyway, or a `@when` compares against a value the parameter always has (rule R9): the guard is vacuous. |
| SQLETCH111 | A guard parameter that never binds inside its own guarded fragments (rule R9): presence would have no observable meaning. |
| SQLETCH112 | A control parameter (`@choose`/`@order-by`/`@filter-tree`) also used as a `:name` bind (rule R9). Control values select shapes; they never travel to the database. |
| SQLETCH113 | Every conjunct of a WHERE/HAVING is optional (rule R6). Add the explicit `TRUE` anchor (`sqletch fmt` inserts it). |
| SQLETCH114 | An unqualified column reference matches more than one relation in some shape. Qualify it. |
| SQLETCH115 | A reference into an optional join's columns outside fragments sharing that guard (rule R3): the column vanishes in shapes where the join is absent. |
| SQLETCH116 | A planner-sensitive combination (e.g. a locking clause with an optional `LEFT JOIN`) whose semantics silently differ per shape. |
| SQLETCH117 | `SELECT *` (or `t.*`) would include an optional join's columns (rule R2): the result shape must be constant across shapes. |
| SQLETCH118 | Every `SET` item (or `INSERT` list item) is optional (rule R6): the minimal shape would be syntactically invalid. Keep one unconditional item. |
| SQLETCH119 | `INSERT` guarded column/value pairing is broken (rule R7): for each guard set, column items and `VALUES` items must be equinumerous, positionally aligned, and at the tail of their clauses. |
| SQLETCH120 | A parameter bound by `@in` (a variable-arity list) is also bound as a plain scalar value (rule R9): the scalar placeholder would receive the whole list and fail at runtime on expanding dialects. Use distinct parameter names for the list and the scalar bind. |
| SQLETCH122 | `@order-by` under `DISTINCT ON` (PostgreSQL): validity there depends on the sort prefix, which reordering breaks. Use `@choose` with whole verified cases instead. |
| SQLETCH123 | The skeleton uses `FETCH FIRST … WITH TIES`, so `ORDER BY` may never vanish: the `@order-by` needs a `@default`. |
| SQLETCH124 | A query touches a policy-designated table without the policy's scoping conjunct present in every reachable shape (in WHERE, or in the relation's own `ON` clause for a null-extended outer-join occurrence), and carries no opt-out. A hand-written copy inside `@if-present` does not count — it vanishes in guard-off shapes. Neither does one on a table with a column alias list (`orders AS o(x, y)`), where the column name may name another column. |
| SQLETCH125 | A policy applies to this query but cannot be woven: the designated table sits in a position sqletch cannot scope (inside a SELECT-list, `ORDER BY`, `ON` or other non-WHERE/HAVING subquery, an `ARRAY` subquery, a subquery inside an `@if-present`/`@when`/`@choose` body, any subquery of an UPDATE/DELETE/INSERT, a `WITH RECURSIVE` body, or — on MySQL/SQLite — any subquery/CTE; read by a `TABLE`/`VALUES` set-operation operand, joined with `USING`/`NATURAL` on a null-extended side, on such a side with an `ON` that is not certainly its own join's (a `CROSS JOIN` or `NATURAL` join next to it, a side its own join preserves) or whose end is not certain, introduced by a guarded join, inside a join group with its own alias `(… JOIN …) AS j`), it has a column alias list (`orders AS o(x, y)`, or `(… JOIN …) AS j(x, y)` around it), its bound name is not a bare identifier, or the query declares a conflicting type for the policy parameter. Opt out explicitly (`-- @policy-optout`) or restructure. |
| SQLETCH126 | A `-- @policy-optout` names a policy that does not exist, or one that does not apply to this query. Renaming a policy can never silently disarm its opt-outs. |
| SQLETCH127 | A policy declared with `require_annotation: true` applies to this query, but the query carries neither `-- @policy-apply` nor `-- @policy-optout` for it. Scoping is never in doubt — the conjunct is woven either way — but the key demands the template say so. |
| SQLETCH134 | A query reads or writes a view over a policy-designated table (directly or through other views), where the policy cannot be woven. Add the view to the policy's `tables:` (it must expose the columns the predicate names), read the table directly, or opt out. Also raised when the schema snapshot does not say what the view reads: run `sqletch generate` against the dev database to record it. On PostgreSQL also raised for a table that shares rows with a designated table through inheritance or partitioning (a child or partition, a parent, a table with a child in common): list every table of the hierarchy in `tables:`, read the designated table, or opt out. And for any undesignated table when the snapshot does not record inheritance: run `sqletch generate` against the dev database. |

### Performance lints (SQLETCHLnnn, opt-in warnings)

A separate axis from the rules above, with its own code space: these
run only when enabled (`lint: true` in [sqletch.yaml](05-config.md), or
`--lint` on `generate`/`check`), never fail a run, and never affect
what is verified or generated. Each is a whitelist that flags only the
unambiguous form. Suppress one per query with
`-- @nolint CODE (reason)` ([annotations](03-annotations.md)). Usage,
CI gating, and each lint's examples, rewrites, and limits are in
[the performance-lints chapter](14-performance-lints.md).

| Code | Meaning |
| --- | --- |
| SQLETCHL001 | *(warning)* A WHERE/JOIN ON comparison wraps the column in a function or cast (`lower(email) = :e`, `created_at::date = :d`, `CAST(id AS text) = :x`) against a column-free value: an index on the plain column cannot serve it. Compare the bare column and transform the parameter instead (`created_at >= :day_start AND created_at < :day_end`); if an expression index on exactly that expression exists, `@nolint` it. HAVING and an aggregate's `FILTER (WHERE …)` are not checked (no index applies to rows already fetched or grouped). |
| SQLETCHL002 | *(warning)* A `LIKE`/`ILIKE` pattern provably starts with `%` or `_` (`'%' \|\| :q`, `'%foo'`, `CONCAT('%', :q)`): a B-tree index serves only a known prefix, so every row is matched. A bare `:q` pattern is never flagged. |
| SQLETCHL003 | *(warning)* A `:many` SELECT has a reachable shape without `LIMIT`/`FETCH FIRST`: the result and the slice the generated method builds grow with the table. Add `LIMIT :limit` (paginate by key), or `@nolint` it when the result is bounded by the data model (e.g. one row per status). |
| SQLETCHL004 | *(warning)* OFFSET pagination with a non-constant offset (`OFFSET :offset`, MySQL/SQLite `LIMIT :off, :n`): the database produces and discards every skipped row, so deep pages cost linearly more. Paginate by key (`@if-present(after_id) AND id > :after_id @endif … LIMIT :limit`). |
| SQLETCHL005 | *(warning)* A column is compared with a parameter whose type makes the engine convert the column on every row: on PostgreSQL an integer column vs a `numeric`/float parameter (`id = :p::numeric`); on MySQL a string column vs a numeric parameter (`code = :p` with `-- @param p: bigint`). Index-safe cross-type pairs (int4 vs int8, date vs timestamp, …) are never flagged, and SQLite never is (a bound parameter takes the column's affinity). Bind at the column's type. Catalog-dependent: runs only when the catalog is available. |
| SQLETCHL006 | *(warning)* An `@nolint` names a lint that does not fire on this query. A stale suppression would hide that lint's next regression; remove the code from the directive. |

## SQLETCH2xx — type oracle

| Code | Meaning |
| --- | --- |
| SQLETCH200 | The connected server's version does not match the pinned `server_version`. Fix the pin or the DSN. |
| SQLETCH201 | The database cannot determine a parameter's type. Add an explicit cast (`:param::text`) — the hint shows where. |
| SQLETCH202 | Prepare/describe failed: the database rejected a verified rendering (unknown column/table, type mismatch, …). The span maps the database's error position back into the template. |
| SQLETCH203 | The committed cache was generated against a different server version than the one now connected. Only runs that contact a server can see this (a cache miss, `generate`, or `check --exhaustive`); a warm offline `check` stays offline. Regenerate the cache against one server, or pass `--allow-server-drift` to accept the mix (the record is then rewritten and the diagnostic downgraded to a warning). |
| SQLETCH204 | sqletch refused to reset the schema of the database at a user-supplied `database.dsn`. Because it drops the schema (all tables) before applying it, that is safe only for a disposable database, and a `database.dsn` comes from the repo. Leave `database.dsn` empty to use a disposable container/temp file (always reset), or point it at a throwaway database and pass `--allow-destructive` to confirm. A database sqletch provisioned itself is never gated. |
| SQLETCH206 | The MySQL dev database session runs with a `sql_mode` that changes how the server parses a statement (`ANSI_QUOTES`, `NO_BACKSLASH_ESCAPES`, `PIPES_AS_CONCAT`, `HIGH_NOT_PRECEDENCE`, `IGNORE_SPACE`; the message names the ones found). sqletch reads every statement under the default `sql_mode`, so the server's types and plans would belong to other statements than the templates'. Refused before the schema is reset or anything is described. The dev database connection takes its session mode from the server's global `sql_mode`, not from `database.dsn`: remove the mode there, or leave `dsn` empty to use a disposable container. |
| SQLETCH210 | Two renderings disagree on the result columns (name, order, or type). Usually a `@choose` case changing the projection's types, or a projected parameter without a cast whose type changes when an optional fragment is absent; the message then names the shape. |
| SQLETCH211 | Renderings disagree on one parameter's type (the same `:param` used in incompatible positions). PostgreSQL infers the type from the fragments that are present, so `u.due_on < :at` compares as `date` when the optional join with `m.joined_at <= :at` is absent and as `timestamptz` when it is not. Write the same explicit cast at every occurrence (`:param::timestamptz`). |
| SQLETCH212 | *(warning)* An optional `INSERT` column is `NOT NULL` without a default: omitting it fails at runtime. |
| SQLETCH213 | A `-- @param` annotation disagrees with the type the oracle inferred (Tier 1). The oracle types the rendering, so a wrong annotation would otherwise be invisible until execution; the message spells the inferred type's writable name. |
| SQLETCH214 | The native-inference oracle (`database.oracle: native`) refuses a query construct outside its modeled subset — a subquery, an expression column without an `AS` alias and `-- @column` annotation, or a column type whose wire form it cannot reproduce. The native backend never guesses: bring the construct into the subset as the hint shows, or switch to `database.oracle: server`. |
| SQLETCH215 | The native catalog builder refuses a schema DDL statement outside its subset (anything but `CREATE TABLE`, `DROP TABLE`, and no-op statements — e.g. `ALTER TABLE`, `CREATE VIEW`, generated columns). Consolidate the schema into plain `CREATE TABLE` files, or switch to `database.oracle: server`. |
| SQLETCH216 | A `-- @column` annotation disagrees with the type the oracle reported for that column. The oracle wins, never the annotation — under the native backend annotations *supply* expression-column types, so whenever an oracle answer is available to check them against, a wrong one must be loud (the SQLETCH213 rule applied to columns). |

## SQLETCH3xx — configuration and code generation

| Code | Meaning |
| --- | --- |
| SQLETCH300 | `sqletch.yaml` is unreadable or contains unknown keys (strict decoding). |
| SQLETCH301 | `sqletch.yaml` field validation (unsupported dialect, missing `server_version`, both `server_version` and `server_version_file`, an unreadable version file, a version outside the image-tag alphabet, …). |
| SQLETCH302 | Static expansion would exceed `static_expansion.max_shapes`; the query's shape space is unbounded (`@filter-tree`, `@in` on expanding dialects); or the query's verification rendering set exceeds `verification.max_shapes` and is refused before it is materialised (reduce the `@choose`/`@order-by`/`@filter-tree` blocks or raise the budget). |
| SQLETCH303 | A policy declaration in `sqletch.yaml` is malformed (bad name, empty or non-identifier `tables`, unknown `applies_to` kind, …), or its predicate does not parse as one complete boolean expression in the dialect. |
| SQLETCH304 | Shape enumeration stopped at its cap. Under `check --exhaustive` the cap is `verification.max_shapes` and the query is left unverified — raise the key. Under `sqletch explain` it is `--max-shapes` (or the mode's default): a **warning** for `--enumerate`, which only ever offered to print what it could, and an **error** for `--analyze`, whose plans would otherwise be read as covering the shape space. In every case shapes are enumerated in guard-bitmask order, so the ones left out are the later guard combinations, not a random sample. |
| SQLETCH306 | `cache.path`, a target's `output.path` (after `$n` substitution), or a `targets[].queries` pattern escapes the project directory. A **relative** path climbing out with `..` is an **error** (refused: a cloned repository could otherwise redirect sqletch's writes to arbitrary locations); an **absolute** path is a **warning** (a deliberate operator choice — generation still proceeds, but stale `*.gen.go` files there are not cleaned up). Keep the path inside the project to silence it. `server_version_file` is held to the same boundary for READING, and there an absolute path is an **error** too: no workflow needs a version file outside the repository. |
| SQLETCH307 | A result column's name does not map to a valid Go identifier — an oracle column or quoted alias carrying spaces, punctuation, or other non-identifier text (e.g. `AS "user name"`). Emitting it verbatim would break the generated struct (or, for hostile input, splice arbitrary text into it), so it is refused rather than surfacing later as an opaque gofmt failure. Give the column an `AS` alias — or, for an expression column on a Tier 2 dialect, a `-- @column` name — that forms a valid Go identifier. |
| SQLETCH308 | A glob-matched template file could not be read (permission denied, a broken symlink). Under `sqletch generate`/`check` this fails the run; in the language server it degrades to this per-file diagnostic so one unreadable file does not freeze diagnostics for the rest of the workspace. Fix the file's permissions or the broken link. |
| SQLETCH310 | Generated Go identifiers collide (two queries or columns mapping to the same name — including a query named `ExplainFoo` next to a query `Foo`, whose generated `ExplainFoo` method it would redeclare). Rename or alias one. |
| SQLETCH311 | No Go mapping for a database type. Cast to a supported type, or on Tier 2 dialects add/fix the `-- @param` / `-- @column` annotation. PostgreSQL enums need no cast — they map to a generated named type ([Dialects](04-dialects.md#postgresql)); arrays of enums, domains, composite and range types still do (e.g. `CAST(:p AS text)::my_domain`). |
| SQLETCH312 | A nullability override — an `overrides` entry in sqletch.yaml (reported at the config file) or a `-- @nullable` directive (reported at the directive) — names no result column of its query: the override is dead. Fix the typo or update it after renaming an output alias. A warning. |
| SQLETCH313 | A nullability override (`overrides` entry or `-- @nullable` directive) matches several same-named result columns; overrides are name-keyed and force all of them. Give the columns distinct output aliases and override the intended one. A warning. |
| SQLETCH314 | A template file is claimed by two `targets` entries (they resolve to different output paths). A query belongs to exactly one generated package, so the file's package would be ambiguous. Narrow one entry's patterns. |
| SQLETCH315 | Two `targets` entries generate into the same output path with different `package` names — one directory is one Go package. Give them distinct paths, or the same package name (then they merge into one package). |
| SQLETCH316 | A `targets[].queries` pattern matched no file. A **warning**, not an error: in a monorepo a captured directory may not exist yet, and a target whose patterns all match nothing simply generates no package. Check the pattern for a typo. |
| SQLETCH317 | An `overrides` or `static_expansion.queries` entry names a query that exists in several targets. Both key on a query NAME, which is unique only within a target, so the entry applies to all of them. Rename one of the queries if only one was meant. |
| SQLETCH318 | `query_timeout.default` is not a positive Go duration. A zero or negative deadline would fail every generated call before it reaches the database, and an unparsable value must not silently mean "no default". Use a value such as `2s`, or remove the key for no default deadline. |
| SQLETCH319 | A result column's nullability is forced twice: by an `overrides` entry in sqletch.yaml AND by a `-- @nullable` directive on the same query and column. An error even when the two agree — each column has exactly one declaration, so the two can never silently drift apart on a later edit. Reported at the directive; delete either the directive or the config entry. |
| SQLETCH320 | **Warning.** A PostgreSQL enum's labels do not map to distinct Go identifiers (two labels differing only in case or punctuation, like `in-progress` / `in_progress`, or a label with no letter or digit), so its generated type carries no label constants. The type itself still works: convert the label text, `gen.Status("in-progress")`. Rename the labels to get constants. |
| SQLETCH321 | A PostgreSQL `database.dsn` is refused by the dev-database DSN policy. The DSN comes from the committed `sqletch.yaml` — the repository author's choice — while the driver fills whatever it omits from *your* environment, so sqletch accepts only `host`, `port`, `dbname`, `user`, `password`, `sslmode`, `connect_timeout` and `application_name`, and exactly one host. Keys such as `passfile`, `service`, `servicefile`, `sslkey`, `sslcert`, `sslrootcert`, `sslpassword`, `hostaddr`, `require_auth`, `target_session_attrs` or runtime parameters would let the repository make the driver read local credential/service/TLS files, redirect the connection, or relax authentication; a host list would offer the same password to every host. Remove the key (set service/passfile in your own shell environment instead) or name a single host. Related rule, not a diagnostic: a password from `PGPASSWORD`/`.pgpass`/a service file is used only for a loopback host; any other host gets only a password written in the DSN, over SCRAM-SHA-256. |
| SQLETCH322 | A SQLite schema file names a database file or redirects where the engine writes: `ATTACH`/`DETACH`, `VACUUM` (`VACUUM INTO` writes a new file; plain `VACUUM` attaches one internally), or `PRAGMA temp_store_directory`/`data_store_directory`. The SQLite engine runs in-process with your filesystem — unlike PostgreSQL/MySQL, whose DDL runs in a throwaway container — so a repo-controlled schema could otherwise create or overwrite files outside the project, bypassing SQLETCH306. Refused before the file is opened; reported at the statement. Declare every table in the main database. (The same statements in a query are refused by the oracle as SQLETCH202.) |
