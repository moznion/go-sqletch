# sqletch Design — 11: Editor Grammars (v0.4 editor support)

The second half of 08 §"Editor support": syntax highlighting for
template files, complementing the LSP server (doc 10). No Go code;
everything lives under `editors/`.

## 1. Approach

sqletch templates ARE `.sql` files — the construct vocabulary is a
thin layer over the dialect's SQL. Both grammars therefore **layer
over SQL highlighting instead of re-implementing it**:

- **TextMate (VS Code)**: an *injection grammar* into `source.sql`.
  The editor's existing SQL grammar keeps doing SQL; our patterns are
  injected with left precedence (`L:source.sql`) so construct markers,
  `:params`, and the `-- name:` / `-- @param` / `-- @column` /
  `-- @timeout` / `-- @nullable` directives win over the base grammar's
  comment/operator rules. Ships as a VS Code extension (`editors/vscode`)
  that also starts `sqletch lsp` for diagnostics and go-to-definition. The
  binary it starts comes from the user-level `sqletch.path` only
  (`machine` scope, restricted in untrusted workspaces, and read through
  `command.js`, which ignores workspace values) and is started in the
  user's home directory, so a bare command name is never looked up in
  the workspace folder: opening a SQL file of a cloned repository must
  not run a program the repository names or holds. The server finds
  its project through `--config` alone, so the extension passes the
  absolute path of the first workspace folder's `sqletch.yaml`. The
  server reads the configuration, templates, schema and cache of the
  workspace, so in an untrusted workspace the extension starts it only
  once trust is granted.
- **tree-sitter** (`editors/tree-sitter-sqletch`): a grammar that
  parses the *template structure* — query headers, construct blocks
  with their bodies, parameter references, directives — and treats SQL
  runs as opaque `sql_token`s. An `injections.scm` query marks that
  content for the host editor's `sql` language, which is tree-sitter's
  standard embedding mechanism (the markdown/ejs pattern). Construct
  blocks are real nodes, so folding and textobjects fall out for free.

## 2. Scope names (TextMate) / captures (tree-sitter)

| Surface | TextMate scope | tree-sitter capture |
| --- | --- | --- |
| `@if-present` `@endif` `@when` `@end` `@choose` `@case` `@default` `@order-by` `@key` `@filter-tree` `@filter-tree!` `@predicate` `@in` | `keyword.control.sqletch` | `@keyword.directive` |
| guard/choose/order/tree parameter names in construct heads | `variable.parameter.sqletch` | `@variable.parameter` |
| `:param` references | `variable.parameter.sqletch` | `@variable.parameter` |
| `-- name:` header (query name) | `entity.name.function.sqletch` | `@function` |
| header annotation (`:many` …) | `storage.modifier.sqletch` | `@keyword.modifier` |
| `-- @param` / `-- @column` directive keyword | `keyword.other.directive.sqletch` | `@keyword.directive` |
| directive type names | `storage.type.sqletch` | `@type` |
| `-- @nullable` keyword / column / `true`·`false` (design 25) | `keyword.other.directive.sqletch` / `variable.parameter.sqletch` / `constant.language.boolean.sqletch` | `@keyword.directive` / `@variable.member` / `@boolean` |
| `-- @timeout` keyword / value (design 23) | `keyword.other.directive.sqletch` / `constant.numeric.sqletch` | `@keyword.directive` / `@number` |
| `@when` literals: string / number / `true`·`false` | `string.quoted.single.sqletch` / `constant.numeric.sqletch` / `constant.language.sqletch` | `@constant` |

## 3. Testing

Grammar bugs are regressions like any other, so both grammars carry
executable tests. Each directory pins its tools in `package-lock.json`;
run `npm ci` there first (Node is a dev-only dependency; nothing lands in
the Go module):

- tree-sitter: `npx tree-sitter generate && npx tree-sitter test` over `test/corpus/*.txt` — the standard corpus format pins the
  parse tree of representative templates (every construct, adversarial
  strings/comments containing `@` and `:`).
- TextMate: `npm test` (vscode-tmgrammar-test) over `tests/*.sql` with inline
  scope assertions.

The `grammars` job of CI runs both. The generated tree-sitter
parser (`src/`) is committed, as consumers require it.

## 4. Non-goals

- No dialect-specific SQL highlighting differences (the base SQL
  grammar owns SQL; constructs are dialect-independent).
- No semantic tokens over LSP (the grammars cover highlighting;
  revisit only if injection proves insufficient somewhere).
- Publishing (VS Code Marketplace, npm) is a release-process concern,
  not part of this doc.
