#!/usr/bin/env bash
set -u

SMIDJA_ROOT="$(cd "$(dirname "$0")/.." && pwd)"
TEAMS_ROOT="${ENVAI_TEAMS_ROOT:-$SMIDJA_ROOT/../envai-teams}"
CACHE="${SMIDJA_INTEROP_CACHE:-$HOME/.cache/smidja-local-verify}"
RUN_DIR="$CACHE/run-$$-$(date +%Y%m%d%H%M%S)"
mkdir -p "$RUN_DIR/tmp"
export SMIDJA_INTEROP_WORKSPACE_PARENT="$HOME/smidja-local-verify-workspaces"
mkdir -p "$SMIDJA_INTEROP_WORKSPACE_PARENT"
export TMPDIR="$RUN_DIR/tmp"
export GOTMPDIR="$RUN_DIR/tmp"

echo "smidja: $SMIDJA_ROOT"
echo "teams:  $TEAMS_ROOT"
echo "run:    $RUN_DIR"

if [ ! -d "$TEAMS_ROOT/apps/execution-plane/internal/gateway" ]; then
  echo "error: Envai Teams worktree not found at $TEAMS_ROOT (set ENVAI_TEAMS_ROOT)" >&2
  exit 2
fi

SMIDJA_FIXTURE="$SMIDJA_ROOT/internal/manager/testdata/local_first_interop_fixture.json"
TEAMS_FIXTURE="$TEAMS_ROOT/apps/execution-plane/internal/gateway/testdata/local_first_interop_fixture.json"
if [ ! -f "$TEAMS_FIXTURE" ]; then
  echo "error: Teams interop fixture not found at $TEAMS_FIXTURE" >&2
  exit 2
fi
SMIDJA_HASH="$(sha256sum "$SMIDJA_FIXTURE" | cut -d' ' -f1)"
TEAMS_HASH="$(sha256sum "$TEAMS_FIXTURE" | cut -d' ' -f1)"
if [ "$SMIDJA_HASH" != "$TEAMS_HASH" ]; then
  echo "error: interop fixtures differ: smidja=$SMIDJA_HASH teams=$TEAMS_HASH" >&2
  exit 1
fi
echo "fixture sha256: $SMIDJA_HASH"

(cd "$TEAMS_ROOT/apps/execution-plane" && ENVAI_INTEROP_HARNESS=1 ENVAI_INTEROP_DIR="$RUN_DIR" go test ./internal/gateway/ -run '^TestLocalFirstInteropHarness$' -count=1 -timeout 300s -v) >"$RUN_DIR/teams.log" 2>&1 &
TEAMS_PID=$!

ready_deadline=$((SECONDS + 180))
while [ ! -f "$RUN_DIR/ready.json" ]; do
  if ! kill -0 "$TEAMS_PID" 2>/dev/null; then
    echo "error: Teams harness exited before ready" >&2
    cat "$RUN_DIR/teams.log" >&2
    exit 1
  fi
  if [ "$SECONDS" -ge "$ready_deadline" ]; then
    echo "error: timed out waiting for Teams harness ready file" >&2
    cat "$RUN_DIR/teams.log" >&2
    kill "$TEAMS_PID" 2>/dev/null || true
    exit 1
  fi
  sleep 1
done
echo "teams harness ready"

(cd "$SMIDJA_ROOT" && SMIDJA_INTEROP_DIR="$RUN_DIR" go test ./internal/manager/ -run '^TestLocalFirstInteropHarness$' -count=1 -timeout 300s -v) >"$RUN_DIR/smidja.log" 2>&1
SMIDJA_CODE=$?
cat "$RUN_DIR/smidja.log"

if [ ! -f "$RUN_DIR/smidja-done.json" ]; then
  printf '{"ok":false,"private_sentinels":[],"approved_sentinels":[]}\n' >"$RUN_DIR/smidja-done.json"
  echo "error: smidja side produced no done file (exit $SMIDJA_CODE)" >&2
fi

wait_deadline=$((SECONDS + 180))
while kill -0 "$TEAMS_PID" 2>/dev/null; do
  if [ "$SECONDS" -ge "$wait_deadline" ]; then
    echo "error: timed out waiting for Teams harness" >&2
    kill "$TEAMS_PID" 2>/dev/null || true
    break
  fi
  sleep 1
done
wait "$TEAMS_PID"
TEAMS_CODE=$?
cat "$RUN_DIR/teams.log"

if [ "$SMIDJA_CODE" -ne 0 ] || [ "$TEAMS_CODE" -ne 0 ]; then
  echo "FAIL smidja=$SMIDJA_CODE teams=$TEAMS_CODE logs under $RUN_DIR" >&2
  exit 1
fi
echo "PASS two-repository local-first interop harness (logs under $RUN_DIR)"
