'use strict';

const test = require('node:test');
const assert = require('node:assert/strict');
const Module = require('node:module');

// activated loads the extension with stand-ins for the editor and the
// language client, activates it, and returns what it did with them.
function activated({ isTrusted, settings = {} }) {
  const seen = { started: [], stopped: 0, listeners: [], subscriptions: [] };
  const vscode = {
    workspace: {
      isTrusted,
      workspaceFolders: [{ uri: { fsPath: '/work/repo' } }],
      getConfiguration: () => ({
        get: (key, fallback) => (key in settings ? settings[key] : fallback),
        inspect: () => ({}),
      }),
      onDidGrantWorkspaceTrust: (listener) => {
        const subscription = { dispose() {} };
        seen.listeners.push(listener);
        seen.subscription = subscription;
        return subscription;
      },
    },
  };
  class LanguageClient {
    constructor(id, name, server) {
      this.server = server;
    }
    start() {
      seen.started.push(this.server);
    }
    stop() {
      seen.stopped += 1;
    }
  }
  const load = Module._load;
  Module._load = function (request, ...rest) {
    switch (request) {
      case 'vscode':
        return vscode;
      case 'vscode-languageclient/node':
        return { LanguageClient };
      default:
        return load.call(this, request, ...rest);
    }
  };
  try {
    const file = require.resolve('../extension');
    delete require.cache[file];
    seen.extension = require(file);
  } finally {
    Module._load = load;
  }
  seen.extension.activate({ subscriptions: seen.subscriptions });
  seen.grant = () => {
    vscode.workspace.isTrusted = true;
    seen.listeners.forEach((listener) => listener());
  };
  return seen;
}

test('in a trusted workspace the server starts at once', () => {
  const seen = activated({ isTrusted: true });
  assert.equal(seen.started.length, 1);
  assert.equal(seen.started[0].command, 'sqletch');
  assert.equal(seen.listeners.length, 0);
  seen.extension.deactivate();
  assert.equal(seen.stopped, 1);
});

test('in an untrusted workspace the server starts only when trust is granted', () => {
  const seen = activated({ isTrusted: false });
  assert.equal(seen.started.length, 0);
  assert.deepEqual(seen.subscriptions, [seen.subscription]);
  seen.extension.deactivate(); // nothing to stop yet
  assert.equal(seen.stopped, 0);
  seen.grant();
  assert.equal(seen.started.length, 1);
});

test('sqletch.lsp.enabled: false keeps the server off', () => {
  const settings = { 'lsp.enabled': false };
  assert.equal(activated({ isTrusted: true, settings }).started.length, 0);
  const seen = activated({ isTrusted: false, settings });
  seen.grant();
  assert.equal(seen.started.length, 0);
});

// The workspace can change the setting before it is trusted.
test('the setting is read when the server would start', () => {
  const settings = { 'lsp.enabled': true };
  const seen = activated({ isTrusted: false, settings });
  settings['lsp.enabled'] = false;
  seen.grant();
  assert.equal(seen.started.length, 0);
});
