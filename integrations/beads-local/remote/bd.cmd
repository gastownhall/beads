@echo off
setlocal
if not defined BL_NODE for /f "tokens=1,* delims==" %%a in (%~dp0..\paths.env) do if "%%a"=="BL_NODE" set "BL_NODE=%%b"
"%BL_NODE:/=\%" "%~dp0bd-link.mjs" %*
