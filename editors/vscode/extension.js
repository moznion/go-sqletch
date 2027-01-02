// sqletch VS Code extension: starts `sqletch lsp` (diagnostics +
// go-to-definition, docs/design/10-lsp.md) for SQL documents. The
// construct highlighting is a TextMate injection grammar declared in
// package.json and needs no code.
'use strict';

const { workspace } = require('vscode');
const { LanguageClient } = require('vscode-languageclient/node');
const os = require('os');
const { serverOptions } = require('./command');

let client;

// workspaceDir is the folder whose sqletch.yaml the server analyzes:
// the first workspace folder, as the server handles one project.
function workspaceDir() {
  const folders = workspace.workspaceFolders;
  return folders && folders.length > 0 ? folders[0].uri.fsPath : undefined;
}

// The server reads the workspace (configuration, templates, schema,
// cache), so it waits until the user trusts the workspace.
exports.activate = function activate(context) {
  if (workspace.isTrusted) {
    startServer();
  } else {
    context.subscriptions.push(workspace.onDidGrantWorkspaceTrust(startServer));
  }
};

function startServer() {
  const cfg = workspace.getConfiguration('sqletch');
  if (!cfg.get('lsp.enabled', true)) {
    return;
  }
  client = new LanguageClient(
    'sqletch',
    'sqletch',
    serverOptions(cfg.inspect('path'), os.homedir(), workspaceDir()),
    {
      documentSelector: [{ language: 'sql' }],
    },
  );
  // start() surfaces spawn failures (missing binary) as a client
  // error notification; the grammar keeps working regardless.
  client.start();
}

exports.deactivate = function deactivate() {
  return client ? client.stop() : undefined;
};
