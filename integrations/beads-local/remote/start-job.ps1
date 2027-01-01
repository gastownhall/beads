# -Issue <action or issue id>: claims that tracker issue for the job at start and comments on it at the end.
# Runs ON the work PC (send with: bash remote/run.sh -f remote/start-job.ps1 after setting the three
# values below, or call with -Name -Dir -Brief through a wrapper). Starts one Claude CLI job detached from the SSH session.
param([string]$Name = 'JOBNAME', [string]$Dir = 'JOBDIR', [string]$Brief = 'JOBBRIEF', [string]$Model = 'claude-opus-5-5', [string]$Advisor = 'claude-fable-5-2', [int]$MaxTurns = 600, [string]$Issue = '')
# Antigravity CLI (owner 9 Dec: Neon): -Model gemini-* runs agy instead of Claude; the brief is copied into the folder as JOB-BRIEF.md
$agy = (Get-ChildItem "$env:LOCALAPPDATA\Microsoft\WinGet\Packages" -Recurse -Filter agy.exe -ErrorAction SilentlyContinue | Select-Object -First 1).FullName
$claude = (Get-ChildItem "$env:LOCALAPPDATA\Microsoft\WinGet\Packages" -Recurse -Filter claude.exe -ErrorAction SilentlyContinue | Select-Object -First 1).FullName
# This PC's own settings: environment first, then paths.env in the jobs folder (installed by scripts/install.sh; this file sits
# in that folder too), then what is on PATH.
function Get-BlSetting([string]$Name, [string]$Default) {
  $v = [Environment]::GetEnvironmentVariable($Name)
  if (-not $v) {
    $pe = if ($env:BL_PATHS_ENV) { $env:BL_PATHS_ENV } else { Join-Path $PSScriptRoot 'paths.env' }
    if (Test-Path $pe) { $m = Select-String -Path $pe -Pattern "^$Name=(.*)$" | Select-Object -First 1; if ($m) { $v = $m.Matches[0].Groups[1].Value.Trim() } }
  }
  if (-not $v) { $v = $Default }
  $v -replace '/', '\'
}
$J = Get-BlSetting 'BL_JOBS' $PSScriptRoot
$nodeDir = Split-Path (Get-BlSetting 'BL_NODE' (Get-Command node.exe -ErrorAction SilentlyContinue).Source)
$g = Get-BlSetting 'BL_GIT' (Get-Command git.exe -ErrorAction SilentlyContinue).Source
$gitCmd = if ($g -match '\\') { Split-Path $g } else { Split-Path (Get-Command git.exe -ErrorAction SilentlyContinue).Source }
$gitBash = Join-Path (Split-Path $gitCmd) 'bin\bash.exe'
New-Item -ItemType Directory -Force $J | Out-Null
New-Item -ItemType Directory -Force $Dir | Out-Null
$launcher = @"
`$env:CLAUDE_CODE_GIT_BASH_PATH = '$gitBash'
`$env:PATH = '$nodeDir;$gitCmd;' + `$env:PATH
Set-Location '$Dir'
'start ' + (Get-Date -Format s) | Set-Content '$J\$Name.start'
`$env:BEADS_ACTOR = '$Name'
if ('$Issue') { & '$J\tracker\bd.cmd' update '$Issue' --claim | Out-Null }
if ('$Model' -like 'gemini*') { Copy-Item '$Brief' (Join-Path '$Dir' 'JOB-BRIEF.md') -Force; & '$agy' -p ('You are job $Name. Read CLAUDE.md, then JOB-BRIEF.md in this folder in full and do everything it says, then end with the report it asks for. Commit your work on the current branch. Never read client drawings or libraries.') --model $Model --dangerously-skip-permissions *> '$J\$Name.log' } else { Get-Content '$Brief' -Raw | & '$claude' -p --model $Model --advisor $Advisor --permission-mode acceptEdits --allowedTools 'Bash,Read,Edit,Write,Glob,Grep' --max-turns $MaxTurns --output-format text *> '$J\$Name.log' }
'exit ' + `$LASTEXITCODE + ' ' + (Get-Date -Format s) | Set-Content '$J\$Name.end'
if ('$Issue') { & '$J\tracker\bd.cmd' comments add '$Issue' ('job $Name ended exit ' + `$LASTEXITCODE + '; ' + ((Select-String -Path '$J\$($Name -replace '^job','')-REPORT.md' -Pattern 'RESULT' -Context 0,2 -ErrorAction SilentlyContinue | Select-Object -First 1 | ForEach-Object { (`$_.Line + ' ' + (`$_.Context.PostContext -join ' ')) }) + '').Substring(0, [Math]::Min(300, ((Select-String -Path '$J\$($Name -replace '^job','')-REPORT.md' -Pattern 'RESULT' -Context 0,2 -ErrorAction SilentlyContinue | Select-Object -First 1 | ForEach-Object { (`$_.Line + ' ' + (`$_.Context.PostContext -join ' ')) }) + '').Length))) | Out-Null }
"@
Remove-Item "$J\$Name.end" -ErrorAction SilentlyContinue
Set-Content -Path "$J\$Name.ps1" -Value $launcher -Encoding UTF8
$r = Invoke-CimMethod -ClassName Win32_Process -MethodName Create -Arguments @{ CommandLine = "powershell.exe -NoProfile -ExecutionPolicy Bypass -File $J\$Name.ps1"; CurrentDirectory = $Dir }
"job $Name in $Dir : pid $($r.ProcessId) rc $($r.ReturnValue)"
"$Name $($r.ProcessId) $Dir $(Get-Date -Format s)" | Add-Content $J\pids.log
