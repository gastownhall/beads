# Behavior tests for install.ps1's PATH handling (#8706): Ensure-DirOnPath
# and its helpers. Windows only. Run it under both editions:
#
#   powershell.exe -NoProfile -File scripts/ci/test-install-ps1-path.ps1 -ExpectEdition Desktop
#   pwsh -NoProfile -File scripts/ci/test-install-ps1-path.ps1 -ExpectEdition Core
#
# CI runs both (adding -NonInteractive) in pr.yml's pr-preflight-platforms
# Windows leg, pinned by TestPRPreflightPlatformsExercisesInstallPS1PathOnWindows.
#
# Every case counts calls to Send-EnvironmentChange (the WM_SETTINGCHANGE
# broadcast) through a shadowing function, so a missing or extra broadcast
# fails; cases marked -RealBroadcast also run the real one, which sets and
# deletes BEADS_INSTALL_PATH_REFRESH in the real HKCU\Environment and
# notifies running programs, as the installer does.
#
# It loads only install.ps1's top-level function definitions, so the
# installer never runs and nothing is downloaded or installed. Each case gets
# its own scratch key, HKCU\Software\beads-install-ps1-test\<guid>, which
# stands in for HKCU\Environment and is removed afterwards; $env:Path is
# restored after every case. A plain assertion script, not Pester: Windows
# PowerShell 5.1 ships Pester 3.4 and PowerShell 7 Pester 5.
#
# It prints one PASS/FAIL line per case and exits non-zero on any failure,
# when no case ran, off Windows, or when -ExpectEdition names another
# edition than the one running it (so a CI step cannot test the wrong shell).
param(
    [ValidateSet("Desktop", "Core")][string]$ExpectEdition,
    [string]$InstallScript
)

Set-StrictMode -Version Latest
$ErrorActionPreference = "Stop"

# PSEdition is absent before 5.1, which only Desktop shipped. Not
# $IsWindows: 5.1 does not define it, and reading it there fails under
# StrictMode.
$edition = "Desktop"
if ($PSVersionTable.ContainsKey("PSEdition")) { $edition = [string]$PSVersionTable["PSEdition"] }
Write-Host "PSEdition: $edition, PSVersion: $($PSVersionTable["PSVersion"])"
if ($ExpectEdition -and $edition -ne $ExpectEdition) {
    Write-Host "FAIL: expected PSEdition $ExpectEdition, running $edition"
    exit 1
}
if ([Environment]::OSVersion.Platform -ne [PlatformID]::Win32NT) {
    Write-Host "FAIL: install.ps1's PATH handling needs the Windows registry; this is $([Environment]::OSVersion.Platform)"
    exit 1
}

if (-not $InstallScript) {
    $InstallScript = Join-Path $PSScriptRoot "..\..\install.ps1"
}
$InstallScript = (Resolve-Path -LiteralPath $InstallScript).ProviderPath

$tokens = $null
$parseErrors = $null
$ast = [System.Management.Automation.Language.Parser]::ParseFile($InstallScript, [ref]$tokens, [ref]$parseErrors)
if ($parseErrors -and $parseErrors.Count -gt 0) {
    foreach ($e in $parseErrors) {
        Write-Host "FAIL: parse ${InstallScript}:$($e.Extent.StartLineNumber): $($e.Message)"
    }
    exit 1
}

# Define install.ps1's functions here, in the script scope, so their
# $Script: variables are this script's.
$Script:NoModifyPath = $false
$Script:SkipGoInstall = $false
foreach ($statement in $ast.EndBlock.Statements) {
    if ($statement -is [System.Management.Automation.Language.FunctionDefinitionAst]) {
        . ([scriptblock]::Create($statement.Extent.Text))
    }
}

$Script:Passed = 0
$Script:Failed = 0
$ScratchRoot = "Software\beads-install-ps1-test"

# Count broadcasts: a shadowing Send-EnvironmentChange, defined in
# Invoke-Case's scope, is found first by every function the case calls.
$Script:RealSendEnvironmentChange = ${function:Send-EnvironmentChange}
$Script:Broadcasts = 0
$Script:CallRealBroadcast = $false

function Invoke-Case {
    param(
        [Parameter(Mandatory)][string]$Name,
        [Parameter(Mandatory)][scriptblock]$Body,
        [switch]$RealBroadcast
    )

    $savedPath = $env:Path
    $savedNoModify = $Script:NoModifyPath
    $sub = $ScratchRoot + "\" + [guid]::NewGuid().ToString("N")
    $Script:Broadcasts = 0
    $Script:CallRealBroadcast = [bool]$RealBroadcast
    function Send-EnvironmentChange {
        $Script:Broadcasts++
        if ($Script:CallRealBroadcast) { & $Script:RealSendEnvironmentChange }
    }
    try {
        [void](& $Body $sub)
        $Script:Passed++
        Write-Host "PASS: $Name"
    } catch {
        $Script:Failed++
        Write-Host "FAIL: ${Name}: $_"
    } finally {
        $env:Path = $savedPath
        $Script:NoModifyPath = $savedNoModify
        try { [Microsoft.Win32.Registry]::CurrentUser.DeleteSubKeyTree($sub, $false) } catch { }
    }
}

function New-TestDir {
    param([string]$Leaf = "bd")
    return Join-Path ([System.IO.Path]::GetTempPath()) ("beads-path-test-" + [guid]::NewGuid().ToString("N") + "\" + $Leaf)
}

function Set-ScratchPath {
    param(
        [Parameter(Mandatory)][string]$SubKey,
        [Parameter(Mandatory)][AllowEmptyString()]$Value,
        [Parameter(Mandatory)][Microsoft.Win32.RegistryValueKind]$Kind
    )

    $key = [Microsoft.Win32.Registry]::CurrentUser.CreateSubKey($SubKey)
    try { $key.SetValue("Path", $Value, $Kind) } finally { $key.Close() }
}

# Get-ScratchPath returns the raw Path value and its kind, or $null when the
# key or the value is absent.
function Get-ScratchPath {
    param([Parameter(Mandatory)][string]$SubKey)

    $key = [Microsoft.Win32.Registry]::CurrentUser.OpenSubKey($SubKey)
    if ($null -eq $key) { return $null }
    try {
        $value = $key.GetValue("Path", $null, [Microsoft.Win32.RegistryValueOptions]::DoNotExpandEnvironmentNames)
        if ($null -eq $value) { return $null }
        return [pscustomobject]@{ Value = $value; Kind = [string]$key.GetValueKind("Path") }
    } finally {
        $key.Close()
    }
}

function Assert-Broadcasts {
    param([Parameter(Mandatory)][int]$Want)

    if ($Script:Broadcasts -ne $Want) { throw "sent $($Script:Broadcasts) environment-change broadcast(s); want $Want" }
}

function Assert-ScratchPath {
    param(
        [Parameter(Mandatory)][string]$SubKey,
        [Parameter(Mandatory)][AllowEmptyString()][string]$Value,
        [Parameter(Mandatory)][string]$Kind
    )

    $got = Get-ScratchPath -SubKey $SubKey
    if ($null -eq $got) { throw "Path value is absent; want [$Value] ($Kind)" }
    if (-not ($got.Value -is [string]) -or $got.Value -cne $Value) { throw "Path value is [$($got.Value)]; want [$Value]" }
    if ($got.Kind -ne $Kind) { throw "Path kind is $($got.Kind); want $Kind" }
}

$ExpandString = [Microsoft.Win32.RegistryValueKind]::ExpandString
$RegString = [Microsoft.Win32.RegistryValueKind]::String

# AC-1: the stored value is the old raw value plus ;<dir>, nothing else, in
# the same value kind; one broadcast is sent; the session PATH gains <dir>.

Invoke-Case "AC-1 appends to a REG_EXPAND_SZ value and keeps %VAR% and the kind" {
    param($sub)
    $dir = New-TestDir
    Set-ScratchPath -SubKey $sub -Value '%USERPROFILE%\a;C:\b' -Kind $ExpandString
    $before = $env:Path
    Ensure-DirOnPath -Dir $dir -SubKey $sub
    if ($env:Path -cne (Join-PathListEntry -PathList $before -Dir $dir)) { throw "session PATH is [$env:Path]; want the old value plus ;$dir" }
    Assert-ScratchPath -SubKey $sub -Value "%USERPROFILE%\a;C:\b;$dir" -Kind "ExpandString"
    Assert-Broadcasts -Want 1
}

Invoke-Case "AC-1 keeps a 4,000-character value whole" {
    param($sub)
    $dir = New-TestDir
    $entries = New-Object System.Collections.Generic.List[string]
    $i = 0
    while (($entries -join ';').Length -lt 4000) {
        $entries.Add(('C:\beads-long-entry-{0:D4}' -f $i))
        $i++
    }
    $old = $entries -join ';'
    Set-ScratchPath -SubKey $sub -Value $old -Kind $ExpandString
    Ensure-DirOnPath -Dir $dir -SubKey $sub
    Assert-ScratchPath -SubKey $sub -Value "$old;$dir" -Kind "ExpandString"
    Assert-Broadcasts -Want 1
}

Invoke-Case "AC-1 does not write ';;' after a trailing ';'" {
    param($sub)
    $dir = New-TestDir
    Set-ScratchPath -SubKey $sub -Value 'C:\b;' -Kind $ExpandString
    Ensure-DirOnPath -Dir $dir -SubKey $sub
    Assert-ScratchPath -SubKey $sub -Value "C:\b;$dir" -Kind "ExpandString"
    Assert-Broadcasts -Want 1
}

Invoke-Case "AC-1 creates an absent value as REG_EXPAND_SZ holding only the directory" {
    param($sub)
    $dir = New-TestDir
    [Microsoft.Win32.Registry]::CurrentUser.CreateSubKey($sub).Close()
    Ensure-DirOnPath -Dir $dir -SubKey $sub
    Assert-ScratchPath -SubKey $sub -Value $dir -Kind "ExpandString"
    Assert-Broadcasts -Want 1
}

Invoke-Case "AC-1 keeps a REG_SZ value REG_SZ" {
    param($sub)
    $dir = New-TestDir
    Set-ScratchPath -SubKey $sub -Value 'C:\b' -Kind $RegString
    Ensure-DirOnPath -Dir $dir -SubKey $sub
    Assert-ScratchPath -SubKey $sub -Value "C:\b;$dir" -Kind "String"
    Assert-Broadcasts -Want 1
}

# AC-1, session side: the session PATH gains the directory once; the real
# broadcast leaves no variable behind.

function Get-PathListCount {
    param([string]$PathList, [Parameter(Mandatory)][string]$Dir)

    $n = 0
    foreach ($entry in ([string]$PathList).Split(';')) {
        if ([string]::Equals($entry, $Dir, [StringComparison]::OrdinalIgnoreCase)) { $n++ }
    }
    return $n
}

function Assert-NoRefreshVariable {
    $key = [Microsoft.Win32.Registry]::CurrentUser.OpenSubKey("Environment")
    if ($null -eq $key) { return }
    try {
        if ($null -ne $key.GetValue("BEADS_INSTALL_PATH_REFRESH", $null)) {
            throw "HKCU\Environment\BEADS_INSTALL_PATH_REFRESH was left behind"
        }
    } finally {
        $key.Close()
    }
}

Invoke-Case -RealBroadcast "AC-1 adds the directory to the session PATH once and leaves no broadcast variable" {
    param($sub)
    $dir = New-TestDir
    Set-ScratchPath -SubKey $sub -Value 'C:\b' -Kind $ExpandString
    $before = $env:Path
    Ensure-DirOnPath -Dir $dir -SubKey $sub
    if ($env:Path -cne (Join-PathListEntry -PathList $before -Dir $dir)) { throw "session PATH is [$env:Path]; want the old value plus ;$dir" }
    if (-not $env:Path.EndsWith($dir)) { throw "session PATH does not end with $dir" }
    Assert-ScratchPath -SubKey $sub -Value "C:\b;$dir" -Kind "ExpandString"
    Assert-NoRefreshVariable
    Assert-Broadcasts -Want 1

    Ensure-DirOnPath -Dir $dir -SubKey $sub
    if ((Get-PathListCount -PathList $env:Path -Dir $dir) -ne 1) { throw "session PATH holds $dir more than once after a second run" }
    Assert-ScratchPath -SubKey $sub -Value "C:\b;$dir" -Kind "ExpandString"
    Assert-Broadcasts -Want 1
}

Invoke-Case "AC-1 the session PATH finds a bd.exe in the directory" {
    param($sub)
    $dir = New-TestDir
    [void](New-Item -ItemType Directory -Path $dir -Force)
    Copy-Item -LiteralPath (Join-Path $env:SystemRoot "System32\where.exe") -Destination (Join-Path $dir "bd-path-probe.exe")
    try {
        Ensure-DirOnPath -Dir $dir -SubKey $sub
        $cmd = Get-Command bd-path-probe -CommandType Application -ErrorAction SilentlyContinue | Select-Object -First 1
        if ($null -eq $cmd) { throw "bd-path-probe.exe in $dir is not found on the session PATH" }
        if ([System.IO.Path]::GetDirectoryName($cmd.Path) -ne $dir) { throw "found $($cmd.Path), not the copy in $dir" }
    } finally {
        Remove-Item -LiteralPath (Split-Path $dir -Parent) -Recurse -Force -ErrorAction SilentlyContinue
    }
}

# Install-WithGo reaches its PATH step only when go install left a bd.exe:
# a stub go reports GOBIN, and Ensure-DirOnPath is pointed at the scratch key.

function Invoke-InstallWithGo {
    param([Parameter(Mandatory)][string]$BinDir, [Parameter(Mandatory)][string]$SubKey)

    $realEnsure = ${function:Ensure-DirOnPath}
    function Ensure-DirOnPath { param([AllowEmptyString()][string]$Dir) & $realEnsure -Dir $Dir -SubKey $SubKey }
    function go {
        $global:LASTEXITCODE = 0
        if (($args -join ' ') -eq 'env GOBIN') { return $BinDir }
    }
    $lines = New-Object System.Collections.Generic.List[string]
    $results = New-Object System.Collections.Generic.List[object]
    foreach ($record in @(Install-WithGo *>&1)) {
        if ($record -is [bool]) { $results.Add($record) } else { $lines.Add([string]$record) }
    }
    if ($results.Count -ne 1 -or $results[0] -ne $true) { throw "Install-WithGo returned [$($results -join ', ')]; want `$true. Output: $($lines -join ' | ')" }
    return ,$lines.ToArray()
}

Invoke-Case "AC-1 Install-WithGo puts a GOBIN holding bd.exe on the user and session PATH" {
    param($sub)
    $dir = New-TestDir -Leaf "bin"
    [void](New-Item -ItemType Directory -Path $dir -Force)
    try {
        Set-Content -LiteralPath (Join-Path $dir "bd.exe") -Value "not a real bd"
        Set-ScratchPath -SubKey $sub -Value '%USERPROFILE%\a' -Kind $ExpandString
        $before = $env:Path
        [void](Invoke-InstallWithGo -BinDir $dir -SubKey $sub)
        Assert-ScratchPath -SubKey $sub -Value "%USERPROFILE%\a;$dir" -Kind "ExpandString"
        Assert-Broadcasts -Want 1
        if ($env:Path -cne (Join-PathListEntry -PathList $before -Dir $dir)) { throw "session PATH did not gain $dir" }
    } finally {
        Remove-Item -LiteralPath (Split-Path $dir -Parent) -Recurse -Force -ErrorAction SilentlyContinue
    }
}

Invoke-Case "AC-1 Install-WithGo leaves PATH alone when GOBIN holds no bd.exe" {
    param($sub)
    $dir = New-TestDir -Leaf "bin"
    Set-ScratchPath -SubKey $sub -Value '%USERPROFILE%\a' -Kind $ExpandString
    $before = $env:Path
    $lines = Invoke-InstallWithGo -BinDir $dir -SubKey $sub
    Assert-ScratchPath -SubKey $sub -Value '%USERPROFILE%\a' -Kind "ExpandString"
    Assert-Broadcasts -Want 0
    if ($env:Path -cne $before) { throw "session PATH changed to [$env:Path]" }
    if (@($lines | Where-Object { $_ -match 'bd\.exe not found' }).Count -ne 1) { throw "no 'bd.exe not found' warning: $($lines -join ' | ')" }
}

# AC-2: a directory already on the user or machine PATH, in any spelling
# Windows accepts, is not added again; a prefix-only or relative entry does not
# count.

Invoke-Case "AC-2 a second run returns `$false and leaves the value byte-identical" {
    param($sub)
    $dir = New-TestDir
    Set-ScratchPath -SubKey $sub -Value '%USERPROFILE%\a' -Kind $ExpandString
    if (-not (Add-DirToUserPath -Dir $dir -SubKey $sub)) { throw "first Add-DirToUserPath returned `$false" }
    $first = (Get-ScratchPath -SubKey $sub).Value
    if (Add-DirToUserPath -Dir $dir -SubKey $sub) { throw "second Add-DirToUserPath returned `$true" }
    Ensure-DirOnPath -Dir $dir -SubKey $sub
    Assert-ScratchPath -SubKey $sub -Value $first -Kind "ExpandString"
    Assert-Broadcasts -Want 1
}

$Script:SpellingCases = @(
    @{ Name = "different case"; Form = { param($d) $d.ToUpperInvariant() } },
    @{ Name = "a trailing backslash"; Form = { param($d) $d + '\' } },
    @{ Name = "surrounding double quotes"; Form = { param($d) '"' + $d + '"' } },
    @{ Name = "forward slashes"; Form = { param($d) $d.Replace('\', '/') } }
)
foreach ($spelling in $Script:SpellingCases) {
    $form = $spelling.Form
    Invoke-Case "AC-2 an entry written with $($spelling.Name) counts as present (registry and session)" {
        param($sub)
        $dir = New-TestDir
        $entry = & $form $dir
        $old = "C:\b;$entry"
        Set-ScratchPath -SubKey $sub -Value $old -Kind $ExpandString
        $env:Path = Join-PathListEntry -PathList $env:Path -Dir $entry
        $session = $env:Path
        Ensure-DirOnPath -Dir $dir -SubKey $sub
        Assert-ScratchPath -SubKey $sub -Value $old -Kind "ExpandString"
        Assert-Broadcasts -Want 0
        if ($env:Path -cne $session) { throw "session PATH changed to [$env:Path]" }
    }
}

Invoke-Case "AC-2 an entry written as %LOCALAPPDATA%\Programs\bd counts as present" {
    param($sub)
    $dir = Join-Path $env:LOCALAPPDATA "Programs\bd"
    $old = 'C:\b;%LOCALAPPDATA%\Programs\bd'
    Set-ScratchPath -SubKey $sub -Value $old -Kind $ExpandString
    Ensure-DirOnPath -Dir $dir -SubKey $sub
    Assert-ScratchPath -SubKey $sub -Value $old -Kind "ExpandString"
    Assert-Broadcasts -Want 0
}

Invoke-Case "AC-2 a directory on the machine PATH is not written to the user PATH" {
    param($sub)
    $dir = Join-Path $env:SystemRoot "System32"
    if (-not (Test-PathListContainsDir -PathList ([Environment]::GetEnvironmentVariable("Path", "Machine")) -Dir $dir)) {
        throw "precondition: $dir is not on the machine PATH"
    }
    Set-ScratchPath -SubKey $sub -Value 'C:\b' -Kind $ExpandString
    Ensure-DirOnPath -Dir $dir -SubKey $sub
    Assert-ScratchPath -SubKey $sub -Value 'C:\b' -Kind "ExpandString"
    Assert-Broadcasts -Want 0
}

Invoke-Case "AC-2 an entry only on the session PATH is still written to the user PATH" {
    param($sub)
    $dir = New-TestDir
    Set-ScratchPath -SubKey $sub -Value 'C:\b' -Kind $ExpandString
    $env:Path = Join-PathListEntry -PathList $env:Path -Dir $dir
    $session = $env:Path
    Ensure-DirOnPath -Dir $dir -SubKey $sub
    Assert-ScratchPath -SubKey $sub -Value "C:\b;$dir" -Kind "ExpandString"
    Assert-Broadcasts -Want 1
    if ($env:Path -cne $session) { throw "session PATH changed to [$env:Path]; it already held $dir" }
}

Invoke-Case "AC-2 a prefix-only entry (...\bdx) does not count as present" {
    param($sub)
    $dir = New-TestDir
    $old = "C:\b;${dir}x"
    Set-ScratchPath -SubKey $sub -Value $old -Kind $ExpandString
    Ensure-DirOnPath -Dir $dir -SubKey $sub
    Assert-ScratchPath -SubKey $sub -Value "$old;$dir" -Kind "ExpandString"
}

Invoke-Case "AC-2 a relative '.' entry does not count as present, even from the directory" {
    param($sub)
    $dir = New-TestDir
    [void](New-Item -ItemType Directory -Path $dir -Force)
    Push-Location -LiteralPath $dir
    try {
        Set-ScratchPath -SubKey $sub -Value '.;C:\b' -Kind $ExpandString
        Ensure-DirOnPath -Dir $dir -SubKey $sub
        Assert-ScratchPath -SubKey $sub -Value ".;C:\b;$dir" -Kind "ExpandString"
    } finally {
        Pop-Location
        Remove-Item -LiteralPath (Split-Path $dir -Parent) -Recurse -Force -ErrorAction SilentlyContinue
    }
}

# AC-3: with BEADS_INSTALL_NO_MODIFY_PATH=1 nothing changes, and the printed
# command appends the directory without touching the other entries.

# Invoke-Captured runs Body and returns every record it wrote (output,
# warnings, Write-Host) as text, one string per record.
function Invoke-Captured {
    param([Parameter(Mandatory)][scriptblock]$Body)

    $lines = New-Object System.Collections.Generic.List[string]
    foreach ($record in @(& $Body *>&1)) { $lines.Add([string]$record) }
    return ,$lines.ToArray()
}

function Get-PrintedPathCommand {
    param([Parameter(Mandatory)][AllowEmptyCollection()][string[]]$Lines)

    $commands = @($Lines | Where-Object { $_.TrimStart().StartsWith("Set-ItemProperty ") })
    if ($commands.Count -ne 1) { throw "want one printed Set-ItemProperty command, got $($commands.Count) in: $($Lines -join ' | ')" }
    return $commands[0].Trim()
}

# Test-OptOutPrintsWorkingCommand runs Ensure-DirOnPath under the opt-out over
# the stored Path value Old ($null: the key has no Path value), then runs the
# command it printed, which must append Dir and change nothing else.
function Test-OptOutPrintsWorkingCommand {
    param(
        [Parameter(Mandatory)][string]$SubKey,
        [Parameter(Mandatory)][string]$Dir,
        $Old = '%USERPROFILE%\a;%SystemRoot%\b;C:\c'
    )

    if ($null -eq $Old) {
        [Microsoft.Win32.Registry]::CurrentUser.CreateSubKey($SubKey).Close()
    } else {
        Set-ScratchPath -SubKey $SubKey -Value $Old -Kind $ExpandString
    }
    $session = $env:Path
    $Script:NoModifyPath = $true
    $lines = Invoke-Captured { Ensure-DirOnPath -Dir $Dir -SubKey $SubKey }
    if ($null -eq $Old) {
        if ($null -ne (Get-ScratchPath -SubKey $SubKey)) { throw "the opt-out created a Path value" }
    } else {
        Assert-ScratchPath -SubKey $SubKey -Value $Old -Kind "ExpandString"
    }
    if ($env:Path -cne $session) { throw "session PATH changed under the opt-out" }
    $text = $lines -join "`n"
    if (-not $text.Contains($Dir)) { throw "output does not name ${Dir}: $text" }
    if ($text -match '(?i)\bsetx\b') { throw "output mentions setx: $text" }

    $command = Get-PrintedPathCommand -Lines $lines
    $quoted = [System.Management.Automation.Language.CodeGeneration]::EscapeSingleQuotedStringContent($Dir)
    if (-not $command.Contains(", '$quoted')")) { throw "printed command does not quote ${Dir} with every single quote doubled: $command" }
    if (-not $command.Contains("SetEnvironmentVariable('BEADS_INSTALL_PATH_REFRESH'")) { throw "printed command does not broadcast the change: $command" }
    Invoke-Expression $command
    # An absent or empty value becomes the directory alone, not ';<dir>'.
    $want = $Dir
    if ($Old) { $want = "$Old;$Dir" }
    Assert-ScratchPath -SubKey $SubKey -Value $want -Kind "ExpandString"
    Assert-NoRefreshVariable
}

Invoke-Case "AC-3 the opt-out changes nothing and prints a command that appends only the directory" {
    param($sub)
    Test-OptOutPrintsWorkingCommand -SubKey $sub -Dir (New-TestDir)
}

Invoke-Case "AC-3 the printed command creates an absent Path value holding only the directory" {
    param($sub)
    Test-OptOutPrintsWorkingCommand -SubKey $sub -Dir (New-TestDir) -Old $null
}

Invoke-Case "AC-3 the printed command turns an empty Path value into only the directory" {
    param($sub)
    Test-OptOutPrintsWorkingCommand -SubKey $sub -Dir (New-TestDir) -Old ''
}

Invoke-Case "AC-3 the printed command quotes a directory containing a single quote" {
    param($sub)
    Test-OptOutPrintsWorkingCommand -SubKey $sub -Dir (New-TestDir -Leaf "o'bd")
}

# PowerShell also reads U+2018-U+201B as single quotes (C:\Users\O<U+2019>Brien).
# Built from char codes: Windows PowerShell 5.1 reads this BOM-less file in
# the ANSI code page, so the script stays ASCII.
Invoke-Case "AC-3 the printed command quotes a directory containing a typographic single quote" {
    param($sub)
    Test-OptOutPrintsWorkingCommand -SubKey $sub -Dir (New-TestDir -Leaf ("o" + [char]0x2019 + "b" + [char]0x2018 + "d"))
}

Invoke-Case "AC-3 the opt-out says nothing when the directory is already on the PATH" {
    param($sub)
    $dir = New-TestDir
    Set-ScratchPath -SubKey $sub -Value "C:\b;$dir" -Kind $ExpandString
    $session = $env:Path
    $Script:NoModifyPath = $true
    $lines = Invoke-Captured { Ensure-DirOnPath -Dir $dir -SubKey $sub }
    Assert-ScratchPath -SubKey $sub -Value "C:\b;$dir" -Kind "ExpandString"
    if ($env:Path -cne $session) { throw "session PATH changed under the opt-out" }
    if (@($lines | Where-Object { $_.Contains("Set-ItemProperty") }).Count -ne 0) { throw "printed a PATH command for a directory already on the PATH" }
}

# AC-4: when the user PATH cannot be updated the install still succeeds, the
# stored value is unchanged, and a warning gives the reason and the command.

# Get-WarningLines returns the lines that match Pattern. PowerShell unrolls a
# returned array, so one match arrives as a bare string and none as $null, and
# StrictMode refuses .Count on either: wrap every call in @(...) to count.
function Get-WarningLines {
    param([Parameter(Mandatory)][AllowEmptyCollection()][string[]]$Lines, [Parameter(Mandatory)][string]$Pattern)
    return @($Lines | Where-Object { $_ -match $Pattern })
}

Invoke-Case "AC-4 a non-string Path value is left unchanged, with a warning, the command and the session updated" {
    param($sub)
    $dir = New-TestDir
    Set-ScratchPath -SubKey $sub -Value 42 -Kind ([Microsoft.Win32.RegistryValueKind]::DWord)
    $before = $env:Path
    $lines = Invoke-Captured { Ensure-DirOnPath -Dir $dir -SubKey $sub }
    $got = Get-ScratchPath -SubKey $sub
    if ($null -eq $got -or $got.Kind -ne "DWord" -or $got.Value -ne 42) { throw "the DWord Path value changed" }
    Assert-Broadcasts -Want 0
    if (@(Get-WarningLines -Lines $lines -Pattern 'Could not add .* not a string').Count -ne 1) { throw "no warning naming the value kind: $($lines -join ' | ')" }
    [void](Get-PrintedPathCommand -Lines $lines)
    if ($env:Path -cne (Join-PathListEntry -PathList $before -Dir $dir)) { throw "session PATH did not gain $dir" }
}

Invoke-Case "AC-4 a directory containing ';' is added nowhere" {
    param($sub)
    $dir = "C:\beads-path-test-a;C:\beads-path-test-b\bin"
    Set-ScratchPath -SubKey $sub -Value 'C:\b' -Kind $ExpandString
    $before = $env:Path
    $lines = Invoke-Captured { Ensure-DirOnPath -Dir $dir -SubKey $sub }
    Assert-ScratchPath -SubKey $sub -Value 'C:\b' -Kind "ExpandString"
    if ($env:Path -cne $before) { throw "session PATH changed" }
    if (@(Get-WarningLines -Lines $lines -Pattern "cannot be empty or contain ';'").Count -ne 1) { throw "no warning for the ';': $($lines -join ' | ')" }
    Assert-Broadcasts -Want 0
}

Invoke-Case "AC-4 a directory containing a double quote or an empty one is added nowhere" {
    param($sub)
    Set-ScratchPath -SubKey $sub -Value 'C:\b' -Kind $ExpandString
    $before = $env:Path
    foreach ($dir in @('C:\beads "path" test\bin', '')) {
        $lines = Invoke-Captured { Ensure-DirOnPath -Dir $dir -SubKey $sub }
        if (@(Get-WarningLines -Lines $lines -Pattern "cannot be empty or contain").Count -ne 1) { throw "no warning for [$dir]: $($lines -join ' | ')" }
    }
    Assert-ScratchPath -SubKey $sub -Value 'C:\b' -Kind "ExpandString"
    if ($env:Path -cne $before) { throw "session PATH changed" }
    Assert-Broadcasts -Want 0
}

Invoke-Case "AC-4 a registry write that throws becomes a warning with the command; the session is updated" {
    param($sub)
    function Add-DirToUserPath { param($Dir, $SubKey) throw "simulated registry failure" }
    $dir = New-TestDir
    Set-ScratchPath -SubKey $sub -Value 'C:\b' -Kind $ExpandString
    $before = $env:Path
    $lines = Invoke-Captured { Ensure-DirOnPath -Dir $dir -SubKey $sub }
    Assert-ScratchPath -SubKey $sub -Value 'C:\b' -Kind "ExpandString"
    Assert-Broadcasts -Want 0
    if (@(Get-WarningLines -Lines $lines -Pattern 'Could not add .*simulated registry failure').Count -ne 1) { throw "no warning with the reason: $($lines -join ' | ')" }
    [void](Get-PrintedPathCommand -Lines $lines)
    if ($env:Path -cne (Join-PathListEntry -PathList $before -Dir $dir)) { throw "session PATH did not gain $dir" }
}

Invoke-Case "AC-4 Install-FromRelease succeeds offline when the user PATH cannot be written" {
    param($sub)
    $work = Join-Path ([System.IO.Path]::GetTempPath()) ("beads-path-test-" + [guid]::NewGuid().ToString("N"))
    $savedLocalAppData = $env:LOCALAPPDATA
    try {
        $payload = Join-Path $work "payload"
        [void](New-Item -ItemType Directory -Path $payload -Force)
        Set-Content -LiteralPath (Join-Path $payload "bd.exe") -Value "not a real bd"
        $zip = Join-Path $work "release.zip"
        Compress-Archive -Path (Join-Path $payload "bd.exe") -DestinationPath $zip
        $hash = (Get-FileHash -LiteralPath $zip -Algorithm SHA256).Hash.ToLowerInvariant()
        $names = @("beads_9.9.9_windows_amd64.zip", "beads_9.9.9_windows_arm64.zip")
        $sums = Join-Path $work "checksums.txt"
        Set-Content -LiteralPath $sums -Value (($names | ForEach-Object { "$hash  $_" }) -join "`n")
        $assets = @($names + "checksums.txt" | ForEach-Object {
            [pscustomobject]@{ name = $_; browser_download_url = "https://example.invalid/$_" }
        })
        $release = [pscustomobject]@{ tag_name = "v9.9.9"; assets = $assets }

        # Stubs, found before the cmdlets by dynamic scoping.
        function Invoke-RestMethod { param($Uri, $Headers) return $release }
        function Invoke-WebRequest {
            param($Uri, $OutFile)
            if ($Uri.EndsWith("/checksums.txt")) { Copy-Item -LiteralPath $sums -Destination $OutFile -Force }
            else { Copy-Item -LiteralPath $zip -Destination $OutFile -Force }
        }
        function Add-DirToUserPath { param($Dir, $SubKey) throw "simulated registry failure" }

        $env:LOCALAPPDATA = Join-Path $work "LocalAppData"
        $installDir = Join-Path $env:LOCALAPPDATA "Programs\bd"
        $lines = New-Object System.Collections.Generic.List[string]
        $results = New-Object System.Collections.Generic.List[object]
        foreach ($record in @(Install-FromRelease *>&1)) {
            if ($record -is [bool]) { $results.Add($record) } else { $lines.Add([string]$record) }
        }
        if ($results.Count -ne 1 -or $results[0] -ne $true) { throw "Install-FromRelease returned [$($results -join ', ')]; want `$true. Output: $($lines -join ' | ')" }
        if (-not (Test-Path -LiteralPath (Join-Path $installDir "bd.exe"))) { throw "bd.exe is not in $installDir" }
        if (@(Get-WarningLines -Lines $lines -Pattern 'Failed to install from releases').Count -ne 0) { throw "the PATH failure became a release-install failure" }
        if (@(Get-WarningLines -Lines $lines -Pattern 'Could not add .*simulated registry failure').Count -ne 1) { throw "no warning with the reason: $($lines -join ' | ')" }
        [void](Get-PrintedPathCommand -Lines $lines)
        if (-not (Test-PathListContainsDir -PathList $env:Path -Dir $installDir)) { throw "session PATH did not gain $installDir" }
    } finally {
        $env:LOCALAPPDATA = $savedLocalAppData
        Remove-Item -LiteralPath $work -Recurse -Force -ErrorAction SilentlyContinue
    }
}

try { [Microsoft.Win32.Registry]::CurrentUser.DeleteSubKey($ScratchRoot, $false) } catch { }

Write-Host ("PSEdition {0}: {1} passed, {2} failed" -f $edition, $Script:Passed, $Script:Failed)
if ($Script:Passed + $Script:Failed -eq 0) {
    Write-Host "FAIL: no case ran"
    exit 1
}
if ($Script:Failed -gt 0) { exit 1 }
exit 0
