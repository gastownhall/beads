#!/usr/bin/env node

/**
 * Regression test (bd-jd7jtq / PR #8770): on stock Windows, PowerShell 5.1
 * Expand-Archive always fails ("Cannot find an overload for
 * \"ExtractToDirectory\" and the argument count: \"3\"."), while the inbox
 * tar.exe extracts the same zip fine, so extractZip must not depend solely
 * on Expand-Archive.
 *
 * Adapted from the C1 triage repro to the approved design's test seam: the
 * fix spawns extractors with child_process.spawnSync (no shell) behind a
 * deps parameter ({ platform, spawnSync, env, sleep }), so this drives the
 * same stock-Windows scenario — tar.exe present and working, pwsh not
 * installed, powershell hitting the PS 5.1 overload — through that seam
 * instead of by faking execSync.
 *
 *   node npm-package/test/extract-zip-ps51.test.js
 */

'use strict';

const assert = require('assert');
const fs = require('fs');
const os = require('os');
const path = require('path');

const POSTINSTALL = path.join(__dirname, '..', 'scripts', 'postinstall.js');
const PS51_STDERR =
  'Cannot find an overload for "ExtractToDirectory" and the argument count: "3".';

async function main() {
  const { extractZip } = require(POSTINSTALL);

  const parent = fs.mkdtempSync(path.join(os.tmpdir(), 'bd-extract-ps51-'));
  try {
    const destDir = path.join(parent, 'bin');
    fs.mkdirSync(destDir);
    const zipPath = path.join(parent, 'beads_windows_amd64.zip');
    fs.writeFileSync(zipPath, 'zip bytes');
    const systemRoot = path.join(parent, 'SystemRoot');
    fs.mkdirSync(path.join(systemRoot, 'System32'), { recursive: true });
    const tarPath = path.join(systemRoot, 'System32', 'tar.exe');
    fs.writeFileSync(tarPath, ''); // the inbox tar.exe exists
    const binaryPath = path.join(destDir, 'bd.exe');

    const calls = [];
    const spawnSync = (file, args, opts) => {
      calls.push(file);
      if (file === tarPath) {
        fs.writeFileSync(binaryPath, 'binary'); // tar -xf extracts the zip
        return { status: 0, stdout: '', stderr: '' };
      }
      if (file === 'pwsh') {
        const err = new Error('spawn pwsh ENOENT'); // pwsh 7 not installed
        err.code = 'ENOENT';
        return { error: err };
      }
      // Windows PowerShell 5.1: prints the overload error, exits 0 without
      // extracting.
      return { status: 0, stdout: '', stderr: PS51_STDERR };
    };

    await extractZip(zipPath, destDir, 'bd.exe', {
      platform: 'win32',
      env: { SystemRoot: systemRoot },
      spawnSync,
      sleep: () => {},
    });

    assert.ok(fs.existsSync(binaryPath), 'bd.exe not extracted');
    assert.deepStrictEqual(calls, [tarPath],
      `extractZip must extract with the inbox tar.exe and not depend on Expand-Archive: spawned ${calls.join(', ')}`);
    console.log('PASS: extractZip extracts on stock Windows despite broken PS 5.1 Expand-Archive');
  } finally {
    fs.rmSync(parent, { recursive: true, force: true });
  }
}

main().catch((e) => {
  console.error('FAIL: ' + e.message);
  process.exit(1);
});
