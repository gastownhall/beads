#!/usr/bin/env node

/**
 * Regression tests for extractZip() in scripts/postinstall.js on Windows
 * (bd-jd7jtq, PR #8770): Windows PowerShell 5.1's in-box Expand-Archive fails
 * with "Cannot find an overload for "ExtractToDirectory" and the argument
 * count: "3"", so extraction must not depend on it alone.
 *
 * The win32 branch runs on any host through extractZip's deps seam (platform,
 * env, spawnSync, sleep); no real extractor is spawned and nothing sleeps.
 * Runs serially in one process, without network access or a test framework:
 *   node npm-package/test/extract-zip.test.js
 *   (or npm run test:postinstall from npm-package)
 */

'use strict';

const assert = require('assert');
const fs = require('fs');
const os = require('os');
const path = require('path');

const { extractZip } = require(path.join(__dirname, '..', 'scripts', 'postinstall.js'));

const BINARY = 'bd.exe';
const PS51_ERROR = 'Cannot find an overload for "ExtractToDirectory" and the argument count: "3".';

// Extractor behaviours, keyed by the fake's view of what was spawned.
const BEHAVIOURS = {
  ok: (call) => {
    fs.writeFileSync(path.join(call.env.BD_POSTINSTALL_DEST || call.args[3], BINARY), 'binary');
    return { status: 0, stdout: '', stderr: '' };
  },
  enoent: (call) => {
    const error = new Error(`spawnSync ${call.file} ENOENT`);
    error.code = 'ENOENT';
    return { status: null, error, stdout: '', stderr: '' };
  },
  ps51: () => ({ status: 0, stdout: '', stderr: PS51_ERROR }),
  fail: () => ({ status: 2, stdout: '', stderr: 'tar.exe: Error opening archive: Unrecognized archive format' }),
  lock: () => ({
    status: 1,
    stdout: '',
    stderr: 'The process cannot access the file because it is being used by another process.',
  }),
};

function extractorName(file) {
  const base = path.basename(file);
  if (base === 'tar.exe') return 'tar';
  if (base === 'pwsh') return 'pwsh';
  if (base === 'powershell') return 'powershell';
  throw new Error(`unexpected spawn of ${file}`);
}

// Builds a temp tree: <tmp>/SystemRoot/System32[/tar.exe] and a zip + dest
// under a parent whose name holds a space and an apostrophe.
// plan(name, nth) returns a BEHAVIOURS key; nth counts that extractor's spawns.
async function runExtract({ withTar, plan }) {
  const tmp = fs.mkdtempSync(path.join(os.tmpdir(), 'bd-extract-zip-'));
  const root = path.join(tmp, 'SystemRoot');
  fs.mkdirSync(path.join(root, 'System32'), { recursive: true });
  if (withTar) fs.writeFileSync(path.join(root, 'System32', 'tar.exe'), '');
  const parent = path.join(tmp, "Program Files", "O'Brien npm");
  const dest = path.join(parent, 'bin');
  fs.mkdirSync(dest, { recursive: true });
  const zip = path.join(dest, 'beads_1.0.0_windows_amd64.zip');
  fs.writeFileSync(zip, 'zip bytes');

  const calls = [];
  const sleeps = [];
  const counts = {};
  const spawnSync = (file, args, opts) => {
    const name = extractorName(file);
    counts[name] = (counts[name] || 0) + 1;
    const call = { name, file, args, opts, env: (opts && opts.env) || {} };
    calls.push(call);
    return BEHAVIOURS[plan(name, counts[name])](call);
  };
  const sleep = (ms) => {
    sleeps.push(ms);
    return Promise.resolve();
  };

  const log = console.log;
  console.log = () => {};
  let error = null;
  try {
    await extractZip(zip, dest, BINARY, { platform: 'win32', env: { SystemRoot: root }, spawnSync, sleep });
  } catch (err) {
    error = err;
  } finally {
    console.log = log;
  }
  const extracted = fs.existsSync(path.join(dest, BINARY));
  fs.rmSync(tmp, { recursive: true, force: true });
  return { calls, sleeps, error, extracted, root, zip, dest };
}

// AC-1: stock Windows (PS 5.1 Expand-Archive exits 0 without extracting) with
// the inbox tar.exe: only that tar.exe runs, by absolute path, without a shell.
async function testTarFirstOnStockWindows() {
  const r = await runExtract({ withTar: true, plan: (name) => (name === 'tar' ? 'ok' : 'ps51') });
  assert.strictEqual(r.error, null, `extractZip rejected: ${r.error && r.error.message}`);
  assert.ok(r.extracted, 'bd.exe not extracted');
  assert.deepStrictEqual(r.calls.map((c) => c.file), [path.join(r.root, 'System32', 'tar.exe')],
    'expected exactly one spawn, of System32\\tar.exe by absolute path');
  assert.deepStrictEqual(r.calls[0].args, ['-xf', r.zip, '-C', r.dest]);
  assert.ok(!r.calls[0].opts.shell, 'tar.exe was spawned through a shell');
}

const TESTS = [
  ['AC-1 stock Windows extracts with System32\\tar.exe only', testTarFirstOnStockWindows],
];

async function main() {
  let failed = 0;
  for (const [name, fn] of TESTS) {
    try {
      await fn();
      console.log(`✓ ${name}`);
    } catch (err) {
      failed++;
      console.error(`✗ ${name}: ${err.message}`);
    }
  }
  if (failed > 0) {
    console.error(`\n${failed} of ${TESTS.length} test(s) failed`);
    process.exit(1);
  }
  console.log(`\nAll ${TESTS.length} test(s) passed`);
}

main().catch((err) => {
  console.error(err);
  process.exit(1);
});
