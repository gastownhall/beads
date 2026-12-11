# Build bd.exe from a Beads source checkout (bin/fetch-beads.sh --source puts one in <tracker>\src\beads), with the tools
# kept inside <tracker>\tools: Go in tools\go, a MinGW-w64 gcc in tools\winlibs\mingw64 (docs/CHANGES.md, "Build").
# usage: pwsh -File build-local.ps1 -Tracker <tracker folder> -Out <exe> [-Version 1.3.4] [-Branch HEAD]
# BelowNormal priority for go.exe and every compiler it starts, -p 4. No network: GOPROXY=off, so the Go modules must be
# in tools\gomodcache already (once: `go mod download` in the source folder with GOPROXY=https://proxy.golang.org and
# GOMODCACHE set to that folder).
param([Parameter(Mandatory)][string]$Tracker, [Parameter(Mandatory)][string]$Out, [string]$Src = "", [string]$Version = "1.3.4", [string]$Branch = "")
$ErrorActionPreference = "Stop"
$T = Join-Path $Tracker "tools"
if (-not $Src) { $Src = Join-Path $Tracker "src\beads" }
Set-Location $Src
$commit = (git rev-parse HEAD).Trim(); $short = (git rev-parse --short=9 HEAD).Trim()
if (-not $Branch) { $Branch = (git rev-parse --abbrev-ref HEAD).Trim() }
$env:PATH = "$T\winlibs\mingw64\bin;$T\go\bin;" + $env:PATH
$env:CC = "gcc"; $env:CXX = "g++"; $env:CGO_ENABLED = "1"; $env:GOTOOLCHAIN = "local"; $env:GOTELEMETRY = "off"
$env:GOPROXY = "off"; $env:GOFLAGS = ""; $env:GOPATH = "$T\gopath"; $env:GOCACHE = "$T\gocache"; $env:GOMODCACHE = "$T\gomodcache"
New-Item -ItemType Directory -Force "$T\tmp" | Out-Null; $env:GOTMPDIR = "$T\tmp"; $env:TMP = "$T\tmp"; $env:TEMP = "$T\tmp"
Remove-Item Env:GONOSUMDB, Env:GOPRIVATE, Env:GOINSECURE -ErrorAction SilentlyContinue
$ld = "-s -w -X main.Version=$Version -X main.Build=$short -X main.Commit=$commit -X main.Branch=$Branch"
$log = "$Out.build.log"
$p = Start-Process -FilePath "$T\go\bin\go.exe" -ArgumentList @("build", "-x", "-p", "4", "-tags", "gms_pure_go", "-ldflags", "`"$ld`"", "-o", $Out, "./cmd/bd") -NoNewWindow -PassThru -RedirectStandardError $log
# BelowNormal, not Idle: Idle starved the build completely on a busy PC (24 s CPU in 15 min).
$p.PriorityClass = "BelowNormal"
$p.WaitForExit()
if ($p.ExitCode -ne 0) { throw "go build failed: $($p.ExitCode)" }
Get-Item $Out | Select-Object FullName, Length, LastWriteTime
