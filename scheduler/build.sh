#!/bin/bash
# Test, build and install compute, computed and compute-gate into ~/.local/bin (or $BIN). Each program is replaced in one step,
# and nothing is replaced if a test fails. Needs Go and a C compiler (for SQLite).
set -euo pipefail
cd "$(dirname "$0")"
out="${BIN:-$HOME/.local/bin}"
COMPUTE_POOL_CONFIG=/dev/null go vet ./...
COMPUTE_POOL_CONFIG=/dev/null go test ./...
mkdir -p "$out"
tmp=$(mktemp -d "$out/.build.XXXXXX")
trap 'rm -rf "$tmp"' EXIT
go build -trimpath -ldflags "-s -w" -o "$tmp/" ./cmd/...
for f in "$tmp"/*; do
  mv -f "$f" "$out/"
  echo "installed $out/$(basename "$f")"
done
