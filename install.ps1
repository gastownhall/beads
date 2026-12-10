# Beads (bd) Windows installer
# Usage:
#   irm https://raw.githubusercontent.com/gastownhall/beads/main/install.ps1 | iex

Set-StrictMode -Version Latest
$ErrorActionPreference = "Stop"

$Script:SkipGoInstall = $env:BEADS_INSTALL_SKIP_GOINSTALL -eq "1"
$Script:SourceOverride = $env:BEADS_INSTALL_SOURCE
$Script:NoModifyPath = $env:BEADS_INSTALL_NO_MODIFY_PATH -eq "1"

function Write-Info($Message)    { Write-Host "==> $Message" -ForegroundColor Cyan }
function Write-Success($Message) { Write-Host "==> $Message" -ForegroundColor Green }
function Write-WarningMsg($Message) { Write-Warning $Message }
function Write-Err($Message)     { Write-Host "Error: $Message" -ForegroundColor Red }

# PATH handling (#8706). Never print a setx command for PATH ("$Env:PATH;<dir>"): setx cuts
# values at 1024 characters, which drops a directory appended last, and
# $Env:PATH is the expanded machine + user PATH, so it would also copy system
# entries into the user PATH and freeze every %VAR% entry. Ensure-DirOnPath
# appends the directory to the raw user PATH in the registry instead.

# ConvertTo-PathListKey normalizes a PATH entry for comparison: trimmed, one
# pair of surrounding double quotes removed, %VAR% references expanded, '/' as
# '\' and one trailing '\' dropped (except from a drive root such as C:\).
# Relative entries are not resolved, so '.' never matches an install
# directory; a miss only costs a harmless duplicate entry.
function ConvertTo-PathListKey {
    param([AllowNull()][AllowEmptyString()][string]$Entry)

    if (-not $Entry) { return "" }
    $value = $Entry.Trim()
    if ($value.Length -ge 2 -and $value.StartsWith('"') -and $value.EndsWith('"')) {
        $value = $value.Substring(1, $value.Length - 2).Trim()
    }
    $value = [Environment]::ExpandEnvironmentVariables($value).Replace('/', '\')
    $isDriveRoot = $value.Length -eq 3 -and $value[1] -eq ':'
    if ($value.Length -gt 1 -and $value.EndsWith('\') -and -not $isDriveRoot) {
        $value = $value.Substring(0, $value.Length - 1)
    }
    return $value
}

# Test-PathListContainsDir reports whether a ';'-separated PATH list holds Dir,
# comparing normalized entries case-insensitively.
function Test-PathListContainsDir {
    param(
        [AllowNull()][AllowEmptyString()][string]$PathList,
        [Parameter(Mandatory)][AllowEmptyString()][string]$Dir
    )

    if (-not $PathList) { return $false }
    $want = ConvertTo-PathListKey -Entry $Dir
    if (-not $want) { return $false }
    foreach ($entry in $PathList.Split(';')) {
        $have = ConvertTo-PathListKey -Entry $entry
        if ($have -and [string]::Equals($have, $want, [StringComparison]::OrdinalIgnoreCase)) { return $true }
    }
    return $false
}

# Get-RawUserPath returns HKCU\<SubKey>\Path without expanding %VAR%
# references, or $null when it is absent or not a string.
function Get-RawUserPath {
    param([string]$SubKey = "Environment")

    $key = [Microsoft.Win32.Registry]::CurrentUser.OpenSubKey($SubKey)
    if ($null -eq $key) { return $null }
    try {
        $value = $key.GetValue("Path", $null, [Microsoft.Win32.RegistryValueOptions]::DoNotExpandEnvironmentNames)
    } finally {
        $key.Close()
    }
    if ($value -is [string]) { return $value }
    return $null
}

# Join-PathListEntry appends Dir to a ';'-separated PATH list and changes
# nothing else in it.
function Join-PathListEntry {
    param(
        [AllowNull()][AllowEmptyString()][string]$PathList,
        [Parameter(Mandatory)][string]$Dir
    )

    if (-not $PathList) { return $Dir }
    if ($PathList.EndsWith(';')) { return $PathList + $Dir }
    return $PathList + ';' + $Dir
}

# Send-EnvironmentChange tells running programs (Explorer, so new terminals)
# that the environment changed: .NET broadcasts WM_SETTINGCHANGE on every
# User-target write, so it sets and deletes a throwaway user variable. The
# PATH value is already written when it runs, so a failure here only means
# new terminals may need a sign-out to see it: it never throws.
function Send-EnvironmentChange {
    try {
        [Environment]::SetEnvironmentVariable("BEADS_INSTALL_PATH_REFRESH", "1", "User")
        [Environment]::SetEnvironmentVariable("BEADS_INSTALL_PATH_REFRESH", [NullString]::Value, "User")
    } catch {
        Write-Info "If new terminals do not find bd, sign out and back in."
    }
}

# Add-DirToUserPath appends Dir to the raw user PATH (HKCU\Environment\Path),
# read without expanding %VAR% references and written back with its value kind,
# with no length cap. Returns $true after a write and $false when Dir is
# already there. -SubKey exists for tests, which point it at a scratch key.
function Add-DirToUserPath {
    param(
        [Parameter(Mandatory)][string]$Dir,
        [string]$SubKey = "Environment"
    )

    $key = [Microsoft.Win32.Registry]::CurrentUser.CreateSubKey($SubKey)
    if ($null -eq $key) { throw "could not open HKCU\$SubKey for writing" }
    try {
        $current = $key.GetValue("Path", $null, [Microsoft.Win32.RegistryValueOptions]::DoNotExpandEnvironmentNames)
        $kind = [Microsoft.Win32.RegistryValueKind]::ExpandString
        if ($null -ne $current) {
            $kind = $key.GetValueKind("Path")
            if ($kind -ne [Microsoft.Win32.RegistryValueKind]::String -and $kind -ne [Microsoft.Win32.RegistryValueKind]::ExpandString) {
                throw "HKCU\$SubKey\Path is a $kind value, not a string; leaving it unchanged"
            }
        }
        if (Test-PathListContainsDir -PathList ([string]$current) -Dir $Dir) { return $false }
        $key.SetValue("Path", (Join-PathListEntry -PathList ([string]$current) -Dir $Dir), $kind)
    } finally {
        $key.Close()
    }

    # Tell running programs (Explorer, so new terminals) that the environment
    # changed.
    Send-EnvironmentChange
    return $true
}

# Format-ManualPathCommand returns a one-line PowerShell command that appends
# Dir to the raw user PATH and changes nothing else in it: it reads the value
# without expanding %VAR% references and writes it back as REG_EXPAND_SZ.
# Set-ItemProperty does not tell Explorer, so the command then sets and
# deletes the throwaway variable Add-DirToUserPath uses, and terminals started
# from Start or the taskbar find bd too.
function Format-ManualPathCommand {
    param(
        [Parameter(Mandatory)][string]$Dir,
        [string]$RegistryPath = "HKCU:\Environment"
    )

    # Doubles every character PowerShell reads as a single quote: ' and the
    # typographic U+2018-U+201B, which a plain Replace("'", "''") misses.
    $quoted = [System.Management.Automation.Language.CodeGeneration]::EscapeSingleQuotedStringContent($Dir)
    $refresh = "[Environment]::SetEnvironmentVariable('BEADS_INSTALL_PATH_REFRESH', '1', 'User'); [Environment]::SetEnvironmentVariable('BEADS_INSTALL_PATH_REFRESH', [NullString]::Value, 'User')"
    return "Set-ItemProperty -Path $RegistryPath -Name Path -Type ExpandString -Value ((Get-Item $RegistryPath).GetValue('Path', '', 'DoNotExpandEnvironmentNames').TrimEnd(';') + ';$quoted'); $refresh"
}

function Write-ManualPathInstructions {
    param(
        [Parameter(Mandatory)][string]$Dir,
        [string]$SubKey = "Environment"
    )

    Write-Host "To add it to your user PATH yourself, run this in PowerShell, then open a new terminal:" -ForegroundColor Yellow
    Write-Host ("  " + (Format-ManualPathCommand -Dir $Dir -RegistryPath "HKCU:\$SubKey")) -ForegroundColor Yellow
}

# Ensure-DirOnPath puts a directory bd was installed to on the user PATH and
# on this session's PATH, so Verify-Install (and, under `irm | iex`, the
# user's shell) finds bd right away. With BEADS_INSTALL_NO_MODIFY_PATH=1 it
# changes neither and prints the command to run instead.
#
# It never throws: bd is already installed when it runs, and a throw would
# turn that into Install-FromRelease's "Failed to install from releases"
# fallback, or end the script elsewhere. Every failure is a warning.
function Ensure-DirOnPath {
    param(
        [AllowEmptyString()][string]$Dir,
        [string]$SubKey = "Environment"
    )

    try {
        # A ';' would split into several PATH entries and a '"' cannot be
        # quoted inside one (a multi-entry GOPATH is the realistic source).
        if (-not $Dir -or $Dir.Contains(';') -or $Dir.Contains('"')) {
            Write-WarningMsg "Not adding '$Dir' to PATH: a PATH entry cannot be empty or contain ';' or '`"'. Add the directory holding bd.exe to your PATH yourself."
            return
        }

        # Two questions, which the old process-only check conflated: is Dir on
        # the PATH new terminals get (user or machine), and is it on this one's.
        $persisted = $false
        try {
            $persisted = (Test-PathListContainsDir -PathList (Get-RawUserPath -SubKey $SubKey) -Dir $Dir) -or
                (Test-PathListContainsDir -PathList ([Environment]::GetEnvironmentVariable("Path", "Machine")) -Dir $Dir)
        } catch {
            # Unreadable: Add-DirToUserPath below reports the real error.
            $persisted = $false
        }
        $inSession = Test-PathListContainsDir -PathList $env:Path -Dir $Dir

        if ($Script:NoModifyPath) {
            if (-not $persisted) {
                Write-WarningMsg "$Dir is not on your PATH; leaving PATH unchanged (BEADS_INSTALL_NO_MODIFY_PATH=1)."
                Write-ManualPathInstructions -Dir $Dir -SubKey $SubKey
            } elseif (-not $inSession) {
                Write-Info "$Dir is on your PATH; open a new terminal to use bd."
            }
            return
        }

        if (-not $persisted) {
            try {
                if (Add-DirToUserPath -Dir $Dir -SubKey $SubKey) {
                    Write-Success "Added $Dir to your user PATH; new terminals will find bd."
                }
            } catch {
                Write-WarningMsg "Could not add $Dir to your user PATH: $($_.Exception.Message)"
                Write-ManualPathInstructions -Dir $Dir -SubKey $SubKey
            }
        }
        # Even when the registry write failed, so Verify-Install finds bd.
        if (-not $inSession) {
            $env:Path = Join-PathListEntry -PathList $env:Path -Dir $Dir
        }
    } catch {
        try {
            Write-WarningMsg "Could not update PATH for ${Dir}: $($_.Exception.Message)"
            Write-ManualPathInstructions -Dir $Dir -SubKey $SubKey
        } catch {
            # Nothing left to report through; the install itself succeeded.
        }
    }
}

# Create 'beads' alias (copy of bd.exe)
# On Windows, symlinks require admin privileges, so we create a copy instead
function Create-BeadsAlias {
    param([string]$BinDir)

    $bdPath = Join-Path $BinDir "bd.exe"
    $beadsPath = Join-Path $BinDir "beads.exe"

    if (Test-Path $bdPath) {
        Write-Info "Creating 'beads' alias..."
        try {
            Copy-Item -Path $bdPath -Destination $beadsPath -Force
            Write-Success "Created 'beads.exe' alias -> bd.exe"
        } catch {
            Write-WarningMsg "Failed to create beads.exe alias: $_"
        }
    }
}

function Test-GoSupport {
    $goCmd = Get-Command go -ErrorAction SilentlyContinue
    if (-not $goCmd) {
        return [pscustomobject]@{
            Present = $false
            MeetsRequirement = $false
            RawVersion = $null
        }
    }

    try {
        $output = & go version
    } catch {
        return [pscustomobject]@{
            Present = $false
            MeetsRequirement = $false
            RawVersion = $null
        }
    }

    $match = [regex]::Match($output, 'go(?<major>\d+)\.(?<minor>\d+)')
    if (-not $match.Success) {
        return [pscustomobject]@{
            Present = $true
            MeetsRequirement = $true
            RawVersion = $output
        }
    }

    $major = [int]$match.Groups["major"].Value
    $minor = [int]$match.Groups["minor"].Value
    $meets = ($major -gt 1) -or ($major -eq 1 -and $minor -ge 24)

    return [pscustomobject]@{
        Present = $true
        MeetsRequirement = $meets
        RawVersion = $output.Trim()
    }
}

function Install-WithGo {
    if ($Script:SkipGoInstall) {
        Write-Info "Skipping go install (BEADS_INSTALL_SKIP_GOINSTALL=1)."
        return $false
    }

    Write-Info "Installing bd via go install..."
    try {
        & go install -tags gms_pure_go github.com/steveyegge/beads/cmd/bd@latest
        if ($LASTEXITCODE -ne 0) {
            Write-WarningMsg "go install exited with code $LASTEXITCODE"
            return $false
        }
    } catch {
        Write-WarningMsg "go install failed: $_"
        return $false
    }
    # Prefer GOBIN if set, otherwise GOPATH/bin
    $gobin = (& go env GOBIN) 2>$null
    if ($gobin -and $gobin.Trim() -ne "") {
        $binDir = $gobin.Trim()
    } else {
        $gopath = (& go env GOPATH)
        if (-not $gopath) {
            return $true
        }
        $binDir = Join-Path $gopath "bin"
    }

    $bdPath = Join-Path $binDir "bd.exe"
    # Record where we expect the binary to have been installed in this run
    $Script:LastInstallPath = $bdPath

    if (-not (Test-Path $bdPath)) {
        Write-WarningMsg "bd.exe not found in $binDir after install"
    } else {
        # Create 'beads' alias
        Create-BeadsAlias -BinDir $binDir

        # The PATH step belongs here: a directory without bd.exe is never
        # persisted to the user PATH.
        Ensure-DirOnPath -Dir $binDir
    }

    return $true
}

function Get-WindowsArch {
    try {
        $arch = [System.Runtime.InteropServices.RuntimeInformation]::ProcessArchitecture
    } catch {
        $arch = $env:PROCESSOR_ARCHITECTURE
    }

    switch ($arch) {
        "X64" { return "amd64" }
        "AMD64" { return "amd64" }
        "Arm64" { return "arm64" }
        "ARM64" { return "arm64" }
        default { return $null }
    }
}

function Get-ExpectedReleaseChecksum {
    param(
        [Parameter(Mandatory)]$Release,
        [Parameter(Mandatory)][string]$AssetName,
        [Parameter(Mandatory)][string]$TempRoot
    )

    $checksumsAsset = $Release.assets | Where-Object { $_.name -eq "checksums.txt" } | Select-Object -First 1
    if (-not $checksumsAsset) {
        Write-WarningMsg "Release does not include checksums.txt; refusing unverified install."
        return $null
    }

    $checksumsPath = Join-Path $TempRoot "checksums.txt"
    try {
        Invoke-WebRequest -Uri $checksumsAsset.browser_download_url -OutFile $checksumsPath
    } catch {
        Write-WarningMsg "Failed to download checksums.txt: $_"
        return $null
    }

    foreach ($line in Get-Content -Path $checksumsPath) {
        $trimmed = $line.Trim()
        if ($trimmed -eq "") {
            continue
        }

        $parts = $trimmed -split '\s+'
        if ($parts.Count -ge 2 -and $parts[1].TrimStart("*") -eq $AssetName) {
            return $parts[0].ToLowerInvariant()
        }
    }

    Write-WarningMsg "No checksum entry found for $AssetName in checksums.txt"
    return $null
}

function Install-FromRelease {
    Write-Info "Installing bd from GitHub releases..."

    $arch = Get-WindowsArch
    if (-not $arch) {
        Write-WarningMsg "Unsupported Windows architecture. Falling back to source install."
        return $false
    }

    $apiUrl = "https://api.github.com/repos/gastownhall/beads/releases/latest"
    try {
        $release = Invoke-RestMethod -Uri $apiUrl -Headers @{ "User-Agent" = "beads-install" }
    } catch {
        Write-WarningMsg "Failed to fetch latest release: $_"
        return $false
    }

    $tag = $release.tag_name
    if (-not $tag) {
        Write-WarningMsg "Failed to parse latest release tag."
        return $false
    }

    $version = $tag.TrimStart("v")
    $assetName = "beads_${version}_windows_${arch}.zip"
    $asset = $release.assets | Where-Object { $_.name -eq $assetName } | Select-Object -First 1
    if (-not $asset) {
        Write-WarningMsg "No prebuilt asset found for $assetName. Falling back to source install."
        return $false
    }

    $tempRoot = Join-Path ([System.IO.Path]::GetTempPath()) ("beads-install-" + [guid]::NewGuid().ToString("N"))
    New-Item -ItemType Directory -Path $tempRoot | Out-Null
    $zipPath = Join-Path $tempRoot $assetName

    try {
        Write-Info "Downloading $assetName..."
        Invoke-WebRequest -Uri $asset.browser_download_url -OutFile $zipPath

        Write-Info "Verifying release checksum..."
        $expectedChecksum = Get-ExpectedReleaseChecksum -Release $release -AssetName $assetName -TempRoot $tempRoot
        if (-not $expectedChecksum) {
            return $false
        }

        $actualChecksum = (Get-FileHash -Path $zipPath -Algorithm SHA256).Hash.ToLowerInvariant()
        if ($actualChecksum -ne $expectedChecksum) {
            Write-WarningMsg "Checksum mismatch for $assetName; refusing to install."
            return $false
        }

        Write-Success "Checksum verified for $assetName"

        Write-Info "Extracting archive..."
        Microsoft.PowerShell.Archive\Expand-Archive -Path $zipPath -DestinationPath $tempRoot -Force

        $bdPath = Join-Path $tempRoot "bd.exe"
        if (-not (Test-Path $bdPath)) {
            Write-WarningMsg "bd.exe not found in release archive. Falling back to source install."
            return $false
        }

        $installDir = Join-Path $env:LOCALAPPDATA "Programs\bd"
        New-Item -ItemType Directory -Path $installDir -Force | Out-Null

        Copy-Item -Path $bdPath -Destination (Join-Path $installDir "bd.exe") -Force
        Write-Success "bd installed to $installDir\bd.exe"

        $Script:LastInstallPath = Join-Path $installDir "bd.exe"

        Ensure-DirOnPath -Dir $installDir
    } catch {
        Write-WarningMsg "Failed to install from releases: $_"
        return $false
    } finally {
        Remove-Item -Path $tempRoot -Recurse -Force -ErrorAction SilentlyContinue
    }

    return $true
}

function Install-FromSource {
    Write-Info "Building bd from source..."

    $tempRoot = Join-Path ([System.IO.Path]::GetTempPath()) ("beads-install-" + [guid]::NewGuid().ToString("N"))
    New-Item -ItemType Directory -Path $tempRoot | Out-Null

    try {
        $repoPath = Join-Path $tempRoot "beads"
        if ($Script:SourceOverride) {
            Write-Info "Using source override: $Script:SourceOverride"
            if (Test-Path $Script:SourceOverride) {
                New-Item -ItemType Directory -Path $repoPath | Out-Null
                Get-ChildItem -LiteralPath $Script:SourceOverride -Force | Where-Object { $_.Name -ne ".git" } | ForEach-Object {
                    $destination = Join-Path $repoPath $_.Name
                    if ($_.PSIsContainer) {
                        Copy-Item -LiteralPath $_.FullName -Destination $destination -Recurse -Force
                    } else {
                        Copy-Item -LiteralPath $_.FullName -Destination $repoPath -Force
                    }
                }
            } else {
                Write-Info "Cloning override repository..."
                & git clone $Script:SourceOverride $repoPath
                if ($LASTEXITCODE -ne 0) {
                    throw "git clone failed with exit code $LASTEXITCODE"
                }
            }
        } else {
            Write-Info "Cloning repository..."
            & git clone --depth 1 https://github.com/gastownhall/beads.git $repoPath
            if ($LASTEXITCODE -ne 0) {
                throw "git clone failed with exit code $LASTEXITCODE"
            }
        }

        Push-Location $repoPath
        try {
            Write-Info "Compiling bd.exe..."
            & go build -tags gms_pure_go -o bd.exe ./cmd/bd
            if ($LASTEXITCODE -ne 0) {
                throw "go build failed with exit code $LASTEXITCODE"
            }
        } finally {
            Pop-Location
        }

        $installDir = Join-Path $env:LOCALAPPDATA "Programs\bd"
        New-Item -ItemType Directory -Path $installDir -Force | Out-Null

        Copy-Item -Path (Join-Path $repoPath "bd.exe") -Destination (Join-Path $installDir "bd.exe") -Force
        Write-Success "bd installed to $installDir\bd.exe"

        # Create 'beads' alias
        Create-BeadsAlias -BinDir $installDir

        # Record where we installed the binary when building from source
        $Script:LastInstallPath = Join-Path $installDir "bd.exe"

        Ensure-DirOnPath -Dir $installDir
    } finally {
        Remove-Item -Path $tempRoot -Recurse -Force -ErrorAction SilentlyContinue
    }

    return $true
}

function Get-BdPathsInPath {
    $pathEntries = [Environment]::GetEnvironmentVariable("PATH", "Process").Split([IO.Path]::PathSeparator) | ForEach-Object { $_.Trim() } | Where-Object { $_ -ne "" }
    $found = @()
    foreach ($entry in $pathEntries) {
        try {
            $candidate = Join-Path $entry "bd.exe"
        } catch {
            continue
        }
        if (Test-Path $candidate) {
            try {
                $resolved = (Resolve-Path $candidate -ErrorAction SilentlyContinue).ProviderPath
            } catch {
                $resolved = $candidate
            }
            if (-not ($found -contains $resolved)) { $found += $resolved }
        }
    }
    return $found
}

function Warn-IfMultipleBd {
    $paths = Get-BdPathsInPath
    if ($paths.Count -le 1) { return }

    Write-WarningMsg "Multiple 'bd' executables found on your PATH. This can cause an older version to be executed instead of the one we installed."
    Write-Host "Found the following 'bd' executables (entries earlier in PATH take precedence):" -ForegroundColor Yellow
    $i = 0
    foreach ($p in $paths) {
        $i++
        $ver = $null
        try {
            $ver = & "$p" version 2>$null
            if ($LASTEXITCODE -ne 0) { $ver = $null }
        } catch { $ver = $null }
        if (-not $ver) { $ver = "<unknown version>" }
        Write-Host ("  {0}. {1}  -> {2}" -f $i, $p, $ver)
    }

    if ($Script:LastInstallPath) {
        Write-Host "`nWe installed to: $($Script:LastInstallPath)" -ForegroundColor Cyan
        $first = $paths[0]
        if ($first -ne $Script:LastInstallPath) {
            Write-WarningMsg "The 'bd' executable that appears first in your PATH is different from the one we installed. To make the newly installed 'bd' the one you get when running 'bd', either:"
            Write-Host "  - Remove the older $first from your PATH, or" -ForegroundColor Yellow
            Write-Host "  - Reorder your PATH so that $([System.IO.Path]::GetDirectoryName($Script:LastInstallPath)) appears before $([System.IO.Path]::GetDirectoryName($first))" -ForegroundColor Yellow
            Write-Host "After updating PATH, restart your shell and run 'bd version' to confirm." -ForegroundColor Yellow
        } else {
            Write-Host "The installed 'bd' is first in your PATH." -ForegroundColor Green
        }
    } else {
        Write-WarningMsg "We couldn't determine where we installed 'bd' during this run."
    }
}

function Verify-Install {
    Write-Info "Verifying installation..."
    # If there are multiple bd binaries on PATH, warn the user before running the verification
    try { Warn-IfMultipleBd } catch { }
    try {
        $versionOutput = & bd version 2>$null
        if ($LASTEXITCODE -ne 0) {
            Write-WarningMsg "bd version exited with code $LASTEXITCODE"
            return $false
        }
        Write-Success "bd is installed: $versionOutput"
        return $true
    } catch {
        Write-WarningMsg "bd is not on PATH yet. Add the install directory to PATH and re-open your shell."
        return $false
    }
}

$goSupport = Test-GoSupport

if ($goSupport.Present) {
    Write-Info "Detected Go: $($goSupport.RawVersion)"
} else {
    Write-WarningMsg "Go not found on PATH."
}

function Print-GoInstallInstructions {
    Write-Host "\nTo install Go (required: 1.24+), run one of the following depending on what you have installed:" -ForegroundColor Cyan

    $winget = Get-Command winget -ErrorAction SilentlyContinue
    $choco = Get-Command choco -ErrorAction SilentlyContinue
    $scoop = Get-Command scoop -ErrorAction SilentlyContinue

    if ($winget) {
        Write-Host "  winget install --exact --id GoLang.Go" -ForegroundColor Yellow
        Write-Host "  (run as an elevated/admin terminal if required)\n" -ForegroundColor Cyan
        return
    }

    if ($choco) {
        Write-Host "  choco install golang -y" -ForegroundColor Yellow
        Write-Host "  (requires an elevated/admin PowerShell)\n" -ForegroundColor Cyan
        return
    }

    if ($scoop) {
        Write-Host "  scoop install go" -ForegroundColor Yellow
        Write-Host "  (scoop installs to your user profile; no admin required)\n" -ForegroundColor Cyan
        return
    }

    Write-Host "  Download and run the official installer from:" -ForegroundColor Cyan
    Write-Host "    https://go.dev/dl/" -ForegroundColor Yellow
    Write-Host "\nAfter installing Go 1.24+, re-run this installer (the exact same command you used to invoke this script)." -ForegroundColor Cyan
}

$installed = $false

$installed = Install-FromRelease
if (-not $installed) {
    if ($goSupport.Present -and $goSupport.MeetsRequirement) {
        $installed = Install-WithGo
        if (-not $installed) {
            Write-WarningMsg "go install failed; attempting to build from source..."
            $installed = Install-FromSource
        }
    } elseif ($goSupport.Present -and -not $goSupport.MeetsRequirement) {
        Write-Err "Go 1.24 or newer is required (found: $($goSupport.RawVersion)). Please upgrade Go or use your package manager."
        Print-GoInstallInstructions
        exit 1
    } else {
        # No Go present - do not attempt to auto-download or auto-install Go.
        Write-Err "Go is not installed. bd requires Go 1.24+ to build from source."
        Print-GoInstallInstructions
        exit 1
    }
}

if ($installed) {
    Verify-Install | Out-Null
    Write-Success "Installation complete. You can use either 'bd' or 'beads' to run the command."
    Write-Host "Run 'bd quickstart' inside a repo to begin." -ForegroundColor Cyan
} else {
    Write-Err "Installation failed. Please install Go 1.24+ and try again."
    exit 1
}

