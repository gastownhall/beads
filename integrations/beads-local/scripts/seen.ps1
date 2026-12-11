# seen.ps1: what this Windows machine is running, from its own process list (owner 8 Dec).
# One line per kind: SEEN|kind|processes|oldest minutes|cpu cores in use now
$now = Get-Date
$cpu = @{}; Get-CimInstance Win32_PerfFormattedData_PerfProc_Process | ForEach-Object { $cpu[[int]$_.IDProcess] = [double]$_.PercentProcessorTime }
# BL_SEEN_APPS: extra kinds, "Kind name=a.exe,b.exe;Other=c.exe" (usage.sh sends the setting along to the second PC)
$apps = @{}; foreach ($kv in ([string]$env:BL_SEEN_APPS -split ';')) { $p = $kv -split '=', 2; if ($p.Count -eq 2) { foreach ($x in ($p[1] -split ',')) { if ($x.Trim()) { $apps[$x.Trim().ToLower()] = $p[0].Trim() } } } }
$flt = (@('node.exe', 'claude.exe') + @($apps.Keys) | ForEach-Object { "Name='$_'" }) -join ' or '
Get-CimInstance Win32_Process -Filter $flt | ForEach-Object {
  $c = [string]$_.CommandLine
  $k = if ($c -match 'designer-checks') { 'designer checks' } elseif ($c -match 'prove\.mjs|test-both-ways|tsx(\.cmd)? --test') { 'tests' } elseif ($_.Name -eq 'claude.exe' -or $c -match '[\/]claude') { 'Claude agent' } elseif ($apps.ContainsKey($_.Name.ToLower())) { $apps[$_.Name.ToLower()] } else { 'other node' }
  [pscustomobject]@{ k = $k; m = [int]($now - $_.CreationDate).TotalMinutes; u = $cpu[[int]$_.ProcessId] }
} | Group-Object k | ForEach-Object { 'SEEN|' + $_.Name + '|' + $_.Count + '|' + ($_.Group | Measure-Object m -Maximum).Maximum + '|' + [math]::Round(($_.Group | Measure-Object u -Sum).Sum / 100, 1) }
