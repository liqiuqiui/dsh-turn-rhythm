#!/bin/sh
# Builds both prebuilt helpers straight into plugin/bin/ via the repo script.
exec "$(cd "$(dirname "$0")/.." && pwd)/scripts/build-native.sh" "$@"
