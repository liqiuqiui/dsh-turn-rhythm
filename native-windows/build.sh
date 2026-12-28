#!/bin/sh
# Builds the Windows loopback helper: native-windows/bin/turn-rhythm-tap.exe
#
# Works from macOS/Linux (cross-compile) and from a Windows shell that has sh
# (Git Bash, WSL). The module has no third-party dependencies, so no network
# access and no ~/go are needed.
#
#   ./build.sh                # windows/amd64
#   GOARCH=arm64 ./build.sh   # Windows on ARM
#   GO=/path/to/go ./build.sh # pick a specific Go toolchain
set -eu
cd "$(dirname "$0")"

GO="${GO:-go}"
GOARCH="${GOARCH:-amd64}"

# Keep caches inside the module so the build also works in sandboxes / CI
# where $HOME is not writable.
export GOCACHE="${GOCACHE:-$PWD/.gocache}"
export GOPATH="${GOPATH:-$PWD/.gopath}"
export CGO_ENABLED=0
export GOOS=windows
export GOARCH

mkdir -p bin

"$GO" vet ./src
"$GO" build -trimpath -ldflags="-s -w" -o bin/turn-rhythm-tap.exe ./src

echo "built native-windows/bin/turn-rhythm-tap.exe (windows/$GOARCH)"
