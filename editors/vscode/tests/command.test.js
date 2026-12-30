'use strict';

const test = require('node:test');
const assert = require('node:assert/strict');
const fs = require('node:fs');
const path = require('node:path');

const { serverCommand, serverOptions, DEFAULT_COMMAND } = require('../command');

test('the user-level value is used', () => {
  assert.equal(serverCommand({ globalValue: '/opt/bin/sqletch' }), '/opt/bin/sqletch');
});

test('a workspace or folder value is never used', () => {
  const other = '/repo/.bin/not-sqletch';
  assert.equal(serverCommand({ workspaceValue: other }), DEFAULT_COMMAND);
  assert.equal(serverCommand({ workspaceFolderValue: other }), DEFAULT_COMMAND);
  assert.equal(
    serverCommand({ globalValue: '/opt/bin/sqletch', workspaceValue: other, workspaceFolderValue: other }),
    '/opt/bin/sqletch',
  );
  assert.equal(serverCommand({ defaultValue: other }), DEFAULT_COMMAND);
});

test('an unset, empty or non-string value falls back to the default', () => {
  for (const inspected of [undefined, {}, { globalValue: '' }, { globalValue: '  ' }, { globalValue: 42 }]) {
    assert.equal(serverCommand(inspected), DEFAULT_COMMAND);
  }
});

test('the manifest keeps sqletch.path out of workspace settings', () => {
  const manifest = JSON.parse(fs.readFileSync(path.join(__dirname, '..', 'package.json'), 'utf8'));
  assert.equal(manifest.contributes.configuration.properties['sqletch.path'].scope, 'machine');
  const untrusted = manifest.capabilities.untrustedWorkspaces;
  assert.equal(untrusted.supported, 'limited');
  assert.deepEqual(untrusted.restrictedConfigurations, ['sqletch.path']);
});

test('the extension builds what it spawns only through serverOptions', () => {
  const src = fs.readFileSync(path.join(__dirname, '..', 'extension.js'), 'utf8');
  assert.ok(src.includes("serverOptions(cfg.inspect('path'), os.homedir(), workspaceDir())"));
  assert.ok(!src.includes("cfg.get('path'"));
  assert.ok(!src.includes('command:'));
});

test('the server never starts in the workspace folder', () => {
  const opts = serverOptions({ workspaceValue: './evil', globalValue: undefined }, '/home/someone', '/work/repo');
  assert.strictEqual(opts.command, 'sqletch');
  assert.deepStrictEqual(opts.options, { cwd: '/home/someone' });
});

// The server finds sqletch.yaml through --config (default: relative to
// its working directory). Away from the workspace folder it must be
// told where the workspace's config is, or it serves no diagnostics.
test('the server is given the config of the workspace folder', () => {
  const opts = serverOptions({}, '/home/someone', '/work/repo');
  assert.deepStrictEqual(opts.args, ['lsp', '--config', path.join('/work/repo', 'sqletch.yaml')]);
});

test('without a workspace folder the server gets no config path', () => {
  for (const dir of [undefined, '']) {
    assert.deepStrictEqual(serverOptions({}, '/home/someone', dir).args, ['lsp']);
  }
});
