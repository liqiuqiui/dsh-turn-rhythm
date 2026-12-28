#!/bin/sh
# Builds prebuilt audio helpers directly into plugin/bin/ so DSH can install
# the bundle with zero build scripts on the user's machine.
#
# Outputs:
#   plugin/bin/darwin/turn-rhythm-tap      universal (arm64 + x86_64), ad-hoc signed
#   plugin/bin/win32/turn-rhythm-tap.exe   x86_64 MSVC (via cargo-xwin on macOS)
set -eu

ROOT="$(cd "$(dirname "$0")/.." && pwd)"
RUST_DIR="$ROOT/native-rust"
cd "$RUST_DIR"

# Keep local build paths (e.g. /Users/<name>/.cargo/...) out of the binaries.
export RUSTFLAGS="${RUSTFLAGS:-} --remap-path-prefix=$HOME=/build"

MAC_BIN_DIR="$ROOT/plugin/bin/darwin"
WIN_BIN_DIR="$ROOT/plugin/bin/win32"
mkdir -p "$MAC_BIN_DIR" "$WIN_BIN_DIR"

if [ "$(uname -s)" = "Darwin" ]; then
  rustup target add aarch64-apple-darwin x86_64-apple-darwin >/dev/null
  cargo build --release --target aarch64-apple-darwin
  cargo build --release --target x86_64-apple-darwin
  lipo -create \
    target/aarch64-apple-darwin/release/turn-rhythm-tap \
    target/x86_64-apple-darwin/release/turn-rhythm-tap \
    -output "$MAC_BIN_DIR/turn-rhythm-tap"
  # lipo replaces the linked slices, so re-sign ad-hoc for Apple Silicon.
  codesign --force --sign - "$MAC_BIN_DIR/turn-rhythm-tap"
  codesign --verify --strict "$MAC_BIN_DIR/turn-rhythm-tap"
  echo "built $MAC_BIN_DIR/turn-rhythm-tap (universal arm64+x86_64)"
fi

if command -v cargo-xwin >/dev/null 2>&1; then
  rustup target add x86_64-pc-windows-msvc >/dev/null
  cargo xwin build --release --target x86_64-pc-windows-msvc
  cp target/x86_64-pc-windows-msvc/release/turn-rhythm-tap.exe "$WIN_BIN_DIR/turn-rhythm-tap.exe"
  echo "built $WIN_BIN_DIR/turn-rhythm-tap.exe"
else
  echo "cargo-xwin not installed; skipping Windows build (cargo install cargo-xwin)" >&2
fi
