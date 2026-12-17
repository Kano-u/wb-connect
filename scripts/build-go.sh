#!/usr/bin/env bash
# Build the standalone Go services (wbexec + edge-helper) for the target OS.
#
# Default target is Linux/amd64 because sandboxes are Linux. Set GOOS/GOARCH to
# override (for example GOOS=linux GOARCH=arm64).
set -euo pipefail

ROOT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
GO_BIN="${GO_BIN:-go}"
TARGET_OS="${GOOS:-linux}"
TARGET_ARCH="${GOARCH:-amd64}"
OUT_DIR="$ROOT_DIR/connect/bin"

if ! command -v "$GO_BIN" >/dev/null 2>&1; then
  if [[ -x "$OUT_DIR/wbexec" && -x "$OUT_DIR/edge-helper" ]]; then
    echo "go not found; using existing Go binaries in $OUT_DIR"
    exit 0
  fi
  echo "ERROR: go not found and no prebuilt binaries in $OUT_DIR" >&2
  echo "Install Go (1.22+) or copy prebuilt connect/bin/{wbexec,edge-helper}." >&2
  exit 1
fi

mkdir -p "$OUT_DIR"
(
  cd "$ROOT_DIR/connect"
  GOOS="$TARGET_OS" GOARCH="$TARGET_ARCH" CGO_ENABLED=0 \
    "$GO_BIN" build -trimpath -ldflags="-s -w" -o "$OUT_DIR/wbexec" ./cmd/wbexec
  GOOS="$TARGET_OS" GOARCH="$TARGET_ARCH" CGO_ENABLED=0 \
    "$GO_BIN" build -trimpath -ldflags="-s -w" -o "$OUT_DIR/edge-helper" ./cmd/edge-helper
)
chmod 755 "$OUT_DIR/wbexec" "$OUT_DIR/edge-helper"
echo "built Go binaries ($TARGET_OS/$TARGET_ARCH): $OUT_DIR/wbexec, $OUT_DIR/edge-helper"
