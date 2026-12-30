// Which binary the extension starts as the language server.
'use strict';

const path = require('node:path');

const DEFAULT_COMMAND = 'sqletch';

// serverCommand picks the command from what inspect('path') reports for
// the sqletch.path setting. The command is run when a SQL file is
// opened, so it must come from the person at the machine: only the
// user-level value counts (user or remote settings). A value from the
// workspace or one of its folders (.vscode/settings.json, which arrives
// with a cloned repository) is never used, whatever the setting's
// declared scope says.
function serverCommand(inspected) {
  const value = inspected ? inspected.globalValue : undefined;
  if (typeof value === 'string' && value.trim() !== '') {
    return value;
  }
  return DEFAULT_COMMAND;
}

// serverOptions is what the language client spawns. The working
// directory is the user's home directory, never the workspace folder
// the client would default to: on Windows a bare command name is looked
// up in the working directory before PATH, so a sqletch.exe at the root
// of a cloned repository would otherwise be the one that runs.
//
// The server finds sqletch.yaml through --config, by default relative
// to its working directory, and takes nothing about the workspace from
// the LSP initialize request. Started elsewhere, it is therefore given
// the absolute path of the workspace folder's config; the project's
// own paths are resolved against that file's directory. Without a
// workspace folder (a single file opened) there is no project to
// analyze and the argument is left out.
function serverOptions(inspected, homeDir, workspaceDir) {
  const args = ['lsp'];
  if (typeof workspaceDir === 'string' && workspaceDir !== '') {
    args.push('--config', path.join(workspaceDir, 'sqletch.yaml'));
  }
  return {
    command: serverCommand(inspected),
    args,
    options: { cwd: homeDir },
  };
}

module.exports = { serverCommand, serverOptions, DEFAULT_COMMAND };
