#!/usr/bin/env node

const https = require('https');
const fs = require('fs');
const path = require('path');
const os = require('os');
const { execSync, spawnSync } = require('child_process');

// Get package version to determine which release to download
const packageJson = require('../package.json');
const VERSION = packageJson.version;

// Determine platform and architecture
function getPlatformInfo() {
  const platform = os.platform();
  const arch = os.arch();

  let platformName;
  let archName;
  let binaryName = 'bd';

  // Map Node.js platform names to GitHub release names
  switch (platform) {
    case 'darwin':
      platformName = 'darwin';
      break;
    case 'linux':
      platformName = 'linux';
      break;
    case 'android':
      platformName = 'android';
      break;
    case 'win32':
      platformName = 'windows';
      binaryName = 'bd.exe';
      break;
    default:
      throw new Error(`Unsupported platform: ${platform}`);
  }

  // Map Node.js arch names to GitHub release names
  switch (arch) {
    case 'x64':
      archName = 'amd64';
      break;
    case 'arm64':
      archName = 'arm64';
      break;
    default:
      throw new Error(`Unsupported architecture: ${arch}`);
  }

  return { platformName, archName, binaryName };
}

// Download file from URL
function downloadFile(url, dest) {
  return new Promise((resolve, reject) => {
    console.log(`Downloading from: ${url}`);
    const file = fs.createWriteStream(dest);

    const request = https.get(url, (response) => {
      // Handle redirects
      if (response.statusCode === 301 || response.statusCode === 302) {
        const redirectUrl = response.headers.location;
        console.log(`Following redirect to: ${redirectUrl}`);
        response.destroy();
        request.destroy();
        file.close((closeErr) => {
          if (closeErr) {
            fs.unlink(dest, () => {});
            reject(closeErr);
            return;
          }
          // The recursive stream truncates dest; an asynchronous unlink could remove its download.
          downloadFile(redirectUrl, dest).then(resolve).catch(reject);
        });
        return;
      }

      if (response.statusCode !== 200) {
        const error = new Error(`Failed to download: HTTP ${response.statusCode}`);
        response.destroy();
        request.destroy();
        file.close(() => {
          fs.unlink(dest, () => {});
          reject(error);
        });
        return;
      }

      response.on('error', (err) => {
        file.close(() => {
          fs.unlink(dest, () => {});
          reject(err);
        });
      });

      response.pipe(file);

      file.on('finish', () => {
        // Wait for file.close() to complete before resolving
        // This is critical on Windows where the file may still be locked
        file.close((err) => {
          if (err) reject(err);
          else {
            response.destroy();
            resolve();
          }
        });
      });
    });

    request.on('error', (err) => {
      fs.unlink(dest, () => {});
      reject(err);
    });

    file.on('error', (err) => {
      fs.unlink(dest, () => {});
      reject(err);
    });
  });
}

// Extract tar.gz file
function extractTarGz(tarGzPath, destDir, binaryName) {
  console.log(`Extracting ${tarGzPath}...`);

  try {
    // Use tar command to extract
    execSync(`tar -xzf "${tarGzPath}" -C "${destDir}"`, { stdio: 'inherit' });

    // The binary should now be in destDir
    const extractedBinary = path.join(destDir, binaryName);

    if (!fs.existsSync(extractedBinary)) {
      throw new Error(`Binary not found after extraction: ${extractedBinary}`);
    }

    // Make executable on Unix-like systems (Linux, macOS, Android)
    if (os.platform() !== 'win32') {
      fs.chmodSync(extractedBinary, 0o755);
    }

    console.log(`Binary extracted to: ${extractedBinary}`);
  } catch (err) {
    throw new Error(`Failed to extract archive: ${err.message}`);
  }
}

// Sleep helper for retry logic
function sleep(ms) {
  return new Promise(resolve => setTimeout(resolve, ms));
}

// Wait for a file to become accessible (Windows file lock workaround).
// After fs.createWriteStream closes, Windows may hold the file lock for a
// short period. This function polls until the file can be opened exclusively.
async function waitForFileAccess(filePath, timeoutMs = 30000) {
  const intervalMs = 200;
  const startTime = Date.now();

  while (Date.now() - startTime < timeoutMs) {
    try {
      const fd = fs.openSync(filePath, 'r+');
      fs.closeSync(fd);
      return; // File is accessible
    } catch (err) {
      if (err.code === 'EBUSY' || err.code === 'EPERM') {
        await sleep(intervalMs);
      } else {
        return; // Not a lock error — let extraction attempt handle it
      }
    }
  }
  // Timed out, but proceed anyway — extractZip has its own retry logic
  console.warn(`Warning: file ${path.basename(filePath)} may still be locked after ${timeoutMs}ms, attempting extraction anyway...`);
}

// PowerShell script run by both PowerShell extractors. The zip and
// destination paths travel through the child's environment, so an npm
// prefix containing spaces or an apostrophe needs no quoting, and
// $ErrorActionPreference='Stop' turns a failed Expand-Archive into a
// non-zero exit instead of PS 5.1's exit 0.
const PS_EXTRACT_SCRIPT =
  "$ErrorActionPreference='Stop'; $ProgressPreference='SilentlyContinue'; " +
  'Expand-Archive -LiteralPath $env:BD_POSTINSTALL_ZIP -DestinationPath $env:BD_POSTINSTALL_DEST -Force';

// Ordered Windows zip extractors, tried in sequence by extractZip:
// 1. the inbox tar.exe (Windows 10 1803+), by absolute System32 path — a
//    bare "tar" could find GNU tar from Git Bash/MSYS2/Cygwin on PATH,
//    which cannot read zip archives;
// 2. PowerShell 7 (pwsh), when installed;
// 3. Windows PowerShell — whose in-box Expand-Archive always fails on
//    PS 5.1 ("Cannot find an overload for ExtractToDirectory and the
//    argument count: 3") and exits without extracting (bd-jd7jtq / PR
//    #8770), so it is only a last resort.
function windowsExtractors(zipPath, destDir, env) {
  const extractors = [];
  const tarPath = path.join(env.SystemRoot || env.windir || 'C:\\Windows', 'System32', 'tar.exe');
  if (fs.existsSync(tarPath)) {
    extractors.push({ name: tarPath, file: tarPath, args: ['-xf', zipPath, '-C', destDir] });
  }
  const psArgs = ['-NoProfile', '-NonInteractive', '-Command', PS_EXTRACT_SCRIPT];
  extractors.push({ name: 'pwsh', file: 'pwsh', args: psArgs });
  extractors.push({ name: 'powershell', file: 'powershell', args: psArgs });
  return extractors;
}

// One pass over the ordered Windows extractors, spawned without a shell.
// Success is judged by the binary appearing, not by the exit code: PS 5.1
// exits 0 after the Expand-Archive overload error without extracting
// anything. Returns null on success, or a failure summary naming each
// extractor that ran with its status and stderr when every one failed.
async function runWindowsExtractors(zipPath, destDir, binaryName, deps, sleepFn) {
  const spawnSyncFn = deps.spawnSync || spawnSync;
  const env = deps.env || process.env;
  const extractedBinary = path.join(destDir, binaryName);
  const failures = [];

  for (const extractor of windowsExtractors(zipPath, destDir, env)) {
    let result;
    try {
      result = spawnSyncFn(extractor.file, extractor.args, {
        env: Object.assign({}, env, {
          BD_POSTINSTALL_ZIP: zipPath,
          BD_POSTINSTALL_DEST: destDir,
        }),
        encoding: 'utf8',
      });
    } catch (err) {
      result = { error: err };
    }

    // A missing extractor (spawn ENOENT, e.g. pwsh 7 not installed) is not
    // an extraction failure: note it and try the next one. Unlike matching
    // "is not recognized" text, the ENOENT code does not depend on the
    // shell's display language.
    if (result.error && result.error.code === 'ENOENT') {
      console.log(`Extractor ${extractor.name} not available, trying the next one`);
      continue;
    }

    if (!result.error && result.status === 0) {
      // Windows NTFS metadata visibility lag: fs.existsSync may return false
      // immediately after the extractor returns (GH#2741, same class as
      // #1683). Poll with short delay before concluding the binary is
      // missing.
      let found = fs.existsSync(extractedBinary);
      for (let poll = 0; !found && poll < 10; poll++) {
        await sleepFn(200);
        found = fs.existsSync(extractedBinary);
      }
      if (found) {
        console.log(`Binary extracted to: ${extractedBinary} (via ${extractor.name})`);
        return null;
      }
    }

    const detail = result.error
      ? `${result.error.message}${result.error.code ? ` (${result.error.code})` : ''}`
      : `exit ${result.status}${result.stderr ? ` ${result.stderr.toString().trim()}` : ''}`;
    failures.push(`${extractor.name}: ${detail}`);
    console.log(`Extractor ${extractor.name} failed (${detail})`);
  }
  if (failures.length === 0) {
    return 'no Windows extractor could be spawned (System32 tar.exe absent, pwsh and powershell not found)';
  }
  return failures.join('; ');
}

// The non-Windows extractor: a single unzip command. Returns null on
// success, or failure text for extractZip's shared retry decision.
function runUnzip(zipPath, destDir, binaryName) {
  try {
    execSync(`unzip -o "${zipPath}" -d "${destDir}"`, { stdio: 'pipe' });

    // The binary should now be in destDir
    const extractedBinary = path.join(destDir, binaryName);
    if (!fs.existsSync(extractedBinary)) {
      throw new Error(`Binary not found after extraction: ${extractedBinary}`);
    }

    console.log(`Binary extracted to: ${extractedBinary}`);
    return null; // Success
  } catch (err) {
    // Combine all available error output for reliable detection.
    // With stdio: 'pipe', the unzip error text is in err.stderr,
    // while err.message only contains "Command failed: ...".
    const stderr = err.stderr ? err.stderr.toString() : '';
    return `${err.message}\n${stderr}`;
  }
}

// Extract zip file (for Windows) with retry logic.
// deps is a test seam: platform (default os.platform()), spawnSync, env and
// sleep can be overridden so the win32 branch is testable on any host;
// production callers pass nothing.
async function extractZip(zipPath, destDir, binaryName, deps = {}) {
  console.log(`Extracting ${zipPath}...`);

  const platform = deps.platform || os.platform();
  const sleepFn = deps.sleep || sleep;
  const maxRetries = 5;
  const baseDelayMs = 500;

  for (let attempt = 1; attempt <= maxRetries; attempt++) {
    // One attempt: the ordered Windows extractor chain, or the single unzip
    // command everywhere else. Returns null once the binary is present, or
    // failure text for the shared retry decision below.
    const failureText = (platform === 'win32')
      ? await runWindowsExtractors(zipPath, destDir, binaryName, deps, sleepFn)
      : runUnzip(zipPath, destDir, binaryName);

    if (failureText === null) {
      return; // Success
    }

    const isFileLockError =
      failureText.includes('being used by another process') ||
      failureText.includes('Access is denied') ||
      failureText.includes('cannot access the file') ||
      failureText.includes('EBUSY');

    if (isFileLockError && attempt < maxRetries) {
      const delayMs = baseDelayMs * Math.pow(2, attempt - 1);
      console.log(`File appears locked (attempt ${attempt}/${maxRetries}). Retrying in ${delayMs}ms...`);
      await sleepFn(delayMs);
    } else if (attempt === maxRetries) {
      throw new Error(`Failed to extract archive after ${maxRetries} attempts: ${failureText}`);
    } else {
      throw new Error(`Failed to extract archive: ${failureText}`);
    }
  }
}

// Main installation function
async function install() {
  try {
    const { platformName, archName, binaryName } = getPlatformInfo();

    console.log(`Installing bd v${VERSION} for ${platformName}-${archName}...`);

    // Determine destination paths
    const binDir = path.join(__dirname, '..', 'bin');
    const binaryPath = path.join(binDir, binaryName);

    // Ensure bin directory exists
    if (!fs.existsSync(binDir)) {
      fs.mkdirSync(binDir, { recursive: true });
    }

    // Construct download URL
    // Format: https://github.com/gastownhall/beads/releases/download/v0.21.5/beads_0.21.5_darwin_amd64.tar.gz
    const releaseVersion = VERSION;
    const archiveExt = platformName === 'windows' ? 'zip' : 'tar.gz';
    const archiveName = `beads_${releaseVersion}_${platformName}_${archName}.${archiveExt}`;
    const downloadUrl = `https://github.com/gastownhall/beads/releases/download/v${releaseVersion}/${archiveName}`;
    const archivePath = path.join(binDir, archiveName);

    // Download the archive
    console.log(`Downloading bd binary...`);
    await downloadFile(downloadUrl, archivePath);

    // On Windows, wait for the OS to release the file lock before extracting.
    // Windows may hold the file handle for a short time after close().
    if (process.platform === 'win32') {
      await waitForFileAccess(archivePath);
    }

    // Extract the archive based on platform
    if (platformName === 'windows') {
      await extractZip(archivePath, binDir, binaryName);
    } else {
      extractTarGz(archivePath, binDir, binaryName);
    }

    // Clean up archive
    fs.unlinkSync(archivePath);

    // Verify the binary works
    try {
      const output = execSync(`"${binaryPath}" version`, { encoding: 'utf8' });
      console.log(`✓ bd installed successfully: ${output.trim()}`);
    } catch (err) {
      throw new Error(`Binary verification failed: ${err.message}`);
    }

  } catch (err) {
    console.error(`Error installing bd: ${err.message}`);
    console.error('');
    console.error('Installation failed. You can try:');
    console.error('1. Installing manually from: https://github.com/gastownhall/beads/releases');
    console.error('2. Using the install script: curl -fsSL https://raw.githubusercontent.com/gastownhall/beads/main/scripts/install.sh | bash');
    console.error('3. Opening an issue: https://github.com/gastownhall/beads/issues');
    process.exit(1);
  }
}

// Run installation if not in CI environment. Guarded so the module can be
// required (for tests) without starting an installation.
if (require.main === module) {
  if (!process.env.CI) {
    install();
  } else {
    console.log('Skipping binary download in CI environment');
  }
}

module.exports = { downloadFile, extractZip };
