#!/usr/bin/env bash
# Builds the Windows driver. Works on Linux, macOS and Windows (Git Bash/WSL).
set -euo pipefail

cd "$(dirname "$0")"

mkdir -p bin

version="$(git describe --tags --always 2>/dev/null || echo 1.0.0)"

echo "Building SSH drive driver (v${version})..."
# Embed icon + manifest into the main package directory (go build only
# links .syso files found there), if rsrc is available on this host.
if command -v rsrc >/dev/null 2>&1; then
	rsrc -manifest app.exe.manifest -ico icon.ico -o cmd/sshdrive-driver/rsrc.syso
fi
CGO_ENABLED=0 GOOS=windows GOARCH=amd64 \
	go build -trimpath -ldflags "-s -w -X main.version=${version}" -o bin/sshdrive-driver.exe ./cmd/sshdrive-driver

echo "Done: bin/sshdrive-driver.exe"
