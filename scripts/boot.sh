#!/usr/bin/env bash
# Start and watch the wb-connect stack.
# Suitable as the WorkBuddy deployment start command:
#
#   bash scripts/boot.sh          # foreground watchdog loop
#   bash scripts/boot.sh once     # start once and exit
#
# If /workspace/etc/wb.env does not exist yet, bootstrap it first. The loop is
# idempotent: wbstack start re-renders config and only starts missing processes.
set -euo pipefail

ROOT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
CONFIG="${WB_STACK_CONFIG:-/workspace/etc/wb.env}"
PYTHON_BIN="${PYTHON_BIN:-python3}"
MODE="${1:-watch}"

ensure_stack() {
  if [[ ! -f "$CONFIG" ]]; then
    echo "[boot] no config at $CONFIG; running bootstrap.sh"
    SANDBOX_HOST="${SANDBOX_HOST:-localhost}" bash "$ROOT_DIR/scripts/bootstrap.sh"
    return 0
  fi
  if [[ ! -x "$ROOT_DIR/connect/bin/wbexec" || ! -x "$ROOT_DIR/connect/bin/edge-helper" ]]; then
    bash "$ROOT_DIR/scripts/build-go.sh"
  fi
  "$PYTHON_BIN" "$ROOT_DIR/bin/wbstack" --config "$CONFIG" start
}

if [[ "$MODE" == "once" ]]; then
  ensure_stack
  "$PYTHON_BIN" "$ROOT_DIR/bin/wbstack" --config "$CONFIG" status
  exit 0
fi

trap 'exit 0' TERM INT
while true; do
  ensure_stack || echo "[boot] ensure_stack failed; retrying in 30s" >&2
  sleep 30 &
  wait $! || true
done
