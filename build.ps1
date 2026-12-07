# Builds the Windows driver. The result is bin\sshdrive-driver.exe.
$ErrorActionPreference = "Stop"
$root = Split-Path -Parent $MyInvocation.MyCommand.Path
Set-Location $root

New-Item -ItemType Directory -Force -Path "bin" | Out-Null

$version = "1.0.0"
if (Get-Command git -ErrorAction SilentlyContinue) {
	$describe = git describe --tags --always 2>$null
	if ($describe) { $version = $describe.Trim() }
}

Write-Host "Building SSH drive driver (v$version)..."
$env:CGO_ENABLED = "0"
$env:GOOS = "windows"
$env:GOARCH = "amd64"

# Embed icon + manifest. The .syso MUST be generated into the main package
# directory (cmd/sshdrive-driver) - go build only links .syso files found
# there; one in the project root is silently ignored.
Write-Host "Embedding icon + manifest (rsrc)..."
rsrc -manifest app.exe.manifest -ico icon.ico -o "cmd/sshdrive-driver/rsrc.syso"
if ($LASTEXITCODE -ne 0) {
	throw "rsrc failed (is rsrc installed and on PATH? install with: go install github.com/akavel/rsrc@latest)"
}

go build -trimpath -ldflags "-s -w -X main.version=$version" -o "bin/sshdrive-driver.exe" ./cmd/sshdrive-driver

Write-Host "Done: bin\sshdrive-driver.exe"
