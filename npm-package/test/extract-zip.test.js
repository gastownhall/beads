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

// AC-2: no System32\tar.exe and no pwsh: powershell runs Expand-Archive with
// -LiteralPath, and the zip/dest paths reach it only through the environment.
async function testPowershellFallbackPassesPathsByEnv() {
  const r = await runExtract({
    withTar: false,
    plan: (name) => ({ pwsh: 'enoent', powershell: 'ok' }[name]),
  });
  assert.strictEqual(r.error, null, `extractZip rejected: ${r.error && r.error.message}`);
  assert.ok(r.extracted, 'bd.exe not extracted');
  assert.deepStrictEqual(r.calls.map((c) => c.file), ['pwsh', 'powershell']);
  const ps = r.calls[1];
  assert.deepStrictEqual(ps.args.slice(0, 3), ['-NoProfile', '-NonInteractive', '-Command']);
  assert.strictEqual(ps.args.length, 4);
  const script = ps.args[3];
  assert.ok(/Expand-Archive -LiteralPath \S+ -DestinationPath \S+ -Force/.test(script),
    `unexpected script: ${script}`);
  assert.ok(!script.includes(r.zip) && !script.includes(r.dest), 'a path leaked into the script text');
  assert.ok(!ps.args.some((a) => a.includes(r.zip) || a.includes(r.dest)), 'a path leaked into the args');
  assert.strictEqual(ps.env.BD_POSTINSTALL_ZIP, r.zip);
  assert.strictEqual(ps.env.BD_POSTINSTALL_DEST, r.dest);
  assert.ok(script.includes('$env:BD_POSTINSTALL_ZIP') && script.includes('$env:BD_POSTINSTALL_DEST'));
  assert.ok(!ps.opts.shell, 'powershell was spawned through a shell');
}

// AC-3: an installed extractor that fails hands over to the next one.
async function testFailedExtractorFallsThrough() {
  const r = await runExtract({ withTar: true, plan: (name) => ({ tar: 'fail', pwsh: 'ok' }[name]) });
  assert.strictEqual(r.error, null, `extractZip rejected: ${r.error && r.error.message}`);
  assert.ok(r.extracted, 'bd.exe not extracted');
  assert.deepStrictEqual(r.calls.map((c) => c.name), ['tar', 'pwsh']);
}

// AC-3: every available extractor fails without lock wording (powershell is
// the PS 5.1 case: exit 0, no bd.exe): one rejection naming each extractor
// that ran with its status and stderr, and no backoff.
async function testAllExtractorsFailRejectsOnce() {
  const r = await runExtract({
    withTar: true,
    plan: (name) => ({ tar: 'fail', pwsh: 'enoent', powershell: 'ps51' }[name]),
  });
  assert.ok(r.error, 'extractZip resolved although every extractor failed');
  const msg = r.error.message;
  assert.ok(msg.startsWith('Failed to extract archive:'), `unexpected message: ${msg}`);
  assert.ok(!msg.includes('attempts'), `rejected after retries: ${msg}`);
  assert.ok(/tar\.exe: exit 2 .*Unrecognized archive format/.test(msg), `tar.exe outcome missing: ${msg}`);
  assert.ok(/powershell: exit 0 .*binary not found.*Cannot find an overload for "ExtractToDirectory"/.test(msg),
    `powershell outcome missing: ${msg}`);
  assert.ok(!/pwsh:/.test(msg), `pwsh did not run but is reported: ${msg}`);
  assert.deepStrictEqual(r.calls.map((c) => c.name), ['tar', 'pwsh', 'powershell'], 'chain ran more than once');
  assert.ok(!r.sleeps.some((ms) => ms >= 500), `backoff slept: ${r.sleeps}`);
}

// AC-4: a locked archive fails every extractor in attempt 1; the chain backs
// off and re-runs from tar.exe, which succeeds in attempt 2.
async function testLockRetriesTheChain() {
  const r = await runExtract({ withTar: true, plan: (name, nth) => (name === 'tar' && nth === 2 ? 'ok' : 'lock') });
  assert.strictEqual(r.error, null, `extractZip rejected: ${r.error && r.error.message}`);
  assert.ok(r.extracted, 'bd.exe not extracted');
  assert.deepStrictEqual(r.calls.map((c) => c.name), ['tar', 'pwsh', 'powershell', 'tar']);
  assert.deepStrictEqual(r.sleeps.filter((ms) => ms >= 500), [500]);
}

// AC-4: a lock that never clears exhausts the existing backoff.
async function testPersistentLockExhaustsRetries() {
  const r = await runExtract({ withTar: true, plan: () => 'lock' });
  assert.ok(r.error, 'extractZip resolved although the archive stayed locked');
  assert.ok(r.error.message.startsWith('Failed to extract archive after 5 attempts:'),
    `unexpected message: ${r.error.message}`);
  assert.ok(r.error.message.includes('being used by another process'), r.error.message);
  assert.deepStrictEqual(r.sleeps.filter((ms) => ms >= 500), [500, 1000, 2000, 4000]);
  assert.strictEqual(r.calls.filter((c) => c.name === 'tar').length, 5, 'tar.exe did not lead every attempt');
  assert.strictEqual(r.calls.length, 15);
}

const TESTS = [
  ['AC-1 stock Windows extracts with System32\\tar.exe only', testTarFirstOnStockWindows],
  ['AC-2 powershell fallback gets the paths through the environment', testPowershellFallbackPassesPathsByEnv],
  ['AC-3 a failed extractor falls through to the next', testFailedExtractorFallsThrough],
  ['AC-3 all extractors failing rejects once with each outcome', testAllExtractorsFailRejectsOnce],
  ['AC-4 lock wording backs off and re-runs the chain from tar.exe', testLockRetriesTheChain],
  ['AC-4 a persistent lock rejects after 5 attempts', testPersistentLockExhaustsRetries],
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
