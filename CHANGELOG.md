# Changelog

## [v0.0.16](https://github.com/moznion/go-sqletch/compare/v0.0.15...v0.0.16) - 2027-01-02

- docs: bring CLAUDE.md up to date with v0.0.15 by @moznion in https://github.com/moznion/go-sqletch/pull/364

## [v0.0.15](https://github.com/moznion/go-sqletch/compare/v0.0.14...v0.0.15) - 2027-01-02

- fix(check): keep the column's name in the SQLETCH135 hint by @moznion in https://github.com/moznion/go-sqletch/pull/313
- fix(template): keep the newline that ends a body's trailing line comment by @moznion in https://github.com/moznion/go-sqletch/pull/314
- fix(policy): count square brackets and braces as nesting in the clause scanners by @moznion in https://github.com/moznion/go-sqletch/pull/315
- fix(runtime): a combination without operands never opts out of a filter tree by @moznion in https://github.com/moznion/go-sqletch/pull/316
- fix(devdb): run a SQLite DSN's _pragma only after the reset guard by @moznion in https://github.com/moznion/go-sqletch/pull/317
- fix(sqlite): refuse the engine's own bind variables in templates by @moznion in https://github.com/moznion/go-sqletch/pull/318
- fix(rules): a @key body must stay a sort key with DESC appended by @moznion in https://github.com/moznion/go-sqletch/pull/319
- chore: remove the committed wasm-oracle binary by @moznion in https://github.com/moznion/go-sqletch/pull/320
- docs: add a security policy by @moznion in https://github.com/moznion/go-sqletch/pull/321
- feat(codegen)!: one filter-tree type per query by @moznion in https://github.com/moznion/go-sqletch/pull/322
- fix(scanner): anchor the end of a guarded fragment by @moznion in https://github.com/moznion/go-sqletch/pull/323
- feat(check): report generated code that generate would change (SQLETCH323) by @moznion in https://github.com/moznion/go-sqletch/pull/324
- fix(codegen): keep database names inside generated comments by @moznion in https://github.com/moznion/go-sqletch/pull/325
- fix(devdb): apply the user-DSN guard when the schema files hold no statement by @moznion in https://github.com/moznion/go-sqletch/pull/326
- fix(cli): open a relative SQLite file: DSN under the project by @moznion in https://github.com/moznion/go-sqletch/pull/327
- feat(check): --exhaustive re-verifies the committed cache (SQLETCH205) by @moznion in https://github.com/moznion/go-sqletch/pull/328
- fix(nullability): RETURNING old/new can be all NULL on PostgreSQL 18 by @moznion in https://github.com/moznion/go-sqletch/pull/329
- fix(postgres): a NOT VALID not-null constraint does not make a column non-null by @moznion in https://github.com/moznion/go-sqletch/pull/330
- fix(policy): a policy parameter shares a name only with a plain value parameter by @moznion in https://github.com/moznion/go-sqletch/pull/331
- feat(policy): refuse a policy that designates an unknown table (SQLETCH136) by @moznion in https://github.com/moznion/go-sqletch/pull/332
- fix(vscode): a workspace cannot choose the language-server binary by @moznion in https://github.com/moznion/go-sqletch/pull/333
- fix(contrib/otel): require a released version of the root module by @moznion in https://github.com/moznion/go-sqletch/pull/334
- test(runtime): pin six safety checks that no unit test covered by @moznion in https://github.com/moznion/go-sqletch/pull/335
- fix(observe): classify ErrTreeArity rejections by @moznion in https://github.com/moznion/go-sqletch/pull/336
- fix(scanner): @when literals on one parameter must be of one kind (SQLETCH025) by @moznion in https://github.com/moznion/go-sqletch/pull/337
- fix(mysql): two dashes inside an operator run open a comment like the server by @moznion in https://github.com/moznion/go-sqletch/pull/338
- fix(nullability): a user function named like a trusted builtin withdraws the non-null verdict by @moznion in https://github.com/moznion/go-sqletch/pull/339
- fix(nullability): a foreign-table partition can return NULL in a NOT NULL column by @moznion in https://github.com/moznion/go-sqletch/pull/340
- fix(rules): R3 covers row references and locking lists of an optional join by @moznion in https://github.com/moznion/go-sqletch/pull/341
- fix(devdb): dev-database containers listen on loopback with a random password by @moznion in https://github.com/moznion/go-sqletch/pull/342
- fix(nullability): a cast is non-null only when its source type is known by @moznion in https://github.com/moznion/go-sqletch/pull/343
- ci: tag contrib/otel together with the root module by @moznion in https://github.com/moznion/go-sqletch/pull/344
- fix(rules): check @when literals against the parameter type on every dialect by @moznion in https://github.com/moznion/go-sqletch/pull/345
- fix(codegen): predicate parameter named by one initialism compiles by @moznion in https://github.com/moznion/go-sqletch/pull/346
- chore(examples): record the bundled SQLite version in the sqlite example cache by @moznion in https://github.com/moznion/go-sqletch/pull/347
- fix(explain): ANALYZE inside a caller's transaction uses a savepoint name of its own by @moznion in https://github.com/moznion/go-sqletch/pull/348
- fix(explain): report a failed ANALYZE rollback and bound the cleanup by @moznion in https://github.com/moznion/go-sqletch/pull/349
- ci: run govulncheck on every change and daily by @moznion in https://github.com/moznion/go-sqletch/pull/350
- feat(mysql): check the session sql_mode the verification relies on by @moznion in https://github.com/moznion/go-sqletch/pull/351
- fix(check): refuse sort and grouping items that type a parameter they do not bind by @moznion in https://github.com/moznion/go-sqletch/pull/297
- feat(codegen): typed @order-by key chains by @moznion in https://github.com/moznion/go-sqletch/pull/301
- Check import boundaries, Unicode folds and map order statically by @moznion in https://github.com/moznion/go-sqletch/pull/352
- chore(deps): Bump the go-modules group across 1 directory with 4 updates by @dependabot[bot] in https://github.com/moznion/go-sqletch/pull/360
- chore(deps): Bump minimatch from 11.0.22 to 11.0.33 in /editors/vscode in the npm_and_yarn group across 1 directory by @dependabot[bot] in https://github.com/moznion/go-sqletch/pull/362
- build(deps): update the TiDB parser to v0.0.0-20261230161811-bdac64e7c04e by @github-actions[bot] in https://github.com/moznion/go-sqletch/pull/361
- fix: close soundness gaps in policies, optional fragments, nullability and the dev database by @moznion in https://github.com/moznion/go-sqletch/pull/363
- fix(policy): a CTE name does not make a designated table known by @moznion in https://github.com/moznion/go-sqletch/pull/359
- fix(maporder): report accumulation into shared map elements, aliases and misplaced marks by @moznion in https://github.com/moznion/go-sqletch/pull/356
- fix(release): tagging contrib/otel again for the same commit succeeds by @moznion in https://github.com/moznion/go-sqletch/pull/357
- ci(vulncheck): scan the tools/maporder module too by @moznion in https://github.com/moznion/go-sqletch/pull/358

## [v0.0.14](https://github.com/moznion/go-sqletch/compare/v0.0.13...v0.0.14) - 2026-12-28

- test(policy): enumerate name collisions and statement positions, check bind order by @moznion in https://github.com/moznion/go-sqletch/pull/270
- fix(devdb): drop views when resetting a MySQL dev database by @moznion in https://github.com/moznion/go-sqletch/pull/271
- feat(policy): refuse a view over a policy-designated table (SQLETCH134) by @moznion in https://github.com/moznion/go-sqletch/pull/272
- test(policy): judge the weaver's conjunct placement with an SMT solver, nightly by @moznion in https://github.com/moznion/go-sqletch/pull/273
- test(policy): judge woven statements against PostgreSQL row-level security by @moznion in https://github.com/moznion/go-sqletch/pull/274
- feat(policy): refuse inheritance children and partitions of a designated table by @moznion in https://github.com/moznion/go-sqletch/pull/276
- test(policy): judge every policy and every annotation, whatever the one before it decided by @moznion in https://github.com/moznion/go-sqletch/pull/277
- test(policy): run caller-built @filter-tree values against the woven template by @moznion in https://github.com/moznion/go-sqletch/pull/278
- docs: state the MySQL sql_mode the verification assumes by @moznion in https://github.com/moznion/go-sqletch/pull/279
- test(policy): pin the clause readers' rules that mutation testing left open by @moznion in https://github.com/moznion/go-sqletch/pull/280
- test(template): a TRUE after a construct is not the next conjunct's anchor by @moznion in https://github.com/moznion/go-sqletch/pull/281
- test(policy): judge view and inheritance coverage against a generated schema model by @moznion in https://github.com/moznion/go-sqletch/pull/284
- test(policy): check the rows a composed filter tree returns against its logical parameters by @moznion in https://github.com/moznion/go-sqletch/pull/285
- test(policy): judge a set of policies in every order of its declarations by @moznion in https://github.com/moznion/go-sqletch/pull/286
- test(cli): compare an edited project with a fresh one after every edit by @moznion in https://github.com/moznion/go-sqletch/pull/287
- fix(postgres): leave index edges out of the inheritance snapshot by @moznion in https://github.com/moznion/go-sqletch/pull/300
- perf(policy): read a snapshot's relations once for all policy checks by @moznion in https://github.com/moznion/go-sqletch/pull/302
- test(policy): pin the clause's end and run keyword-named operands on the engines by @moznion in https://github.com/moznion/go-sqletch/pull/303
- test(policy): read the weaver's record for opt-outs in the relation coverage check by @moznion in https://github.com/moznion/go-sqletch/pull/304
- test(cli): observe the second :skip bind and probe the cache from one fuzz input by @moznion in https://github.com/moznion/go-sqletch/pull/305
- test(cli): compare annotation reports beside a refusal and the record of opted-out policies by @moznion in https://github.com/moznion/go-sqletch/pull/306
- test(cli): pin every state of the fixed warm/cold trajectories and the files a refused run keeps by @moznion in https://github.com/moznion/go-sqletch/pull/307
- test(cli): count the tree-bind cases whose rows a :skip occurrence changes by @moznion in https://github.com/moznion/go-sqletch/pull/311
- perf(cli): keep a snapshot's policy relations across offline checks by @moznion in https://github.com/moznion/go-sqletch/pull/312

## [v0.0.13](https://github.com/moznion/go-sqletch/compare/v0.0.12...v0.0.13) - 2026-12-27

- build(deps): bump Songmu/tagpr from 1.22.0 to 1.22.1 by @dependabot[bot] in https://github.com/moznion/go-sqletch/pull/229
- build(deps): bump golangci/golangci-lint-action from 9.3.0 to 10.0.0 by @dependabot[bot] in https://github.com/moznion/go-sqletch/pull/230
- build(deps): bump the go-modules group across 1 directory with 2 updates by @dependabot[bot] in https://github.com/moznion/go-sqletch/pull/231
- chore(ci): run staticcheck through golangci-lint again by @moznion in https://github.com/moznion/go-sqletch/pull/241
- build(deps): bump github.com/jackc/pgx/v5 from 5.13.0 to 5.14.0 by @moznion in https://github.com/moznion/go-sqletch/pull/243
- fix(sqlite): update rqlite/sql and walk its new expression positions by @moznion in https://github.com/moznion/go-sqletch/pull/244
- chore(ci): lock GitHub Actions and the editor grammar tools by @moznion in https://github.com/moznion/go-sqletch/pull/245
- fix(nullability): total expressions are nullable under set operations and grouping sets by @moznion in https://github.com/moznion/go-sqletch/pull/232
- test(nullability): fuzz verdict soundness against real engines by @moznion in https://github.com/moznion/go-sqletch/pull/233
- test: fail on parser AST kinds and fields the walkers do not account for by @moznion in https://github.com/moznion/go-sqletch/pull/234
- fix(policy): report every SQLite table read to the policy weaver by @moznion in https://github.com/moznion/go-sqletch/pull/252
- test(sqlite): cover parenthesized joins in the AST registry by @moznion in https://github.com/moznion/go-sqletch/pull/253
- test(postgres): record the `JOIN … USING` column gap by @moznion in https://github.com/moznion/go-sqletch/pull/254
- build(deps-dev): bump tree-sitter-cli from 0.25.10 to 0.27.3 in /editors/tree-sitter-sqletch by @dependabot[bot] in https://github.com/moznion/go-sqletch/pull/246
- build(deps): bump vscode-languageclient from 9.0.1 to 12.0.0 in /editors/vscode by @dependabot[bot] in https://github.com/moznion/go-sqletch/pull/247
- fix(policy): weave an ON conjunct only where it provably scopes the table by @moznion in https://github.com/moznion/go-sqletch/pull/235
- fix(policy): refuse designated tables with a column alias list by @moznion in https://github.com/moznion/go-sqletch/pull/257
- fix(nullability): compare names the way the engine does by @moznion in https://github.com/moznion/go-sqletch/pull/236
- fix(nullability): follow CTE names when poisoning tables by @moznion in https://github.com/moznion/go-sqletch/pull/237
- fix(nullability): confirm the sources MySQL reports by name by @moznion in https://github.com/moznion/go-sqletch/pull/238
- fix(nullability): make columns beside an aggregate without GROUP BY nullable by @moznion in https://github.com/moznion/go-sqletch/pull/248
- fix(nullability): do not credit a filter to a relation it does not test by @moznion in https://github.com/moznion/go-sqletch/pull/251
- chore(deps): stop Dependabot version updates of the TiDB parser by @moznion in https://github.com/moznion/go-sqletch/pull/249
- build(deps): update the TiDB parser and require Go 1.27.3 by @moznion in https://github.com/moznion/go-sqletch/pull/250
- test(sqlite): register Call.Name and Call.Schema as walked by @moznion in https://github.com/moznion/go-sqletch/pull/256
- feat(check): compare parameter and column types of every shape by @moznion in https://github.com/moznion/go-sqletch/pull/259
- feat(check): verify the shapes in which parts of a query interact by @moznion in https://github.com/moznion/go-sqletch/pull/260
- test: fuzz the formatter and check the shape space against a hand-written spec by @moznion in https://github.com/moznion/go-sqletch/pull/261
- ci: detect TiDB parser updates and open a pull request by @moznion in https://github.com/moznion/go-sqletch/pull/265
- test(nullability): account for interaction renderings by @moznion in https://github.com/moznion/go-sqletch/pull/269
- fix(nullability): follow outer columns that LATERAL bodies return by @moznion in https://github.com/moznion/go-sqletch/pull/262
- test(mysql): check the native oracle gaps against a real server by @moznion in https://github.com/moznion/go-sqletch/pull/255
- fix(nullability): judge grouping sets over all @choose blocks by @moznion in https://github.com/moznion/go-sqletch/pull/263
- fix(policy): govern reads inside UPDATE/DELETE by select coverage by @moznion in https://github.com/moznion/go-sqletch/pull/268
- fix(nullability): resolve names behind PostgreSQL column alias lists by position by @moznion in https://github.com/moznion/go-sqletch/pull/264
- feat(skill): add an Agent Skill for users of sqletch by @moznion in https://github.com/moznion/go-sqletch/pull/239

## [v0.0.12](https://github.com/moznion/go-sqletch/compare/v0.0.11...v0.0.12) - 2026-12-11

- build(deps): bump actions/setup-node from 7.1.0 to 7.2.0 by @dependabot[bot] in https://github.com/moznion/go-sqletch/pull/224
- build(deps): bump the go-modules group across 2 directories with 6 updates by @dependabot[bot] in https://github.com/moznion/go-sqletch/pull/225
- feat(config): read server_version from a project file (server_version_file) by @moznion in https://github.com/moznion/go-sqletch/pull/226

## [v0.0.11](https://github.com/moznion/go-sqletch/compare/v0.0.10...v0.0.11) - 2026-12-05

- build(deps): bump the go-modules group across 1 directory with 2 updates by @dependabot[bot] in https://github.com/moznion/go-sqletch/pull/222

## [v0.0.10](https://github.com/moznion/go-sqletch/compare/v0.0.9...v0.0.10) - 2026-11-29

- build(deps): bump Songmu/tagpr from 1.21.3 to 1.21.4 by @dependabot[bot] in https://github.com/moznion/go-sqletch/pull/195
- fix(postgres): lex numeric literals like scan.l (FuzzLexerVsPgScan crasher) by @moznion in https://github.com/moznion/go-sqletch/pull/198
- fix(sqlite,mysql): lex numeric literals like their engines by @moznion in https://github.com/moznion/go-sqletch/pull/199
- fix(sqlite): continue unquoted identifiers through `$` like the engine by @moznion in https://github.com/moznion/go-sqletch/pull/200
- build(deps): bump the go-modules group across 1 directory with 2 updates by @dependabot[bot] in https://github.com/moznion/go-sqletch/pull/197
- build(deps): bump Songmu/tagpr from 1.21.4 to 1.22.0 by @dependabot[bot] in https://github.com/moznion/go-sqletch/pull/203
- build(deps): bump the go-modules group across 1 directory with 4 updates by @dependabot[bot] in https://github.com/moznion/go-sqletch/pull/204
- feat(sqlite): accept `$` in unquoted identifiers despite rqlite/sql by @moznion in https://github.com/moznion/go-sqletch/pull/201
- feat(sqlite): accept non-ASCII unquoted identifiers; fold case ASCII-only by @moznion in https://github.com/moznion/go-sqletch/pull/202
- fix(mysql,rules): compare identifiers with the engine's own keys by @moznion in https://github.com/moznion/go-sqletch/pull/205
- fix(policy): designate and recognize keywords with the engine's keys by @moznion in https://github.com/moznion/go-sqletch/pull/206
- fix(dialect): key builtin function names the way each engine does by @moznion in https://github.com/moznion/go-sqletch/pull/207
- build(deps): bump github.com/jackc/pgx/v5 from 5.12.0 to 5.13.0 in the go-modules group across 1 directory by @dependabot[bot] in https://github.com/moznion/go-sqletch/pull/208
- feat(policy): weave into CTE bodies and FROM subqueries on PostgreSQL by @moznion in https://github.com/moznion/go-sqletch/pull/209
- fix(dialect): fold type names ASCII-only, the way each engine does by @moznion in https://github.com/moznion/go-sqletch/pull/210
- fix(policy,lint): key bound names and CTE names the way the engine does by @moznion in https://github.com/moznion/go-sqletch/pull/212
- fix: ASCII-only case and whitespace in the remaining Go-Unicode sites by @moznion in https://github.com/moznion/go-sqletch/pull/214
- docs(design): specify phase 1 of sublink policy weaving (§15) by @moznion in https://github.com/moznion/go-sqletch/pull/211
- build(deps): bump actions/setup-go from 7.0.0 to 7.1.0 by @dependabot[bot] in https://github.com/moznion/go-sqletch/pull/216
- feat(policy): weave into WHERE/HAVING subqueries on PostgreSQL by @moznion in https://github.com/moznion/go-sqletch/pull/213
- fix(policy): refuse designated reads hidden by a join-group alias by @moznion in https://github.com/moznion/go-sqletch/pull/219
- build(deps): bump the go-modules group across 1 directory with 2 updates by @dependabot[bot] in https://github.com/moznion/go-sqletch/pull/217
- ci: tidy contrib/otel on Dependabot PRs by @moznion in https://github.com/moznion/go-sqletch/pull/220
- build(deps): bump actions/setup-go from 7.0.0 to 7.1.0 by @dependabot[bot] in https://github.com/moznion/go-sqletch/pull/221

## [v0.0.9](https://github.com/moznion/go-sqletch/compare/v0.0.8...v0.0.9) - 2026-10-24

- fix(cli): refuse symlinks under static-expansion output (SQLETCH306) by @moznion in https://github.com/moznion/go-sqletch/pull/178
- fix(cli): never follow a committed symlink when writing explain data (F5) by @moznion in https://github.com/moznion/go-sqletch/pull/179
- template: constructs claim pending directives (security F6, CWE-863) by @moznion in https://github.com/moznion/go-sqletch/pull/180
- cache: refuse to write store files through a committed symlink (F8) by @moznion in https://github.com/moznion/go-sqletch/pull/181
- fix(policy): refuse data-modifying CTEs on designated tables by their own kind (F9) by @moznion in https://github.com/moznion/go-sqletch/pull/182
- security: end line comments where the engine does; reject lone CR (SQLETCH024) [F11/F12] by @moznion in https://github.com/moznion/go-sqletch/pull/188
- fix(sqlite): refuse ATTACH/VACUUM INTO in schema files and oracle (F15) by @moznion in https://github.com/moznion/go-sqletch/pull/189
- policy: treat MySQL XOR and || as OR-class when weaving (security F2/F3) by @moznion in https://github.com/moznion/go-sqletch/pull/184
- policy: treat CASE … END as nesting in WHERE/ON clause scans (security F14) by @moznion in https://github.com/moznion/go-sqletch/pull/190
- policy: stop folding identifier case in conjunct crediting (security F13) by @moznion in https://github.com/moznion/go-sqletch/pull/185
- policy: refuse PostgreSQL quoted mixed-case bound names (security F7) by @moznion in https://github.com/moznion/go-sqletch/pull/177
- policy: refuse MySQL REPLACE into a policy-designated table (F10) by @moznion in https://github.com/moznion/go-sqletch/pull/183
- fix(policy): refuse SQLite INSERT/UPDATE OR REPLACE on designated tables (F17) by @moznion in https://github.com/moznion/go-sqletch/pull/187
- fix(security): police the PostgreSQL dev-database DSN — ambient passwords only for loopback (audit F4) by @moznion in https://github.com/moznion/go-sqletch/pull/186
- build(deps): bump Songmu/tagpr from 1.21.2 to 1.21.3 by @dependabot[bot] in https://github.com/moznion/go-sqletch/pull/193
- fix(postgres): align lexer literal/whitespace classes with scan.l (F16) by @moznion in https://github.com/moznion/go-sqletch/pull/191

## [v0.0.8](https://github.com/moznion/go-sqletch/compare/v0.0.7...v0.0.8) - 2026-10-16

- feat: map PostgreSQL enums to generated named types (design 26) by @moznion in https://github.com/moznion/go-sqletch/pull/170
- fix: never mix database epochs in one run's oracle cache by @moznion in https://github.com/moznion/go-sqletch/pull/171
- build(deps): bump Songmu/tagpr from 1.21.1 to 1.21.2 by @dependabot[bot] in https://github.com/moznion/go-sqletch/pull/172
- build(deps): bump actions/setup-node from 7.0.0 to 7.1.0 by @dependabot[bot] in https://github.com/moznion/go-sqletch/pull/173
- build(deps): bump actions/download-artifact from 8.0.1 to 8.0.2 by @dependabot[bot] in https://github.com/moznion/go-sqletch/pull/174
- build(deps): bump actions/upload-artifact from 7.0.1 to 7.0.2 by @dependabot[bot] in https://github.com/moznion/go-sqletch/pull/175

## [v0.0.7](https://github.com/moznion/go-sqletch/compare/v0.0.6...v0.0.7) - 2026-10-14

- README: list shipped policies, native MySQL oracle, and runtime features by @moznion in https://github.com/moznion/go-sqletch/pull/163
- cli: make TestScanSourceGoScalesLinearly deterministic (allocated bytes, not wall-clock) by @moznion in https://github.com/moznion/go-sqletch/pull/165
- build(deps): bump Songmu/tagpr from 1.21.0 to 1.21.1 by @dependabot[bot] in https://github.com/moznion/go-sqletch/pull/166
- build(deps): bump the go-modules group across 2 directories with 6 updates by @dependabot[bot] in https://github.com/moznion/go-sqletch/pull/167
- Add `-- @nullable col: true|false` directive (design 25) by @moznion in https://github.com/moznion/go-sqletch/pull/168
- docs: manual chapter on nullability by @moznion in https://github.com/moznion/go-sqletch/pull/169

## [v0.0.6](https://github.com/moznion/go-sqletch/compare/v0.0.5...v0.0.6) - 2026-10-03

- e2e: per-dialect SQL-shape conformance through generated code by @moznion in https://github.com/moznion/go-sqletch/pull/151
- Add per-query timeouts: -- @timeout and query_timeout.default (doc 23) by @moznion in https://github.com/moznion/go-sqletch/pull/153
- Opt-in performance lints (SQLETCHL001–L006) with per-query @nolint (doc 24) by @moznion in https://github.com/moznion/go-sqletch/pull/154
- codegen/runtime: generated Explain<Query> methods (design 22) by @moznion in https://github.com/moznion/go-sqletch/pull/155
- codegen: reserve `cancel` in argIdent (@timeout collision) by @moznion in https://github.com/moznion/go-sqletch/pull/156
- examples: pin server_version to the patch release (16.15 / 8.4.11) by @moznion in https://github.com/moznion/go-sqletch/pull/157
- test: pin zero-execution soundness branches; fix default-order cache misses by @moznion in https://github.com/moznion/go-sqletch/pull/158
- test: semantic tenant-leak fuzz for policy weaving (SQLite/PostgreSQL/MySQL) by @moznion in https://github.com/moznion/go-sqletch/pull/159
- ci: nightly fuzzing with a persisted corpus by @moznion in https://github.com/moznion/go-sqletch/pull/160
- docs: normative testing policy by @moznion in https://github.com/moznion/go-sqletch/pull/161
- docs: normative real-database E2E section in the testing policy by @moznion in https://github.com/moznion/go-sqletch/pull/162

## [v0.0.5](https://github.com/moznion/go-sqletch/compare/v0.0.4...v0.0.5) - 2026-09-29

- build(deps): bump github.com/ncruces/go-sqlite3 from 0.35.4 to 0.35.5 by @dependabot[bot] in https://github.com/moznion/go-sqletch/pull/144
- dependabot: update root and contrib/otel Go modules together by @moznion in https://github.com/moznion/go-sqletch/pull/145
- build(deps): bump Songmu/tagpr from 1.20.3 to 1.21.0 by @dependabot[bot] in https://github.com/moznion/go-sqletch/pull/147
- build(deps): bump the go-modules group across 2 directories with 6 updates by @dependabot[bot] in https://github.com/moznion/go-sqletch/pull/148
- policy: weave set-operation branches (design 14 §13) by @moznion in https://github.com/moznion/go-sqletch/pull/149
- rules: optional conjuncts inside set-operation operands (spec R1) by @moznion in https://github.com/moznion/go-sqletch/pull/150

## [v0.0.4](https://github.com/moznion/go-sqletch/compare/v0.0.3...v0.0.4) - 2026-09-23

- Enable FTS5 in the SQLite dev database by @AnaTofuZ in https://github.com/moznion/go-sqletch/pull/141
- build(deps): bump github.com/jackc/pgx/v5 from 5.10.0 to 5.11.0 by @dependabot[bot] in https://github.com/moznion/go-sqletch/pull/140
- build(deps): bump go.opentelemetry.io/otel/sdk from 1.43.0 to 1.45.0 in /contrib/otel in the go_modules group across 1 directory by @dependabot[bot] in https://github.com/moznion/go-sqletch/pull/143

## [v0.0.3](https://github.com/moznion/go-sqletch/compare/v0.0.2...v0.0.3) - 2026-09-16

- Nullable value parameters: Option[T] for NULL, sqletch.Omittable[T] for omission (design 20) by @moznion in https://github.com/moznion/go-sqletch/pull/136
- cache: named, prunable committed-cache layout (design 21) by @moznion in https://github.com/moznion/go-sqletch/pull/137
- cli: weave policies before explain enumerates or analyzes shapes by @moznion in https://github.com/moznion/go-sqletch/pull/138
- policy: require_annotation and the @policy-apply acknowledgment (design 14 §12) by @moznion in https://github.com/moznion/go-sqletch/pull/139

## [v0.0.2](https://github.com/moznion/go-sqletch/compare/v0.0.1...v0.0.2) - 2026-09-11

- release: introduce Songmu/tagpr for release automation by @moznion in https://github.com/moznion/go-sqletch/pull/129
- config: replace `queries`/`output` with multi-target `targets` (doc 19) by @moznion in https://github.com/moznion/go-sqletch/pull/134
- build(deps): bump Songmu/tagpr from 1.20.2 to 1.20.3 by @dependabot[bot] in https://github.com/moznion/go-sqletch/pull/131
- build(deps): bump github.com/go-sql-driver/mysql from 1.10.0 to 1.10.1 by @dependabot[bot] in https://github.com/moznion/go-sqletch/pull/132
- build(deps): bump github.com/ncruces/go-sqlite3 from 0.35.3 to 0.35.4 by @dependabot[bot] in https://github.com/moznion/go-sqletch/pull/133

## [v0.0.1](https://github.com/moznion/go-sqletch/commits/v0.0.1) - 2026-08-28

- Enforce the @filter-tree conjunct-anchor discipline and allow the HAVING slot by @moznion in https://github.com/moznion/go-sqletch/pull/1
- Cross-query policy weaving and enforcement (doc 14) by @moznion in https://github.com/moznion/go-sqletch/pull/2
- Native-inference oracle backend for MySQL (doc 15) by @moznion in https://github.com/moznion/go-sqletch/pull/3
- codegen: keep capital runs one word in generated file names by @moznion in https://github.com/moznion/go-sqletch/pull/8
- codegen: name generated files *.gen.go by @moznion in https://github.com/moznion/go-sqletch/pull/9
- codegen/runtime: make a required scope impossible to omit or nil by @moznion in https://github.com/moznion/go-sqletch/pull/10
- codegen: give each policy parameter a distinct named type by @moznion in https://github.com/moznion/go-sqletch/pull/11
- runtime: cut the query hot path to one allocation and scale cache hits by @moznion in https://github.com/moznion/go-sqletch/pull/12
- cache: detect the server a committed cache was generated against by @moznion in https://github.com/moznion/go-sqletch/pull/13
- cli: make explain's shape cap a diagnostic, add --max-shapes by @moznion in https://github.com/moznion/go-sqletch/pull/15
- cli/config: make the exhaustive shape cap configurable (verification.max_shapes) by @moznion in https://github.com/moznion/go-sqletch/pull/16
- template/runtime: enforce the shape key's structural limits by @moznion in https://github.com/moznion/go-sqletch/pull/17
- runtime: bound @in arity and filter-tree traversal by @moznion in https://github.com/moznion/go-sqletch/pull/18
- scanner/codegen/lsp: close three residual unchecked bounds by @moznion in https://github.com/moznion/go-sqletch/pull/19
- codegen: adopt go-optional (Option[T]) across the generated surface, add :maybe-one by @moznion in https://github.com/moznion/go-sqletch/pull/21
- config: migrate YAML decoding off the archived yaml.v3 to goccy/go-yaml by @moznion in https://github.com/moznion/go-sqletch/pull/23
- nullability: gate SrcRel narrowing on provenance trust (soundness) by @moznion in https://github.com/moznion/go-sqletch/pull/20
- Runtime metrics for generated executors (design doc 18) by @moznion in https://github.com/moznion/go-sqletch/pull/22
- go.mod: bump protobuf / testcontainers-go / ncruces-go-sqlite3 by @moznion in https://github.com/moznion/go-sqletch/pull/25
- contrib/otel: tidy go.mod against the root module's otel bump by @moznion in https://github.com/moznion/go-sqletch/pull/33
- e2e/fuzz: continuous verdict-soundness verification lane by @moznion in https://github.com/moznion/go-sqletch/pull/24
- e2e: pin trust in MySQL's engine-computed view nullability by @moznion in https://github.com/moznion/go-sqletch/pull/26
- nullability/cli: explain per-column reasons + null_overrides hygiene by @moznion in https://github.com/moznion/go-sqletch/pull/27
- nullability: sound precision pack (total exprs, GROUP BY aggregates, skeleton IS NOT NULL) by @moznion in https://github.com/moznion/go-sqletch/pull/28
- dialect: tighten SQLite's carve-outs, name MySQL's SET by @moznion in https://github.com/moznion/go-sqletch/pull/32
- cache/nullability: drop vestigial entry field; close the PG inheritance hole by @moznion in https://github.com/moznion/go-sqletch/pull/29
- nullability: recursive CTE/derived-table provenance analysis by @moznion in https://github.com/moznion/go-sqletch/pull/34
- config: remove ${VAR} environment expansion (secret-exfil / SSRF vector) by @moznion in https://github.com/moznion/go-sqletch/pull/35
- nullability: treat SQLite views as a provenance kill-switch (view-piercing unsound narrowing) by @moznion in https://github.com/moznion/go-sqletch/pull/36
- nullability: positional CTE scoping (forward CTE-name reference dropped null-extension hazard) by @moznion in https://github.com/moznion/go-sqletch/pull/37
- sqlite: translate rqlite rune offsets to byte offsets (silent unsound narrowing on multibyte SQL) by @moznion in https://github.com/moznion/go-sqletch/pull/38
- docs: commit the doc-16 scoped-executors design; tidy docs/design/ by @moznion in https://github.com/moznion/go-sqletch/pull/39
- devdb: gate destructive schema reset to self-provisioned databases by @moznion in https://github.com/moznion/go-sqletch/pull/40
- contrib/otel: add README by @moznion in https://github.com/moznion/go-sqletch/pull/42
- Upgrade go runtime: 1.27rc2 -> 1.27rc3 by @moznion in https://github.com/moznion/go-sqletch/pull/41
- codegen/scanner: reject ambiguous leading-zero and overflowing @when integer literals by @moznion in https://github.com/moznion/go-sqletch/pull/43
- policy: reject policy-parameter collision with optional/control query params by @moznion in https://github.com/moznion/go-sqletch/pull/44
- ast/cli: cap total renderings to the shape budget (crafted-template OOM) by @moznion in https://github.com/moznion/go-sqletch/pull/45
- runtime: flush deferred publish, bound cache bytes, remove otel hot-path lock by @moznion in https://github.com/moznion/go-sqletch/pull/46
- cache/cli/config: symlink-safe writes, bounded cache reads, contained output paths by @moznion in https://github.com/moznion/go-sqletch/pull/47
- dialect/mysql: order native catalog by information_schema collation (byte-identity) by @moznion in https://github.com/moznion/go-sqletch/pull/48
- dialect/sqlite: expose WITH and UPDATE…FROM relations to the policy weaver by @moznion in https://github.com/moznion/go-sqletch/pull/49
- lsp: bound header reads and memoize catalog/per-query analysis across keystrokes by @moznion in https://github.com/moznion/go-sqletch/pull/50
- docs: document R3 qualified-ref subquery-shadowing limitation by @moznion in https://github.com/moznion/go-sqletch/pull/51
- codegen: validate oracle-derived Go identifiers and complete the reserved-locals set by @moznion in https://github.com/moznion/go-sqletch/pull/52
- dialect: correct plan-stage error offsets, mysql relation locating, sqlite trailing-comment by @moznion in https://github.com/moznion/go-sqletch/pull/53
- runtime: atomic observer install and non-panicking ComposeStyle on shape-key limit by @moznion in https://github.com/moznion/go-sqletch/pull/54
- scanner/diagnostics: CR-only line ends, skip leading BOM, O(n+d) diagnostic rendering by @moznion in https://github.com/moznion/go-sqletch/pull/55
- lsp: canonicalize URIs, degrade on unreadable files, fix JSON-RPC id/response handling by @moznion in https://github.com/moznion/go-sqletch/pull/56
- rules: innermost-first scope resolution for qualified refs (R3 subquery-shadowing false positive) by @moznion in https://github.com/moznion/go-sqletch/pull/57
- dialect/mysql: refuse WITH (CTE) in the native oracle (fail-closed SQLETCH214) by @moznion in https://github.com/moznion/go-sqletch/pull/59
- nullability: fix deeper-CTE env and PG/MySQL view-provenance unsound narrows by @moznion in https://github.com/moznion/go-sqletch/pull/60
- lsp: bound position conversion (quadratic hang) and absolutize config paths (false duplicates) by @moznion in https://github.com/moznion/go-sqletch/pull/61
- Bound three adversarial-input DoS blowups (scanner/gosrc/diagnostics) by @moznion in https://github.com/moznion/go-sqletch/pull/62
- rules/facades: stop ScopeAliases over-collection (R3 qualified-ref soundness) by @moznion in https://github.com/moznion/go-sqletch/pull/63
- policy: refuse designated reads confined to non-maximal renderings (silent tenant leak) by @moznion in https://github.com/moznion/go-sqletch/pull/64
- config: refuse cache/output paths escaping the project via a symlinked directory (SQLETCH306) by @moznion in https://github.com/moznion/go-sqletch/pull/58
- Upgrade go1.27.0 by @moznion in https://github.com/moznion/go-sqletch/pull/65
- build(deps): bump google.golang.org/protobuf from 1.36.11 to 1.36.12 by @dependabot[bot] in https://github.com/moznion/go-sqletch/pull/66
- build(deps): bump go.opentelemetry.io/otel/sdk from 1.41.0 to 1.43.0 in /contrib/otel in the go_modules group across 1 directory by @dependabot[bot] in https://github.com/moznion/go-sqletch/pull/67
- build(deps): bump github.com/moby/go-archive from 0.2.0 to 0.3.0 in the go_modules group across 1 directory by @dependabot[bot] in https://github.com/moznion/go-sqletch/pull/68
- Reland: native-oracle differential fuzz + adversarial corpus case (doc 15 §7.3) by @moznion in https://github.com/moznion/go-sqletch/pull/69
- Reland: ON-clause weaving for outer-join occurrences (D2a) + OR-precedence fix by @moznion in https://github.com/moznion/go-sqletch/pull/70
- dialect/sqlite: narrow the rowid-alias heuristic (NULLable PK marked NOT NULL) by @moznion in https://github.com/moznion/go-sqletch/pull/71
- nullability: poison tables of data-modifying CTE bodies (provenance-trust soundness) by @moznion in https://github.com/moznion/go-sqletch/pull/72
- dialect/mysql: fail-closed native oracle for JOIN ON/USING, NATURAL/USING, duplicate aliases, multi-table DELETE by @moznion in https://github.com/moznion/go-sqletch/pull/73
- lsp: isolate per-message panics so a bad buffer can't crash-loop the server by @moznion in https://github.com/moznion/go-sqletch/pull/74
- template: reject non-plain @when string literals (silently dead guard) by @moznion in https://github.com/moznion/go-sqletch/pull/75
- dialect/mysql: track FROM context in lexical relation-location recovery (soundness) by @moznion in https://github.com/moznion/go-sqletch/pull/76
- policy: refuse D2a ON-weaving when the located ON is not the null-extending join (tenant leak) by @moznion in https://github.com/moznion/go-sqletch/pull/77
- codegen: complete the SQLETCH307 identifier gate (uncompilable generated modules) by @moznion in https://github.com/moznion/go-sqletch/pull/78
- rules: close three R3/R2 soundness holes (guarded derived tables, output-alias masking, case-insensitive dialects) by @moznion in https://github.com/moznion/go-sqletch/pull/79
- policy: refuse D2a ON-weaving across an ON-less CROSS join (tenant leak) by @moznion in https://github.com/moznion/go-sqletch/pull/80
- nullability: memoize CTE body analysis (exponential re-analysis DoS) by @moznion in https://github.com/moznion/go-sqletch/pull/81
- codegen: gate colliding required-arg names (SQLETCH307; uncompilable module) by @moznion in https://github.com/moznion/go-sqletch/pull/82
- dialect/sqlite: make table-valued-function FROM sources visible to rules/policy by @moznion in https://github.com/moznion/go-sqletch/pull/83
- dialect/mysql: fix FROM-region regression, refuse schema-qualified native FROM, handle executable comments by @moznion in https://github.com/moznion/go-sqletch/pull/84
- rules: forbid mixing @in and scalar binds of one param; case-fold the R7 INSERT-column check by @moznion in https://github.com/moznion/go-sqletch/pull/85
- hardening: guard RenderExcerpt against negative spans; dotted-prefix version pin for MySQL/PG by @moznion in https://github.com/moznion/go-sqletch/pull/86
- config: bound YAML alias expansion (billion-laughs DoS) and path-escape-check input globs by @moznion in https://github.com/moznion/go-sqletch/pull/87
- gosrc: bound each const's scan view to its own extent (quadratic CPU on many consts) by @moznion in https://github.com/moznion/go-sqletch/pull/88
- template: fix ON CONFLICT phantom VALUES row / WhereKwEnd and directive-comment mis-attachment by @moznion in https://github.com/moznion/go-sqletch/pull/89
- template: gate ON CONFLICT detection on INSERT (spurious WhereKwEnd suppression) by @moznion in https://github.com/moznion/go-sqletch/pull/90
- config: bound YAML structural nesting depth before parsing (deep-nesting OOM DoS) by @moznion in https://github.com/moznion/go-sqletch/pull/91
- dialect/mysql: don't close FROM region on a keyword alias; fail closed on executable-comment placeholder count by @moznion in https://github.com/moznion/go-sqletch/pull/92
- template: clear pending join-ON on CROSS/NATURAL join so ON CONFLICT is recognized by @moznion in https://github.com/moznion/go-sqletch/pull/93
- config: kill O(n^2) YAML error formatting and bound block-context nesting (relocated DoS) by @moznion in https://github.com/moznion/go-sqletch/pull/94
- template: arm crossNaturalPending only in join position; pin INSERT-read refusal invariant by @moznion in https://github.com/moznion/go-sqletch/pull/95
- config: bound total YAML structural complexity to stop flat-width parser O(n^2) DoS by @moznion in https://github.com/moznion/go-sqletch/pull/96
- template: gate CROSS/NATURAL/STRAIGHT_JOIN arming to FROM context (ON-CONFLICT misclassification) by @moznion in https://github.com/moznion/go-sqletch/pull/97
- docs: document the config/template trust boundary (threat model) by @moznion in https://github.com/moznion/go-sqletch/pull/98
- config: reject literal tabs before tokenizing and tighten the size cap (defense-in-depth) by @moznion in https://github.com/moznion/go-sqletch/pull/99
- dialect/mysql: refuse non-arity-0 subqueries in the native oracle (multi-column ER_OPERAND_COLUMNS) by @moznion in https://github.com/moznion/go-sqletch/pull/100
- config: reject on excessive tab COUNT, not any tab (fix false-reject of tabs in comments/strings) by @moznion in https://github.com/moznion/go-sqletch/pull/101
- ci: run the devdb corpus ground-truth tests in the e2e job by @moznion in https://github.com/moznion/go-sqletch/pull/102
- dialect/mysql: refuse schema-qualified/quoted dual and param markers in inertSubquery by @moznion in https://github.com/moznion/go-sqletch/pull/103
- dialect/mysql: range-check ordinal_position before int16 narrowing in Snapshot by @moznion in https://github.com/moznion/go-sqletch/pull/104
- runtime: reject filter-tree leaves whose arg count mismatches the predicate by @moznion in https://github.com/moznion/go-sqletch/pull/105
- runtime: rate-cap the mutex-path snapshot flush to amortize churn by @moznion in https://github.com/moznion/go-sqletch/pull/106
- lsp,cli: cap the tracked-open-document set and the per-file memo by @moznion in https://github.com/moznion/go-sqletch/pull/107
- codegen: pin compose conformance for policy-woven templates by @moznion in https://github.com/moznion/go-sqletch/pull/108
- policy: weave/enforce symmetry — parenthesized splice, placeholder-free mirror, tail placement, synth source map by @moznion in https://github.com/moznion/go-sqletch/pull/109
- runtime: validate filter-tree leaf arity on the cache-hit path (audit-12 M1) by @moznion in https://github.com/moznion/go-sqletch/pull/110
- config,cli: close SQLETCH306 file: URI path-escape bypass (audit-12 M2) by @moznion in https://github.com/moznion/go-sqletch/pull/111
- nullability,postgres,rules: fix 4 audit-12 soundness findings (H1/H2/H3/M5) by @moznion in https://github.com/moznion/go-sqletch/pull/112
- sqlite: close IN-table leak + probe/insert-schema findings (audit-12 H5/M6/M8) by @moznion in https://github.com/moznion/go-sqletch/pull/113
- mysql: qualified-func nullability, STRAIGHT_JOIN, native fail-open (audit-12 H2/M4/M7) by @moznion in https://github.com/moznion/go-sqletch/pull/114
- policy: close weaving leaks — D2a wrong-join, predicate relation, upsert (audit-12 H4/M9/M10) by @moznion in https://github.com/moznion/go-sqletch/pull/115
- sqlite: close window-clause tenant leak (audit-13) by @moznion in https://github.com/moznion/go-sqletch/pull/116
- sqlite: close upsert/DELETE-RETURNING/VALUES hidden-read leaks (audit-14) by @moznion in https://github.com/moznion/go-sqletch/pull/117
- policy: end ON-weave scan at SET — MySQL multi-table UPDATE leak (audit-14) by @moznion in https://github.com/moznion/go-sqletch/pull/118
- policy: don't read a dotted keyword-column as a clause terminator (audit-15 leak) by @moznion in https://github.com/moznion/go-sqletch/pull/119
- policy: classify clause keywords by operand position (audit-16 bare-keyword-column leak) by @moznion in https://github.com/moznion/go-sqletch/pull/120
- policy: treat CASE arms as operand-introducing (audit-17 keyword-column-in-CASE leak) by @moznion in https://github.com/moznion/go-sqletch/pull/121
- policy: treat INTERVAL/BINARY as operand-introducing (audit-18 prefix keyword-column leak) by @moznion in https://github.com/moznion/go-sqletch/pull/122
- sqlite: reject RIGHT/FULL JOIN misread as an alias (audit-18 nullability leak) by @moznion in https://github.com/moznion/go-sqletch/pull/123
- policy: recognize depth-0 AND/OR regardless of operand position (audit-19 leak) by @moznion in https://github.com/moznion/go-sqletch/pull/124
- e2e: remove accidentally-committed audit probe test file by @moznion in https://github.com/moznion/go-sqletch/pull/125
- nullability: don't trust SQLite sublink provenance for a scalar subquery (audit-19 BLOB leak) by @moznion in https://github.com/moznion/go-sqletch/pull/126
- nullability: poison a descended body whose projection is a sublink (audit-20 BLOB leak) by @moznion in https://github.com/moznion/go-sqletch/pull/127
- nullability: suppress narrowing when a star hides a sublink (audit-21 BLOB leak) by @moznion in https://github.com/moznion/go-sqletch/pull/128
