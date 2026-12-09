# Beads (bd) Windows installer
# Usage:
#   irm https://raw.githubusercontent.com/gastownhall/beads/main/install.ps1 | iex

Set-StrictMode -Version Latest
$ErrorActionPreference = "Stop"

$Script:SkipGoInstall = $env:BEADS_INSTALL_SKIP_GOINSTALL -eq "1"
$Script:SourceOverride = $env:BEADS_INSTALL_SOURCE
# BEADS_INSTALL_NO_MODIFY_PATH=1 keeps the installer from touching PATH at
# all: it then only prints the command to run by hand (Ensure-DirOnPath).
$Script:NoModifyPath = $env:BEADS_INSTALL_NO_MODIFY_PATH -eq "1"

function Write-Info($Message)    { Write-Host "==> $Message" -ForegroundColor Cyan }
function Write-Success($Message) { Write-Host "==> $Message" -ForegroundColor Green }
function Write-WarningMsg($Message) { Write-Warning $Message }
function Write-Err($Message)     { Write-Host "Error: $Message" -ForegroundColor Red }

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

# --- The user PATH ------------------------------------------------------------
#
# bd must be on PATH twice: for the rest of this session ($env:Path) and for
# future terminals (the raw user PATH value). The old installer told users
# to append the merged PATH with `setx`, which corrupts the user PATH twice:
# setx stores at most 1024 characters, so the appended bd directory was
# silently dropped on most machines, and it wrote the merged machine+user
# PATH back into the user PATH, duplicating every system entry and freezing
# %VAR% references to their expanded text. Ensure-DirOnPath below edits the
# user PATH value itself, preserving %VAR% references and the value kind;
# #8706 has the story.

# ConvertTo-ComparablePath normalizes one PATH entry for comparison: trim,
# strip one pair of surrounding double quotes, expand %VAR% references,
# convert forward slashes to backslashes, and drop one trailing backslash
# unless the entry is a drive root (C:\). Returns "" for an empty entry.
# Relative entries stay relative, so they never match an absolute directory;
# the worst a wrong answer can do is leave a duplicate entry on PATH.
function ConvertTo-ComparablePath {
    param([string]$Value)

    $v = $Value.Trim()
    if ($v.Length -ge 2 -and $v.StartsWith('"') -and $v.EndsWith('"')) {
        $v = $v.Substring(1, $v.Length - 2)
    }
    if ($v.Length -eq 0) { return "" }
    $v = [Environment]::ExpandEnvironmentVariables($v)
    $v = $v.Replace('/', '\')
    if ($v.Length -gt 3 -and $v.EndsWith('\')) {
        $v = $v.Substring(0, $v.Length - 1)
    }
    return $v
}

# Test-PathListContainsDir reports whether a ;-separated PATH list contains an
# entry that names $Dir. Entries are normalized (ConvertTo-ComparablePath)
# and compared case-insensitively, so a different case, a trailing backslash,
# surrounding double quotes or a %VAR% spelling all count as present, while a
# prefix of the directory or a relative entry never does. A null or empty
# list contains nothing.
function Test-PathListContainsDir {
    param(
        [string]$PathList,
        [Parameter(Mandatory)][AllowEmptyString()][string]$Dir
    )

    if ([string]::IsNullOrEmpty($PathList)) { return $false }
    $want = ConvertTo-ComparablePath -Value $Dir
    if ($want -eq "") { return $false }
    foreach ($entry in $PathList -split ';') {
        $have = ConvertTo-ComparablePath -Value $entry
        if ($have -ne "" -and [string]::Equals($have, $want, [System.StringComparison]::OrdinalIgnoreCase)) {
            return $true
        }
    }
    return $false
}

# Join-PathListEntry appends $Dir to the ;-separated PATH list: an empty list
# becomes just $Dir, a list ending in ';' gets $Dir without another ';', and
# any other list becomes list + ';' + $Dir. The raw registry value and the
# process PATH are both extended through it, so each only ever gains the
# appended directory.
function Join-PathListEntry {
    param(
        [Parameter(Mandatory)][AllowEmptyString()][string]$PathList,
        [Parameter(Mandatory)][string]$Dir
    )

    if ($PathList -eq "") { return $Dir }
    if ($PathList.EndsWith(';')) { return $PathList + $Dir }
    return $PathList + ';' + $Dir
}

# Add-DirToUserPath appends $Dir to the raw Path value under HKCU\<SubKey>: the
# value is read with DoNotExpandEnvironmentNames so %VAR% references stay
# unexpanded, the value kind is kept (an existing String or ExpandString; any
# other kind is refused, and an absent value is created as ExpandString),
# nothing is ever truncated however long the value is, and a second call for
# a directory that is already present does nothing. It returns $true after
# writing and $false when $Dir is already present. After a write it triggers
# .NET's WM_SETTINGCHANGE broadcast (every user-targeted SetEnvironmentVariable
# sends one) through a throwaway user variable that is deleted again, so new
# terminals see the PATH without signing out and no BEADS_INSTALL_PATH_REFRESH
# value is left behind. Throws when the value cannot be read or written; the
# caller catches. -SubKey exists so the offline test
# (scripts/ci/test-install-ps1-path.ps1) can point this at a scratch key under
# HKCU\Software instead of the real user environment.
function Add-DirToUserPath {
    param(
        [Parameter(Mandatory)][string]$Dir,
        [string]$SubKey = "Environment"
    )

    $key = [Microsoft.Win32.Registry]::CurrentUser.CreateSubKey($SubKey)
    try {
        $raw = $key.GetValue('Path', $null, [Microsoft.Win32.RegistryValueOptions]::DoNotExpandEnvironmentNames)
        if ($null -ne $raw) {
            $kind = $key.GetValueKind('Path')
            if ($kind -ne [Microsoft.Win32.RegistryValueKind]::String -and $kind -ne [Microsoft.Win32.RegistryValueKind]::ExpandString) {
                throw "The Path value under HKCU\$SubKey has kind $kind; refusing to overwrite it"
            }
            $rawText = [string]$raw
            if (Test-PathListContainsDir -PathList $rawText -Dir $Dir) {
                return $false
            }
            $newKind = $kind
        } else {
            $rawText = ""
            $newKind = [Microsoft.Win32.RegistryValueKind]::ExpandString
        }

        [void]$key.SetValue('Path', (Join-PathListEntry -PathList $rawText -Dir $Dir), $newKind)

        try {
            [void][Environment]::SetEnvironmentVariable('BEADS_INSTALL_PATH_REFRESH', '1', 'User')
            [void][Environment]::SetEnvironmentVariable('BEADS_INSTALL_PATH_REFRESH', [System.Runtime.InteropServices.NullString]::Value, 'User')
        } catch {
            # The PATH is already written; the broadcast only decides whether
            # new terminals see it without a sign-out.
            Write-WarningMsg "Could not broadcast the PATH change ($_); new terminals may need a sign-out."
        }

        return $true
    } finally {
        [void]$key.Close()
    }
}

# Write-ManualPathCommand prints the command that adds $Dir to the user PATH
# by hand: it appends only $Dir (as the last entry) to the raw value, keeps
# %VAR% references and the REG_EXPAND_SZ kind, and never touches the machine
# PATH. Run the printed line in PowerShell, then open a new terminal.
function Write-ManualPathCommand {
    param([Parameter(Mandatory)][string]$Dir)

    $dirQuoted = "'" + $Dir.Replace("'", "''") + "'"
    Write-Host "Run this to add $dirQuoted to your user PATH:" -ForegroundColor Yellow
    Write-Host "  Set-ItemProperty -Path HKCU:\Environment -Name Path -Type ExpandString -Value ((Get-Item HKCU:\Environment).GetValue('Path', '', 'DoNotExpandEnvironmentNames').TrimEnd(';') + ';' + $dirQuoted)" -ForegroundColor Yellow
    Write-Host "then open a new terminal." -ForegroundColor Yellow
}

# Ensure-DirOnPath makes sure $Dir is on PATH twice: for the rest of this
# session ($env:Path gains the directory, so Verify-Install and the user's
# shell find bd right now) and for future terminals (the raw user PATH value
# under HKCU\<SubKey> gains it as the last entry, %VAR% references and value
# kind kept). It replaces the per-installer checks that printed the setx
# advice. It never throws: every failure becomes a warning plus the
# Write-ManualPathCommand line, so an install that already put bd.exe in
# place still succeeds. BEADS_INSTALL_NO_MODIFY_PATH=1 keeps the PATH
# untouched: only the manual command is printed then. -SubKey exists so the
# offline test (scripts/ci/test-install-ps1-path.ps1) can point this at a
# scratch key under HKCU\Software.
function Ensure-DirOnPath {
    param(
        [Parameter(Mandatory)][string]$Dir,
        [string]$SubKey = "Environment"
    )

    try {
        # A directory that is empty, or contains ';' (a multi-entry
        # `go env GOPATH`), or a double quote, cannot be a PATH entry: add it
        # nowhere, and warn.
        if ($Dir.Trim() -eq "") {
            Write-WarningMsg "No install directory to add to PATH."
            return
        }
        if ($Dir.Trim().Contains(';') -or $Dir.Trim().Contains('"')) {
            Write-WarningMsg "'$Dir' is not a single directory; not adding it to PATH."
            Write-ManualPathCommand -Dir $Dir
            return
        }

        # Two separate checks: whether new terminals will find bd (the raw
        # user PATH value, or the machine PATH) and whether this session will
        # ($env:Path, the merged process PATH that the rest of the install
        # verifies against).
        $inSession = Test-PathListContainsDir -PathList $env:Path -Dir $Dir
        $persisted = Test-PathListContainsDir -PathList ([Environment]::GetEnvironmentVariable('Path', 'User')) -Dir $Dir
        if (-not $persisted) {
            $persisted = Test-PathListContainsDir -PathList ([Environment]::GetEnvironmentVariable('Path', 'Machine')) -Dir $Dir
        }

        if ($Script:NoModifyPath) {
            # Opted out: change neither the registry nor the session PATH.
            if (-not $persisted) {
                Write-WarningMsg "$Dir is not on your PATH yet."
                Write-ManualPathCommand -Dir $Dir
            } elseif (-not $inSession) {
                Write-Info "$Dir is on your PATH for new terminals; open a new terminal to use it in this shell."
            }
            return
        }

        if (-not $persisted) {
            $added = $false
            try {
                $added = Add-DirToUserPath -Dir $Dir -SubKey $SubKey
            } catch {
                Write-WarningMsg "Could not add $Dir to your user PATH: $_"
                Write-ManualPathCommand -Dir $Dir
            }
            if ($added) {
                Write-Success "Added $Dir to your user PATH; new terminals will find bd."
            }
        }

        # Even when the registry write failed, the session PATH gets the
        # directory so Verify-Install finds bd right now.
        if (-not $inSession) {
            $env:Path = Join-PathListEntry -PathList $env:Path -Dir $Dir
        }
    } catch {
        # A PATH problem must never fail an install that already succeeded:
        # report what happened and give the command to run by hand.
        Write-WarningMsg "Could not put $Dir on PATH: $_"
        Write-ManualPathCommand -Dir $Dir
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
    }

    Ensure-DirOnPath -Dir $binDir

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

