#!/usr/bin/env node

/**
 * Regression tests for scripts/postinstall.js: extractZip() on Windows
 * (bd-jd7jtq / PR #8770).
 *
 * Windows PowerShell 5.1's in-box Expand-Archive always fails with
 * 'Cannot find an overload for "ExtractToDirectory" and the argument
 * count: "3".' and exits without extracting, so `npm install -g @beads/bd`
 * ended in 'Binary not found after extraction'. The win32 branch now tries
 * the inbox System32 tar.exe first, then pwsh, then powershell, judges each
 * extractor by whether the binary appeared, and keeps the file-lock retry
 * around the whole chain.
 *
 * The win32 branch is driven through extractZip's deps seam (platform,
 * spawnSync, env, sleep), so the suite runs on any host without spawning a
 * real extractor:
 *   node npm-package/test/extract-zip.test.js
 *   (or npm run test:postinstall from npm-package)
 */

'use strict';

const assert = require('assert');
const fs = require('fs');
const os = require('os');
const path = require('path');

const POSTINSTALL = path.join(__dirname, '..', 'scripts', 'postinstall.js');
const SUITE_TIMEOUT_MS = 30000;

// The PS 5.1 overload error from the bug report: Expand-Archive prints it
// and exits 0 without extracting anything.
const PS51_STDERR =
  'Cannot find an overload for "ExtractToDirectory" and the argument count: "3".';

const LOCK_STDERR =
  "The process cannot access the file 'bd.exe' because it is being used by another process.";

// Temp layout shared by every case: an npm prefix whose name has a space and
// an apostrophe (both occur in real Windows npm prefixes and used to break
// the interpolated PowerShell command), a zip and a bin dir inside it, and a
// fake SystemRoot whose System32 may or may not hold tar.exe.
function makeScene() {
  const parent = fs.mkdtempSync(path.join(os.tmpdir(), 'bd-extract-zip-'));
  const prefix = path.join(parent, "prefix' with space");
  const destDir = path.join(prefix, 'bin');
  fs.mkdirSync(destDir, { recursive: true });
  const zipPath = path.join(prefix, 'beads_windows_amd64.zip');
  fs.writeFileSync(zipPath, 'zip bytes');
  const systemRoot = path.join(parent, 'SystemRoot');
  fs.mkdirSync(path.join(systemRoot, 'System32'), { recursive: true });
  return {
    parent,
    destDir,
    zipPath,
    systemRoot,
    tarPath: path.join(systemRoot, 'System32', 'tar.exe'),
    binaryPath: path.join(destDir, 'bd.exe'),
    calls: [], // every spawnSync: { name, file, args, env }
    sleeps: [], // every sleep duration extractZip asked for
  };
}

// Fake spawnSync. behaviour maps an extractor name ('tar', 'pwsh',
// 'powershell') to one of:
//   'ok'      writes bd.exe, exits 0
//   'enoent'  spawn error with code ENOENT (tool not installed)
//   'ps51'    exits 0 with the PS 5.1 overload error on stderr, no file
//   'fail'    exits 2
//   'lock'    exits 1 with the file-lock wording
// or to an array of those, one per attempt (last one repeats).
function fakeSpawnSync(scene, behaviour) {
  const seen = { tar: 0, pwsh: 0, powershell: 0 };
  return (file, args, opts) => {
    const name = file === scene.tarPath ? 'tar' : path.basename(file);
    const wanted = Array.isArray(behaviour[name])
      ? behaviour[name][Math.min(seen[name], behaviour[name].length - 1)]
      : behaviour[name];
    seen[name] += 1;
    scene.calls.push({ name, file, args, env: opts.env });
    if (wanted === 'enoent') {
      const err = new Error(`spawn ${file} ENOENT`);
      err.code = 'ENOENT';
      return { error: err };
    }
    if (wanted === 'ok') {
      fs.writeFileSync(scene.binaryPath, 'binary');
      return { status: 0, stdout: '', stderr: '' };
    }
    if (wanted === 'ps51') {
      return { status: 0, stdout: '', stderr: PS51_STDERR };
    }
    if (wanted === 'fail') {
      return { status: 2, stdout: '', stderr: '' };
    }
    if (wanted === 'lock') {
      return { status: 1, stdout: '', stderr: LOCK_STDERR };
    }
    throw new Error(`unexpected behaviour ${String(wanted)} for ${name}`);
  };
}

// Runs extractZip against the scene's fake win32 and returns
// { error } (null when it resolved).
async function runExtractZip(scene, behaviour) {
  const { extractZip } = require(POSTINSTALL);
  const origLog = console.log;
  console.log = () => {};
  try {
    await extractZip(scene.zipPath, scene.destDir, 'bd.exe', {
      platform: 'win32',
      env: { SystemRoot: scene.systemRoot },
      spawnSync: fakeSpawnSync(scene, behaviour),
      sleep: (ms) => { scene.sleeps.push(ms); },
    });
    return { error: null };
  } catch (err) {
    return { error: err };
  } finally {
    console.log = origLog;
  }
}

async function withScene(fn) {
  const scene = makeScene();
  try {
    await fn(scene);
  } finally {
    fs.rmSync(scene.parent, { recursive: true, force: true });
  }
}

function spawnNames(scene) {
  return scene.calls.map((c) => c.name);
}

// AC-1: with the inbox System32 tar.exe present and working, extractZip
// spawns it by absolute path, without a shell, and never falls back to a
// PowerShell whose Expand-Archive is broken (the PS 5.1 report).
function tarExtractsDespiteBrokenPowerShell() {
  return withScene(async (scene) => {
    fs.writeFileSync(scene.tarPath, ''); // the inbox tar.exe exists
    const { error } = await runExtractZip(scene, { tar: 'ok', pwsh: 'ps51', powershell: 'ps51' });
    if (error) throw error;
    assert.ok(fs.existsSync(scene.binaryPath), 'bd.exe was not extracted');
    assert.deepStrictEqual(spawnNames(scene), ['tar'],
      `expected only the tar.exe spawn, got ${JSON.stringify(spawnNames(scene))}`);
    const only = scene.calls[0];
    assert.strictEqual(only.file, scene.tarPath, 'tar.exe was not spawned by absolute path');
    assert.deepStrictEqual(only.args, ['-xf', scene.zipPath, '-C', scene.destDir],
      'tar.exe was not spawned with -xf <zip> -C <dest>');
  });
}

// AC-2: with no System32 tar.exe and no pwsh installed, extraction falls
// back to Windows PowerShell: -NoProfile -NonInteractive -Command runs
// Expand-Archive -LiteralPath, and both paths travel through the child's
// environment, never through the command text — spaces and apostrophes in
// the npm prefix then need no quoting.
function powershellFallbackPassesPathsWithoutEmbeddingThem() {
  return withScene(async (scene) => {
    // no tar.exe in the fake SystemRoot; pwsh is not installed
    const { error } = await runExtractZip(scene, { tar: 'ok', pwsh: 'enoent', powershell: 'ok' });
    if (error) throw error;
    assert.ok(fs.existsSync(scene.binaryPath), 'bd.exe was not extracted');
    assert.deepStrictEqual(spawnNames(scene), ['pwsh', 'powershell'],
      `expected pwsh then powershell, got ${JSON.stringify(spawnNames(scene))}`);
    const ps = scene.calls.find((c) => c.name === 'powershell');
    assert.deepStrictEqual(ps.args.slice(0, 3), ['-NoProfile', '-NonInteractive', '-Command'],
      'powershell was not invoked with -NoProfile -NonInteractive -Command');
    const script = ps.args[3];
    assert.ok(script.includes('Expand-Archive -LiteralPath $env:BD_POSTINSTALL_ZIP'),
      `script does not use Expand-Archive -LiteralPath with the env var: ${script}`);
    assert.ok(script.includes('-DestinationPath $env:BD_POSTINSTALL_DEST'),
      `script does not read the destination from the env: ${script}`);
    assert.ok(script.includes('-Force'), `script does not pass -Force: ${script}`);
    assert.ok(!script.includes(scene.zipPath) && !script.includes(scene.destDir),
      `command text embeds a path: ${script}`);
    assert.strictEqual(ps.env.BD_POSTINSTALL_ZIP, scene.zipPath,
      'the zip path did not travel through the child env');
    assert.strictEqual(ps.env.BD_POSTINSTALL_DEST, scene.destDir,
      'the destination did not travel through the child env');
    const pwsh = scene.calls.find((c) => c.name === 'pwsh');
    assert.deepStrictEqual(pwsh.args, ps.args, 'pwsh was not invoked like powershell');
    assert.strictEqual(pwsh.env.BD_POSTINSTALL_ZIP, scene.zipPath);
  });
}

// AC-3: an extractor that starts but fails (non-zero exit, or exit 0 with
// no binary afterwards — the PS 5.1 behaviour) falls through to the next
// extractor in order.
function failedExtractorFallsThroughToTheNext() {
  return withScene(async (scene) => {
    fs.writeFileSync(scene.tarPath, '');
    const { error } = await runExtractZip(scene, { tar: 'fail', pwsh: 'ok', powershell: 'ps51' });
    if (error) throw error;
    assert.ok(fs.existsSync(scene.binaryPath), 'bd.exe was not extracted');
    assert.deepStrictEqual(spawnNames(scene), ['tar', 'pwsh'],
      `expected tar then pwsh, got ${JSON.stringify(spawnNames(scene))}`);
  });
}

// AC-3: when every available extractor fails without lock wording,
// extractZip rejects once — no backoff — with a message that starts
// 'Failed to extract archive:' and names each extractor that ran with its
// status and stderr.
function allExtractorsFailRejectsOnceWithPerExtractorDetail() {
  return withScene(async (scene) => {
    fs.writeFileSync(scene.tarPath, '');
    const { error } = await runExtractZip(scene, { tar: 'fail', pwsh: 'enoent', powershell: 'ps51' });
    assert.ok(error, 'extractZip resolved although every extractor failed');
    assert.ok(error.message.startsWith('Failed to extract archive:'),
      `message does not start with the expected prefix: ${error.message}`);
    assert.ok(error.message.includes('tar.exe'), `message does not name tar.exe: ${error.message}`);
    assert.ok(error.message.includes('powershell'), `message does not name powershell: ${error.message}`);
    assert.ok(error.message.includes(PS51_STDERR), `message does not carry the stderr: ${error.message}`);
    assert.ok(!error.message.includes('pwsh'),
      `message names pwsh although it never ran: ${error.message}`);
    assert.deepStrictEqual(spawnNames(scene), ['tar', 'pwsh', 'powershell'],
      'extractors were not tried once each, in order');
    assert.deepStrictEqual(scene.sleeps.filter((ms) => ms >= 500), [],
      'a non-lock failure backed off');
  });
}

// AC-4: when every extractor in an attempt reports the existing lock
// wording, extractZip backs off (500ms, then 1s, ...) and re-runs the
// whole chain from tar.exe; it resolves as soon as an extractor succeeds.
function lockWordingRetriesTheWholeChain() {
  return withScene(async (scene) => {
    fs.writeFileSync(scene.tarPath, '');
    const { error } = await runExtractZip(scene, {
      tar: ['lock', 'ok'],
      pwsh: 'lock',
      powershell: 'lock',
    });
    if (error) throw error;
    assert.ok(fs.existsSync(scene.binaryPath), 'bd.exe was not extracted');
    assert.deepStrictEqual(scene.sleeps.filter((ms) => ms >= 500), [500],
      `expected one 500ms backoff, got ${JSON.stringify(scene.sleeps)}`);
    const tarSpawns = scene.calls.filter((c) => c.name === 'tar').length;
    assert.strictEqual(tarSpawns, 2, `tar.exe was not re-run after the backoff (${tarSpawns} spawns)`);
  });
}

// AC-4: a lock that never lifts exhausts the 5 attempts with the existing
// backoff sequence and rejects with 'Failed to extract archive after 5
// attempts:'.
function persistentLockExhaustsBackoff() {
  return withScene(async (scene) => {
    fs.writeFileSync(scene.tarPath, '');
    const { error } = await runExtractZip(scene, { tar: 'lock', pwsh: 'lock', powershell: 'lock' });
    assert.ok(error, 'extractZip resolved although the lock never lifted');
    assert.ok(error.message.startsWith('Failed to extract archive after 5 attempts:'),
      `message does not start with the exhausted prefix: ${error.message}`);
    assert.deepStrictEqual(scene.sleeps.filter((ms) => ms >= 500), [500, 1000, 2000, 4000],
      `expected the 500/1000/2000/4000 backoff, got ${JSON.stringify(scene.sleeps)}`);
    for (const name of ['tar', 'pwsh', 'powershell']) {
      const spawns = scene.calls.filter((c) => c.name === name).length;
      assert.strictEqual(spawns, 5, `${name} ran ${spawns} times, expected once per attempt`);
    }
  });
}

const TESTS = [
  ['win32: inbox tar.exe extracts, broken PowerShell never spawned', tarExtractsDespiteBrokenPowerShell],
  ['win32: powershell fallback gets its paths via the environment', powershellFallbackPassesPathsWithoutEmbeddingThem],
  ['win32: a failed extractor falls through to the next one', failedExtractorFallsThroughToTheNext],
  ['win32: all extractors failing rejects once, naming each outcome', allExtractorsFailRejectsOnceWithPerExtractorDetail],
  ['win32: lock wording backs off and re-runs the chain from tar.exe', lockWordingRetriesTheWholeChain],
  ['win32: a persistent lock exhausts the 5-attempt backoff', persistentLockExhaustsBackoff],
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

// An extraction that never settles must fail the suite, not hang the gate.
const suiteTimeout = setTimeout(() => {
  console.error(`✗ suite timed out after ${SUITE_TIMEOUT_MS} ms`);
  process.exit(1);
}, SUITE_TIMEOUT_MS);
suiteTimeout.unref();

main().then(() => clearTimeout(suiteTimeout), (err) => {
  console.error(err);
  process.exit(1);
});
