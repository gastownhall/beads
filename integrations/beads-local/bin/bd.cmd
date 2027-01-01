@echo off
rem Beads Local tracker wrapper (Beads 1.3.4), same settings as bd.sh. Set BEADS_ACTOR=<branch or job> first.
rem The tracker folder is BL_TRACKER (environment, or the BL_TRACKER line of config\machines\this-pc.env).
setlocal
if not defined BL_TRACKER for /f "usebackq tokens=1,* delims==" %%a in ("%~dp0..\config\machines\this-pc.env") do if "%%a"=="BL_TRACKER" set "BL_TRACKER=%%b"
if not defined BL_TRACKER (echo bd.cmd: BL_TRACKER is not set ^(config\machines\this-pc.env^) 1>&2 & exit /b 2)
set "T=%BL_TRACKER:/=\%"
set BD_DISABLE_METRICS=1
set DO_NOT_TRACK=1
set BD_NO_REMOTE_ADOPT=1
set BD_NON_INTERACTIVE=1
set BD_OTEL_ENABLED=
set "BEADS_DIR=%T%\.beads"
set "HOME=%T%\home"
set "USERPROFILE=%T%\home"
set "APPDATA=%T%\home\AppData\Roaming"
set "LOCALAPPDATA=%T%\home\AppData\Local"
set "XDG_CONFIG_HOME=%T%\home\.config"
set "XDG_DATA_HOME=%T%\home\.local\share"
set "XDG_CACHE_HOME=%T%\home\.cache"
set "GIT_CONFIG_GLOBAL=%T%\home\.gitconfig"
set GIT_CONFIG_NOSYSTEM=1
set "TMP=%T%\home\tmp"
set "TEMP=%T%\home\tmp"
if "%BEADS_ACTOR%"=="" set BEADS_ACTOR=lead
rem init: always inside the tracker folder, no agent files, no hooks; refused inside a git repository with a remote (see bd.sh)
if /i not "%~1"=="init" goto run
for /f %%r in ('git -C "%T%" remote 2^>nul') do goto refuse
if not exist "%T%\home\tmp" mkdir "%T%\home\tmp"
cd /d "%T%"
git config --file "%T%\home\.gitconfig" beads.role maintainer
"%T%\bin\bd.exe" %* --skip-agents --skip-hooks --non-interactive
exit /b %errorlevel%
:refuse
echo bd.cmd: REFUSED: %T% is inside a git repository with a remote; Beads would adopt it as the sync remote. Put the tracker folder outside any git repository. 1>&2
exit /b 2
:run
"%T%\bin\bd.exe" %*
