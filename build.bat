@echo off
setlocal

:: Builds the Windows driver. The result is bin\sshdrive-driver.exe.

cd /d "%~dp0"
if not exist "bin" mkdir "bin"

:: Version from git when available, otherwise 1.0.0
set "VERSION=1.0.0"
for /f "delims=" %%i in ('git describe --tags --always 2^>nul') do set "VERSION=%%i"

echo Building SSH drive driver (v%VERSION%)...
set "CGO_ENABLED=0"
set "GOOS=windows"
set "GOARCH=amd64"
:: Embed icon + manifest. The .syso MUST be generated into the main
:: package directory (cmd\sshdrive-driver) - go build only links .syso
:: files found there; one in the project root is silently ignored.
rsrc -manifest app.exe.manifest -ico icon.ico -o "cmd\sshdrive-driver\rsrc.syso"
if %errorlevel% neq 0 (
    echo Error: rsrc failed ^(is rsrc installed and on PATH? install with: go install github.com/akavel/rsrc@latest^).
    exit /b %errorlevel%
)
go build -trimpath -ldflags "-s -w -X main.version=%VERSION%" -o "bin\sshdrive-driver.exe" ./cmd/sshdrive-driver
if %errorlevel% neq 0 exit /b %errorlevel%

echo Done: bin\sshdrive-driver.exe
endlocal
