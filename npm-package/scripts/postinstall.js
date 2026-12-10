#!/usr/bin/env node

const https = require('https');
const fs = require('fs');
const path = require('path');
const os = require('os');
const { execSync } = require('child_process');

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

// Extract zip file (for Windows) with retry logic
async function extractZip(zipPath, destDir, binaryName) {
  console.log(`Extracting ${zipPath}...`);

  const maxRetries = 5;
  const baseDelayMs = 500;

  // Windows PowerShell 5.1 ships a broken Expand-Archive: Microsoft.PowerShell.Archive
  // calls ZipFile.ExtractToDirectory(source, dest, overwrite) with 3 arguments, but
  // .NET Framework (PS 5.1) only exposes the 2-argument overload, so every call fails
  // with "Cannot find an overload for ExtractToDirectory and the argument count: 3".
  // Prefer tar.exe (bsdtar, inbox on Windows 10 1803+), then pwsh 7+ Expand-Archive,
  // and only fall back to powershell 5.1 Expand-Archive as a last resort.
  function extractZipWindows() {
    const tarCmd = `tar -xf "${zipPath}" -C "${destDir}"`;
    try {
      execSync(tarCmd, { stdio: 'pipe' });
      return;
    } catch (tarErr) {
      const tarText = `${tarErr.message} ${tarErr.stderr ? tarErr.stderr.toString() : ''}`;
      if (/not recognized|ENOENT|no such file/i.test(tarText)) {
        // tar not available, fall through to PowerShell options
      } else {
        throw tarErr;
      }
    }
    try {
      execSync(`pwsh -NoProfile -Command "Expand-Archive -Path '${zipPath}' -DestinationPath '${destDir}' -Force"`, { stdio: 'pipe' });
    } catch (pwshErr) {
      const pwshText = `${pwshErr.message} ${pwshErr.stderr ? pwshErr.stderr.toString() : ''}`;
      if (/not recognized|ENOENT|no such file/i.test(pwshText)) {
        execSync(`powershell -command "Expand-Archive -Path '${zipPath}' -DestinationPath '${destDir}' -Force"`, { stdio: 'pipe' });
      } else {
        throw pwshErr;
      }
    }
  }

  for (let attempt = 1; attempt <= maxRetries; attempt++) {
    try {
      // Use unzip command or tar/PowerShell on Windows
      if (os.platform() === 'win32') {
        extractZipWindows();
      } else {
        execSync(`unzip -o "${zipPath}" -d "${destDir}"`, { stdio: 'pipe' });
      }

      // The binary should now be in destDir
      const extractedBinary = path.join(destDir, binaryName);

      // Windows NTFS metadata visibility lag: fs.existsSync may return false
      // immediately after Expand-Archive returns (GH#2741, same class as #1683).
      // Poll with short delay before concluding the binary is missing.
      let found = fs.existsSync(extractedBinary);
      if (!found && os.platform() === 'win32') {
        for (let poll = 0; poll < 10; poll++) {
          await sleep(200);
          if (fs.existsSync(extractedBinary)) {
            found = true;
            break;
          }
        }
      }
      if (!found) {
        throw new Error(`Binary not found after extraction: ${extractedBinary}`);
      }

      console.log(`Binary extracted to: ${extractedBinary}`);
      return; // Success
    } catch (err) {
      // Combine all available error output for reliable detection.
      // With stdio: 'pipe', the PowerShell error text is in err.stderr,
      // while err.message only contains "Command failed: ...".
      const stderr = err.stderr ? err.stderr.toString() : '';
      const errorText = `${err.message} ${stderr}`;

      const isFileLockError =
        errorText.includes('being used by another process') ||
        errorText.includes('Access is denied') ||
        errorText.includes('cannot access the file') ||
        errorText.includes('EBUSY');

      if (isFileLockError && attempt < maxRetries) {
        const delayMs = baseDelayMs * Math.pow(2, attempt - 1);
        console.log(`File appears locked (attempt ${attempt}/${maxRetries}). Retrying in ${delayMs}ms...`);
        await sleep(delayMs);
      } else if (attempt === maxRetries) {
        throw new Error(`Failed to extract archive after ${maxRetries} attempts: ${err.message}\n${stderr}`);
      } else {
        throw new Error(`Failed to extract archive: ${err.message}\n${stderr}`);
      }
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

module.exports = { downloadFile };
