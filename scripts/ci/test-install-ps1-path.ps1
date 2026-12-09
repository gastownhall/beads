# Offline assertions for install.ps1's user-PATH handling (#8706, PR #8707).
#
# Windows only: it runs the installer's function definitions (loaded through
# the PowerShell parser, so install.ps1 must parse cleanly) against scratch
# keys under HKCU\Software - never the real HKCU\Environment\Path - through
# the -SubKey parameter Add-DirToUserPath / Ensure-DirOnPath take for exactly
# this purpose. Plain PowerShell assertions, not Pester (Windows PowerShell
# 5.1 ships Pester 3.4, PowerShell 7 ships 5.x): 5.1-compatible syntax only,
# under Set-StrictMode -Version Latest, like install.ps1 itself. Run it under
# both editions, and fail it if a run executes zero cases:
#
#   powershell.exe -NoProfile -ExecutionPolicy Bypass -File scripts\ci\test-install-ps1-path.ps1 -ExpectEdition Desktop
#   pwsh -NoProfile -File scripts/ci/test-install-ps1-path.ps1 -ExpectEdition Core
#
# Any failed case, a zero-case run, or a run under the wrong edition
# (-ExpectEdition vs $PSVersionTable.PSEdition) exits non-zero.

param(
    [Parameter(Mandatory = $true)]
    [ValidateSet("Desktop", "Core")]
    [string]$ExpectEdition
)

Set-StrictMode -Version Latest
$ErrorActionPreference = "Stop"

# === AC-7: the edition guard ================================================
# The caller names the edition it expects; running under the wrong one exits
# non-zero before any case executes.
if ($PSVersionTable.PSEdition -ne $ExpectEdition) {
    [Console]::Error.WriteLine("FAIL: -ExpectEdition $ExpectEdition, but this PowerShell $($PSVersionTable.PSVersion) is $($PSVersionTable.PSEdition).")
    exit 1
}

# === The output capture =====================================================
# Write-Host/Write-Warning are shadowed by functions (a function binds before
# the cmdlet of the same name), so every line the installer's helpers print
# lands in these lists instead of the console. This script's own progress
# lines go through [Console]::WriteLine, which no shadow touches.
$Script:CapturedLines = New-Object System.Collections.Generic.List[string]
$Script:CapturedWarnings = New-Object System.Collections.Generic.List[string]

function Write-Host {
    param(
        [Parameter(Position = 0)][object]$Object,
        [string]$ForegroundColor,
        [switch]$NoNewline,
        [object]$Separator
    )
    $Script:CapturedLines.Add([string]$Object)
}

function Write-Warning {
    param([Parameter(Position = 0)][AllowEmptyString()][string]$Message)
    $Script:CapturedWarnings.Add($Message)
}

# Install-FromRelease's network calls, shadowed so the release flow runs
# offline against local fixture files (the offline AC-5 case).
$Script:FakeZipPath = $null
$Script:FakeChecksumsPath = $null
$Script:FakeAssetName = ""

function Invoke-RestMethod {
    param(
        [Parameter(Mandatory = $true)][string]$Uri,
        [hashtable]$Headers
    )
    return [pscustomobject]@{
        tag_name = "v1.2.3"
        assets = @(
            [pscustomobject]@{ name = "checksums.txt"; browser_download_url = "file:///checksums-fixture" }
            [pscustomobject]@{ name = $Script:FakeAssetName; browser_download_url = "file:///zip-fixture" }
        )
    }
}

function Invoke-WebRequest {
    param(
        [Parameter(Mandatory = $true)][string]$Uri,
        [Parameter(Mandatory = $true)][string]$OutFile
    )
    if ($Uri -eq "file:///zip-fixture") {
        [void][System.IO.File]::Copy($Script:FakeZipPath, $OutFile, $true)
    } else {
        [void][System.IO.File]::Copy($Script:FakeChecksumsPath, $OutFile, $true)
    }
}

# === The case machinery =====================================================
$Script:CasesRun = 0
$Script:Failures = New-Object System.Collections.Generic.List[string]

function Run-Case {
    param(
        [Parameter(Mandatory = $true)][string]$Name,
        [Parameter(Mandatory = $true)][scriptblock]$Body
    )
    $Script:CasesRun++
    [Console]::Write(("{0,-58} " -f $Name))
    $Script:CapturedLines.Clear()
    $Script:CapturedWarnings.Clear()
    try {
        & $Body
        [Console]::WriteLine("PASS")
    } catch {
        $Script:Failures.Add($Name + ": " + $_.Exception.Message)
        [Console]::WriteLine("FAIL " + $_.Exception.Message)
    }
}

function Assert-True {
    param(
        [Parameter(Mandatory = $true)][bool]$Condition,
        [Parameter(Mandatory = $true)][string]$Message
    )
    if (-not $Condition) { throw $Message }
}

# A synthetic session PATH no case's directory is on; each case that calls
# Ensure-DirOnPath resets to it first so the session assertions start clean.
function Reset-SessionPath {
    $env:Path = "C:\Windows;C:\Windows\System32"
}

# === Scratch storage ========================================================
# One registry scratch root under HKCU\Software (created for the run, deleted
# in the cleanup at the end) and one scratch directory under the temp root.
# The installer functions take the -SubKey name relative to HKCU, so they
# point at these keys; the real HKCU\Environment\Path is never written by a
# case (the last case asserts that it did not change).
$Script:ScratchRoot = "Software\BeadsInstallPathTest"
$Script:ScratchDir = Join-Path ([System.IO.Path]::GetTempPath()) ("BeadsInstallPathTest-" + [guid]::NewGuid().ToString("N"))

function Open-ScratchKey {
    param(
        [Parameter(Mandatory = $true)][string]$Name,
        [bool]$Writable = $false
    )
    if ($Writable) {
        return [Microsoft.Win32.Registry]::CurrentUser.CreateSubKey($Script:ScratchRoot + "\" + $Name)
    }
    return [Microsoft.Win32.Registry]::CurrentUser.OpenSubKey($Script:ScratchRoot + "\" + $Name)
}

function Set-ScratchPathValue {
    param(
        [Parameter(Mandatory = $true)][string]$Name,
        [Parameter(Mandatory = $true)][AllowEmptyString()][string]$Raw,
        [string]$Kind = "ExpandString"
    )
    $key = Open-ScratchKey -Name $Name -Writable $true
    try {
        [void]$key.SetValue('Path', $Raw, [Microsoft.Win32.RegistryValueKind]$Kind)
    } finally {
        [void]$key.Close()
    }
}

function Remove-ScratchPathValue {
    param([Parameter(Mandatory = $true)][string]$Name)
    $key = Open-ScratchKey -Name $Name -Writable $true
    if ($null -eq $key) { return }
    try {
        if ($null -ne $key.GetValue('Path', $null)) {
            $key.DeleteValue('Path')
        }
    } finally {
        [void]$key.Close()
    }
}

function Get-ScratchPathRaw {
    param([Parameter(Mandatory = $true)][string]$Name)
    $key = Open-ScratchKey -Name $Name -Writable $false
    if ($null -eq $key) { return $null }
    try {
        return $key.GetValue('Path', $null, [Microsoft.Win32.RegistryValueOptions]::DoNotExpandEnvironmentNames)
    } finally {
        [void]$key.Close()
    }
}

function Get-ScratchPathKind {
    param([Parameter(Mandatory = $true)][string]$Name)
    $key = Open-ScratchKey -Name $Name -Writable $false
    if ($null -eq $key) { return $null }
    try {
        return $key.GetValueKind('Path')
    } finally {
        [void]$key.Close()
    }
}

# The real user PATH value, raw and unexpanded, with its kind, for the
# untouched assertion in the last case.
function Get-RealUserPathRaw {
    $key = [Microsoft.Win32.Registry]::CurrentUser.OpenSubKey("Environment")
    if ($null -eq $key) { return $null }
    try {
        return [string]$key.GetValue('Path', $null, [Microsoft.Win32.RegistryValueOptions]::DoNotExpandEnvironmentNames)
    } finally {
        [void]$key.Close()
    }
}

function Get-RealUserPathKind {
    $key = [Microsoft.Win32.Registry]::CurrentUser.OpenSubKey("Environment")
    if ($null -eq $key) { return $null }
    try {
        if ($null -ne $key.GetValue('Path', $null)) {
            return $key.GetValueKind('Path')
        }
        return $null
    } finally {
        [void]$key.Close()
    }
}

# === Load the installer's functions =========================================
# Only the function definitions, through the parser: install.ps1's top-level
# flow (the actual install) must not run. Install-FromRelease's PATH step is
# pointed at the scratch key by the munge below - the -SubKey parameter exists
# for exactly that.
# Top-level statements, not a loader function's body or a bare scriptblock
# (which PowerShell would never run): the definitions must land in the script
# scope, where the shadows above see their calls.
$repoRoot = (Get-Item (Join-Path $PSScriptRoot "..\..")).FullName
$Script:InstallPs1 = Join-Path $repoRoot "install.ps1"
$Script:FromReleaseMunged = $false

$Script:SavedPath = $env:Path
$Script:SavedLocalAppData = $env:LOCALAPPDATA
$Script:SavedUserPathRaw = Get-RealUserPathRaw
$Script:SavedUserPathKind = Get-RealUserPathKind

$parseTokens = $null
$parseErrors = $null
$parseAst = [System.Management.Automation.Language.Parser]::ParseFile($Script:InstallPs1, [ref]$parseTokens, [ref]$parseErrors)
if ($null -ne $parseErrors -and $parseErrors.Count -gt 0) {
    [Console]::Error.WriteLine("FAIL: install.ps1 does not parse: " + $parseErrors[0].Message)
    exit 1
}
$defs = $parseAst.FindAll({ param($node) $node -is [System.Management.Automation.Language.FunctionDefinitionAst] }, $true)
if ($null -eq $defs -or $defs.Count -eq 0) {
    [Console]::Error.WriteLine("FAIL: install.ps1 defines no functions")
    exit 1
}
foreach ($def in $defs) {
    $text = $def.Extent.Text
    if ($def.Name -eq "Install-FromRelease") {
        if (-not $text.Contains('Ensure-DirOnPath -Dir $installDir')) {
            [Console]::Error.WriteLine("FAIL: Install-FromRelease does not call Ensure-DirOnPath -Dir `$installDir; the scratch redirect cannot be applied")
            exit 1
        }
        $text = $text.Replace('Ensure-DirOnPath -Dir $installDir', 'Ensure-DirOnPath -Dir $installDir -SubKey "' + $Script:ScratchRoot + '\OfflineRelease"')
        $Script:FromReleaseMunged = $true
    }
    # Dot-source the definition text so every function lands in this script's
    # scope, where the shadows above see their calls.
    . ([System.Management.Automation.ScriptBlock]::Create($text))
}

# Nothing is created until the installer's functions are loaded and its PATH
# step is confirmed redirectable: a load failure above exits with no scratch
# key, no scratch directory, and no environment variable touched.
[void][Microsoft.Win32.Registry]::CurrentUser.CreateSubKey($Script:ScratchRoot).Close()
New-Item -ItemType Directory -Path $Script:ScratchDir | Out-Null

# === AC-1: the stored value is the old raw value + ";<dir>" ==================
Run-Case "AC-1 append keeps the value and its kind" {
    $dir = "C:\Tests\Bd"
    $raw = "C:\long\prefix" + ("x" * 4000) + ";C:\keep;%OTHER%\sys"
    Set-ScratchPathValue -Name "C1" -Raw $raw -Kind String
    $Script:NoModifyPath = $false
    Reset-SessionPath
    Ensure-DirOnPath -Dir $dir -SubKey ($Script:ScratchRoot + "\C1")
    Assert-True ((Get-ScratchPathRaw -Name "C1") -ceq ($raw + ";" + $dir)) ("the stored value is not old raw + `";<dir>`": " + (Get-ScratchPathRaw -Name "C1"))
    Assert-True ((Get-ScratchPathKind -Name "C1") -eq [Microsoft.Win32.RegistryValueKind]::String) "the value kind changed"
    Assert-True ((Get-ScratchPathRaw -Name "C1").Contains("%OTHER%\sys")) "%VAR% references were expanded"
}

Run-Case "AC-1 a trailing ';' is not doubled" {
    $dir = "C:\Tests\Bd"
    Set-ScratchPathValue -Name "C2" -Raw "C:\a;" -Kind ExpandString
    $Script:NoModifyPath = $false
    Reset-SessionPath
    Ensure-DirOnPath -Dir $dir -SubKey ($Script:ScratchRoot + "\C2")
    Assert-True ((Get-ScratchPathRaw -Name "C2") -ceq ("C:\a;" + $dir)) ("the stored value is not C:\a; + <dir>: " + (Get-ScratchPathRaw -Name "C2"))
    Assert-True ((Get-ScratchPathKind -Name "C2") -eq [Microsoft.Win32.RegistryValueKind]::ExpandString) "the value kind changed"
}

Run-Case "AC-1 an absent value becomes just the dir as REG_EXPAND_SZ" {
    $dir = "C:\Tests\Bd"
    [void](Open-ScratchKey -Name "C3" -Writable $true).Close()
    Remove-ScratchPathValue -Name "C3"
    $Script:NoModifyPath = $false
    Reset-SessionPath
    Ensure-DirOnPath -Dir $dir -SubKey ($Script:ScratchRoot + "\C3")
    Assert-True ((Get-ScratchPathRaw -Name "C3") -ceq $dir) ("the stored value is not just the dir: " + (Get-ScratchPathRaw -Name "C3"))
    Assert-True ((Get-ScratchPathKind -Name "C3") -eq [Microsoft.Win32.RegistryValueKind]::ExpandString) "the value kind is not ExpandString"
}

# === AC-2: the session PATH and the broadcast ================================
Run-Case "AC-2 the session PATH ends with the dir exactly once" {
    $dir = "C:\Tests\Bd"
    Set-ScratchPathValue -Name "C4" -Raw "C:\u" -Kind String
    $Script:NoModifyPath = $false
    Reset-SessionPath
    Ensure-DirOnPath -Dir $dir -SubKey ($Script:ScratchRoot + "\C4")
    $count = 0
    foreach ($entry in $env:Path -split ';') {
        if ((ConvertTo-ComparablePath -Value $entry) -ceq (ConvertTo-ComparablePath -Value $dir)) { $count++ }
    }
    Assert-True ($count -eq 1) ("the dir appears " + $count + " times in the session PATH")
    Assert-True ($env:Path.EndsWith($dir)) "the session PATH does not end with the dir"
    Assert-True ($null -eq [Environment]::GetEnvironmentVariable('BEADS_INSTALL_PATH_REFRESH', 'User')) "BEADS_INSTALL_PATH_REFRESH was left in the user environment"
}

Run-Case "AC-2 a session PATH that already has the dir is not extended" {
    $dir = "C:\Tests\Bd"
    Set-ScratchPathValue -Name "C5" -Raw "C:\u" -Kind String
    $Script:NoModifyPath = $false
    $env:Path = "C:\Windows;c:\tests\bd"
    Ensure-DirOnPath -Dir $dir -SubKey ($Script:ScratchRoot + "\C5")
    Assert-True ($env:Path -ceq "C:\Windows;c:\tests\bd") "the session PATH changed though the dir was already on it"
    Assert-True ((Get-ScratchPathRaw -Name "C5") -ceq ("C:\u;" + $dir)) "the registry value did not gain the dir"
    Assert-True ($null -eq [Environment]::GetEnvironmentVariable('BEADS_INSTALL_PATH_REFRESH', 'User')) "BEADS_INSTALL_PATH_REFRESH was left in the user environment"
}

# === AC-3: an entry that names the dir counts; anything else does not ========
Run-Case "AC-3 an already-present dir leaves the value byte-identical" {
    $dir = "C:\Tests\Bd"
    $raw = 'C:\tests\bd\;' + '%TESTDIR%\bd' + '"C:\TESTS\BD";C:\other'
    Set-ScratchPathValue -Name "C6" -Raw $raw -Kind ExpandString
    $Script:NoModifyPath = $false
    $env:Path = "C:\Windows;C:\tests\bd"
    $env:TESTDIR = "C:\Tests"
    Ensure-DirOnPath -Dir $dir -SubKey ($Script:ScratchRoot + "\C6")
    Assert-True ((Get-ScratchPathRaw -Name "C6") -ceq $raw) "the raw registry value changed"
    Assert-True ((Get-ScratchPathKind -Name "C6") -eq [Microsoft.Win32.RegistryValueKind]::ExpandString) "the value kind changed"
    Assert-True ($env:Path -ceq "C:\Windows;C:\tests\bd") "the session PATH changed though the dir was already on it"
    Remove-Item Env:TESTDIR
}

Run-Case "AC-3 a prefix-only or relative entry does not count as present" {
    $dir = "C:\Tests\Bd"
    $raw = 'C:\Tests\bdx;.'
    Set-ScratchPathValue -Name "C7" -Raw $raw -Kind String
    $Script:NoModifyPath = $false
    Reset-SessionPath
    Ensure-DirOnPath -Dir $dir -SubKey ($Script:ScratchRoot + "\C7")
    Assert-True ((Get-ScratchPathRaw -Name "C7") -ceq ($raw + ";" + $dir)) ("the dir was not appended; the entries counted as present: " + (Get-ScratchPathRaw -Name "C7"))
    Assert-True ($env:Path.EndsWith(";" + $dir)) "the session PATH did not get the dir"
}

# === AC-4: the opt-out ========================================================
Run-Case "AC-4 the opt-out changes nothing and prints the command" {
    $dir = "C:\Tests\Bd'd"
    $raw = 'C:\keep\this;%OTHER%\sys;'
    Set-ScratchPathValue -Name "C8" -Raw $raw -Kind ExpandString
    $Script:NoModifyPath = $true
    Reset-SessionPath
    $beforePath = $env:Path
    Ensure-DirOnPath -Dir $dir -SubKey ($Script:ScratchRoot + "\C8")
    Assert-True ((Get-ScratchPathRaw -Name "C8") -ceq $raw) "the registry value changed under the opt-out"
    Assert-True ((Get-ScratchPathKind -Name "C8") -eq [Microsoft.Win32.RegistryValueKind]::ExpandString) "the value kind changed under the opt-out"
    Assert-True ($env:Path -ceq $beforePath) "the session PATH changed under the opt-out"
    $output = ((@($Script:CapturedLines) + @($Script:CapturedWarnings)) -join "`n")
    Assert-True ($output.Contains($dir)) "the output does not name the directory"
    Assert-True ($output.Contains("Bd''d")) "the directory is not single-quoted with ' doubled"
    Assert-True ($output.Contains("Set-ItemProperty -Path HKCU:\Environment -Name Path -Type ExpandString")) "the output does not print the Set-ItemProperty command"
    Assert-True (-not ($output -match '(?i)setx\s+PATH')) "the output mentions the setx advice"

    # The printed command, run against a scratch copy of the value, keeps
    # every existing entry's text (including %VAR%) and adds the dir last.
    $command = $null
    foreach ($line in $Script:CapturedLines) {
        if ($line.TrimStart().StartsWith("Set-ItemProperty -Path HKCU:\Environment")) { $command = $line.Trim() }
    }
    Assert-True ($null -ne $command) "no Set-ItemProperty line was captured"
    Set-ScratchPathValue -Name "C8run" -Raw $raw -Kind ExpandString
    $command = $command.Replace("HKCU:\Environment", ("HKCU:\" + $Script:ScratchRoot + "\C8run"))
    Invoke-Expression $command
    Assert-True ((Get-ScratchPathRaw -Name "C8run") -ceq ('C:\keep\this;%OTHER%\sys;' + $dir)) ("the scratch copy did not gain the dir as its last entry: " + (Get-ScratchPathRaw -Name "C8run"))
    Assert-True ((Get-ScratchPathKind -Name "C8run") -eq [Microsoft.Win32.RegistryValueKind]::ExpandString) "the scratch copy kind changed"
}

# === AC-5: a PATH step that cannot succeed never fails the install ==========
Run-Case "AC-5 a non-string Path value never blocks the install" {
    $dir = "C:\Tests\Bd"
    $key = Open-ScratchKey -Name "C9" -Writable $true
    try {
        [void]$key.SetValue('Path', 42, [Microsoft.Win32.RegistryValueKind]::DWord)
    } finally {
        [void]$key.Close()
    }
    $Script:NoModifyPath = $false
    Reset-SessionPath
    Ensure-DirOnPath -Dir $dir -SubKey ($Script:ScratchRoot + "\C9")
    Assert-True ((Get-ScratchPathRaw -Name "C9") -eq 42) "the stored value changed"
    Assert-True ((Get-ScratchPathKind -Name "C9") -eq [Microsoft.Win32.RegistryValueKind]::DWord) "the stored kind changed"
    $output = ((@($Script:CapturedLines) + @($Script:CapturedWarnings)) -join "`n")
    Assert-True ($output.Contains("refusing to overwrite")) ("no reason in the warnings: " + $output)
    Assert-True ($output.Contains("Set-ItemProperty -Path HKCU:\Environment -Name Path -Type ExpandString")) "no manual command was printed"
    Assert-True ($env:Path.EndsWith(";" + $dir)) "the session PATH did not get the dir"
}

Run-Case "AC-5 a failing registry write never blocks the install" {
    $dir = "C:\Tests\Bd"
    # A key name component beyond the registry's 255-character limit: opening
    # (and so writing) it throws, which is what the installer sees when the
    # write cannot happen at all.
    $badSubKey = $Script:ScratchRoot + "\" + ("X" * 300)
    $Script:NoModifyPath = $false
    Reset-SessionPath
    Ensure-DirOnPath -Dir $dir -SubKey $badSubKey
    $output = ((@($Script:CapturedLines) + @($Script:CapturedWarnings)) -join "`n")
    Assert-True ($output.Contains("Could not add $dir to your user PATH")) ("no warning for the failing write: " + $output)
    Assert-True ($output.Contains("Set-ItemProperty -Path HKCU:\Environment -Name Path -Type ExpandString")) "no manual command was printed"
    Assert-True ($env:Path.EndsWith(";" + $dir)) "the session PATH did not get the dir"
}

Run-Case "AC-5 a directory with ';' is added nowhere" {
    $bad = "C:\two;entries"
    Set-ScratchPathValue -Name "C11" -Raw "C:\u" -Kind String
    $Script:NoModifyPath = $false
    Reset-SessionPath
    $before = $env:Path
    Ensure-DirOnPath -Dir $bad -SubKey ($Script:ScratchRoot + "\C11")
    Assert-True ((Get-ScratchPathRaw -Name "C11") -ceq "C:\u") "the registry value changed"
    Assert-True ($env:Path -ceq $before) "the session PATH gained the ';' directory"
    $output = ((@($Script:CapturedLines) + @($Script:CapturedWarnings)) -join "`n")
    Assert-True ($output.Contains("not a single directory")) "no reason in the warnings"
    Assert-True ($output.Contains("Set-ItemProperty -Path HKCU:\Environment -Name Path -Type ExpandString")) "no manual command was printed"
}

Run-Case "AC-5 a full release install survives a failing PATH write" {
    $Script:NoModifyPath = $false
    Assert-True ($Script:FromReleaseMunged) "Install-FromRelease's PATH step was not redirected to the scratch key"

    # The PATH step will refuse to write: a DWORD where Path should be.
    $key = Open-ScratchKey -Name "OfflineRelease" -Writable $true
    try {
        [void]$key.SetValue('Path', 42, [Microsoft.Win32.RegistryValueKind]::DWord)
    } finally {
        [void]$key.Close()
    }

    # The release fixture: a local zip holding a bd.exe, with the checksums
    # line that names it.
    $fixtureDir = Join-Path $Script:ScratchDir "zip"
    New-Item -ItemType Directory -Path $fixtureDir | Out-Null
    Set-Content -Path (Join-Path $fixtureDir "bd.exe") -Value "offline fixture"
    $zipPath = Join-Path $Script:ScratchDir "fixture.zip"
    Compress-Archive -Path (Join-Path $fixtureDir "bd.exe") -DestinationPath $zipPath
    $zipHash = (Get-FileHash -Path $zipPath -Algorithm SHA256).Hash.ToLowerInvariant()
    $Script:FakeAssetName = "beads_1.2.3_windows_" + (Get-WindowsArch) + ".zip"
    $checksumsPath = Join-Path $Script:ScratchDir "checksums.txt"
    Set-Content -Path $checksumsPath -Value ($zipHash + " " + $Script:FakeAssetName)
    $Script:FakeZipPath = $zipPath
    $Script:FakeChecksumsPath = $checksumsPath

    $env:LOCALAPPDATA = Join-Path $Script:ScratchDir "localappdata"
    $installDir = Join-Path $env:LOCALAPPDATA "Programs\bd"
    Reset-SessionPath

    $result = Install-FromRelease
    Assert-True ($result) "Install-FromRelease returned false: the PATH step failed the install"
    Assert-True ((Get-ScratchPathRaw -Name "OfflineRelease") -eq 42) "the scratch Path value changed"
    Assert-True ((Get-ScratchPathKind -Name "OfflineRelease") -eq [Microsoft.Win32.RegistryValueKind]::DWord) "the scratch Path kind changed"
    Assert-True (Test-Path (Join-Path $installDir "bd.exe")) "bd.exe was not installed"
    Assert-True ($env:Path.EndsWith(";" + $installDir)) "the session PATH did not get the install dir"
    $output = ((@($Script:CapturedLines) + @($Script:CapturedWarnings)) -join "`n")
    Assert-True ($output.Contains("refusing to overwrite")) "no reason in the warnings"
    Assert-True ($output.Contains("Set-ItemProperty -Path HKCU:\Environment -Name Path -Type ExpandString")) "no manual command was printed"
}

# === The safety net ==========================================================
Run-Case "the real HKCU\Environment Path value never changed" {
    Assert-True ((Get-RealUserPathRaw) -ceq $Script:SavedUserPathRaw) "the real user PATH value changed during the run"
    Assert-True ((Get-RealUserPathKind) -eq $Script:SavedUserPathKind) "the real user PATH value kind changed during the run"
    Assert-True ($null -eq [Environment]::GetEnvironmentVariable('BEADS_INSTALL_PATH_REFRESH', 'User')) "BEADS_INSTALL_PATH_REFRESH was left in the user environment"
}

# === Cleanup and summary ====================================================
$Script:CleanupError = $null
try {
    $env:Path = $Script:SavedPath
    $env:LOCALAPPDATA = $Script:SavedLocalAppData
    [void][Microsoft.Win32.Registry]::CurrentUser.DeleteSubKeyTree($Script:ScratchRoot)
    if (Test-Path $Script:ScratchDir) {
        Remove-Item -LiteralPath $Script:ScratchDir -Recurse -Force -ErrorAction SilentlyContinue
    }
} catch {
    $Script:CleanupError = $_.Exception.Message
}

# A run that executed zero cases is not a pass, and neither is the wrong
# edition (checked above, before any case ran).
if ($Script:CasesRun -eq 0) {
    [Console]::Error.WriteLine("FAIL: no cases ran")
    exit 1
}
if ($null -ne $Script:CleanupError) {
    [Console]::Error.WriteLine("FAIL: cleanup failed: " + $Script:CleanupError)
    exit 1
}
if ($Script:Failures.Count -gt 0) {
    [Console]::Error.WriteLine("FAIL: " + $Script:Failures.Count + " of " + $Script:CasesRun + " case(s) failed:")
    foreach ($failure in $Script:Failures) {
        [Console]::Error.WriteLine("  " + $failure)
    }
    exit 1
}
[Console]::WriteLine("PASS: " + $Script:CasesRun + " case(s) under PowerShell $($PSVersionTable.PSEdition) $($PSVersionTable.PSVersion)")
exit 0