# Editor support

## Language server

```console
$ sqletch lsp     # stdio; started by your editor, not by hand
```

- **Diagnostics as you type** — the same `SQLETCHnnn` codes as the
  CLI, produced by the same analysis code (they cannot disagree).
  Code generation does not run in the editor: its findings, such as a
  name collision (SQLETCH310) or generated code that is not current
  (SQLETCH323), come from the CLI only.
  [Performance lints](14-performance-lints.md) (`SQLETCHLnnn`
  warnings) appear when sqletch.yaml sets `lint: true`; SQLETCHL005
  additionally needs the query's entries in the committed cache.
- **Go-to-definition** on `:param` → its `-- @param` annotation (or
  first occurrence).
- **Strictly offline**: the server never opens a database. Checks
  that need oracle answers run only for queries fully covered by the
  committed cache; a cold cache degrades coverage, never correctness.
  Run `sqletch generate` once and the LSP picks the cache up on the
  next edit.

The server reads `sqletch.yaml` from the directory it is started in, or
the file that `--config` names. It reads the file once: restart the
server after a change. Any LSP client works; configure it to run
`sqletch lsp` for SQL files.

Templates authored in a `//sqletch:query` const inside a `.go` file
get the same diagnostics, at the right Go line and column — the
analysis works on byte offsets into the real file. The VS Code extension
sends only SQL files to the server, so there the diagnostics of a `.go`
file follow its saved content and are updated when you open, edit or
save a SQL file. What these templates do **not**
get is syntax highlighting: the grammars below cover `.sql` files,
not templates embedded in Go raw strings.

## VS Code

The extension in `editors/vscode` bundles both halves:

- construct highlighting as an injection over the built-in SQL
  grammar (`@…` constructs, `:param` refs, `-- name:` / `-- @param` /
  `-- @column` / `-- @timeout` / `-- @nullable` directives);
- an LSP client for `sqletch lsp` (`sqletch.path` to locate the
  binary, `sqletch.lsp.enabled` to toggle). `sqletch.path` is read
  from user or remote settings only; a workspace's
  `.vscode/settings.json` cannot set it, whether the workspace is
  trusted or not. Without a user-level value the server is `sqletch`
  on PATH. It is started in your home directory, not in the
  workspace, and is given the `sqletch.yaml` of the first workspace
  folder (`--config`). In a workspace you have not trusted (Restricted
  Mode) only the highlighting works; the server starts as soon as you
  trust the workspace.

## tree-sitter (Neovim, Helix, Zed, …)

`editors/tree-sitter-sqletch` parses the template structure (construct
blocks are real nodes — folding and textobjects work) and injects SQL
runs into your editor's SQL grammar. Standard `highlights.scm` /
`injections.scm` queries ship with it.
