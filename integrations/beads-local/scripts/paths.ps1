# paths.ps1: dot-source me. Loads the project settings (config\project.env) and this machine's settings
# (config\machines\<machine>.env); see config\README.md. Values already in the environment win.
# On a worker machine a single paths.env beside this file is used instead.
$d = Split-Path -Parent $MyInvocation.MyCommand.Path
$cfg = if ($env:BL_CONFIG) { $env:BL_CONFIG } else { Join-Path (Split-Path -Parent $d) 'config' }
$f = if (Test-Path (Join-Path $d 'paths.env')) { Join-Path $d 'paths.env' } elseif ($env:BL_PATHS_MACHINE) { Join-Path $cfg "machines\$($env:BL_PATHS_MACHINE).env" } else {
  $m = Get-ChildItem (Join-Path $cfg 'machines\*.env') | Where-Object { (Get-Content $_ | Select-String -Pattern "^HOSTNAMES=(.*,)?$($env:COMPUTERNAME)(,.*)?$") } | Select-Object -First 1
  if ($m) { $m.FullName } else { Join-Path $cfg 'machines\this-pc.env' } }
if (-not (Test-Path $f)) { throw "paths.ps1: no settings file $f" }
$files = @($f); $pe = Join-Path $cfg 'project.env'; if (Test-Path $pe) { $files += $pe }
foreach ($file in $files) { foreach ($line in Get-Content $file) {
  if ($line -match '^\s*(#|$)' -or $line -notmatch '^([A-Z0-9_]+)=(.*)$') { continue }
  $k = $Matches[1]; $v = $Matches[2].Replace('$HOME', $HOME) -replace '^~', $HOME
  if ($k -eq 'HOSTNAMES' -or -not $v) { continue }
  if (-not [Environment]::GetEnvironmentVariable($k)) { [Environment]::SetEnvironmentVariable($k, $v) }
} }
$env:BL_PATHS_FILE = $f
