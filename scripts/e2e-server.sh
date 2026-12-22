#!/usr/bin/env bash
set -euo pipefail

ROOT="$(cd "$(dirname "$0")/.." && pwd)"
# shellcheck source=SCRIPTDIR/lib/go-toolchain.sh
. "$ROOT/scripts/lib/go-toolchain.sh"
TMPDIR="$(mktemp -d)"
# The servers run as children rather than through exec, so this shell is still
# here to stop them and remove their data dir when it is told to exit.
server_pids=()
cleanup() {
  if [[ ${#server_pids[@]} -gt 0 ]]; then
    kill -TERM "${server_pids[@]}" 2>/dev/null || true
    wait "${server_pids[@]}" 2>/dev/null || true
  fi
  rm -rf "$TMPDIR"
}
trap cleanup EXIT
trap 'exit 130' INT
trap 'exit 143' TERM

DB_PATH="$TMPDIR/sessions.db"
EMPTY_DIR="$TMPDIR/empty"
raw_e2e_port="${AGENTSVIEW_E2E_PORT-}"
if [[ -z "$raw_e2e_port" ]]; then
  E2E_PORT=8090
elif [[ ! "$raw_e2e_port" =~ ^[0-9]+$ ]]; then
  printf 'AGENTSVIEW_E2E_PORT must be an integer from 1 to 65535 (got %q)\n' \
    "$raw_e2e_port" >&2
  exit 1
else
  normalized_e2e_port="${raw_e2e_port#"${raw_e2e_port%%[!0]*}"}"
  if [[ -z "$normalized_e2e_port" ]]; then
    normalized_e2e_port=0
  fi
  if [[ ${#normalized_e2e_port} -gt 5 ]]; then
    printf 'AGENTSVIEW_E2E_PORT must be an integer from 1 to 65535 (got %q)\n' \
      "$raw_e2e_port" >&2
    exit 1
  fi
  E2E_PORT=$((10#$normalized_e2e_port))
  if [[ "$E2E_PORT" -lt 1 || "$E2E_PORT" -gt 65535 ]]; then
    printf 'AGENTSVIEW_E2E_PORT must be an integer from 1 to 65535 (got %q)\n' \
      "$raw_e2e_port" >&2
    exit 1
  fi
fi
mkdir -p "$EMPTY_DIR"

# Use pre-built binaries if available (CI sets these),
# otherwise build from source (local dev).
FIXTURE="${E2E_PREBUILT_FIXTURE:-}"
SERVER="${E2E_PREBUILT_SERVER:-}"
PRICING_SNAPSHOT_RESTORED=0

restore_pricing_snapshot() {
    if [ "$PRICING_SNAPSHOT_RESTORED" -eq 1 ]; then
        return
    fi

    (cd "$ROOT" && go run ./internal/pricing/cmd/litellm-snapshot -restore)
    PRICING_SNAPSHOT_RESTORED=1
}

if [ -n "$FIXTURE" ] && [ -f "$FIXTURE" ] && [ -x "$FIXTURE" ]; then
    echo "Using pre-built fixture: $FIXTURE"
else
    echo "Building test fixture..."
    restore_pricing_snapshot
    FIXTURE="$TMPDIR/testfixture"
    CGO_ENABLED=1 go build -tags fts5 \
      -o "$FIXTURE" "$ROOT/cmd/testfixture"
fi
"$FIXTURE" -out "$DB_PATH"

if [ -n "$SERVER" ] && [ -f "$SERVER" ] && [ -x "$SERVER" ]; then
    echo "Using pre-built server: $SERVER"
else
    echo "Building server..."
    restore_pricing_snapshot
    SERVER="$TMPDIR/agentsview"
    cd "$ROOT/frontend" && \
      VITE_PROJECT_MAPPING_WORKSPACE="${VITE_PROJECT_MAPPING_WORKSPACE:-true}" \
      bun run build
    rm -rf "$ROOT/internal/web/dist"
    cp -r "$ROOT/frontend/dist" "$ROOT/internal/web/dist"
    printf '%s\n' \
      'keep embed dir for generated frontend assets' \
      > "$ROOT/internal/web/dist/.keep"
    CGO_ENABLED=1 go build -tags fts5 \
      -o "$SERVER" "$ROOT/cmd/agentsview"
fi

# Run server with test DB, no sync dirs, fixed port. Every agent dir override
# must point at EMPTY_DIR so the server never discovers real sessions on the
# host. The list is derived from the parser registry (the EnvVar fields in
# internal/parser/types.go), so registering a new agent cannot silently
# reintroduce a discovery leak by leaving its dir env var pointed at the host.
agent_env=("AGENTSVIEW_DATA_DIR=$TMPDIR")
while IFS= read -r agent_var; do
  agent_env+=("$agent_var=$EMPTY_DIR")
done < <(grep -oE 'EnvVar:[[:space:]]*"[A-Z0-9_]+"' "$ROOT/internal/parser/types.go" \
  | grep -oE '"[A-Z0-9_]+"' | tr -d '"' | sort -u)

# Sanity floor: a stale grep (e.g. types.go reformatted) would yield an empty
# list and silently re-leak host sessions. The registry has dozens of agents;
# far fewer than this means the parse broke, so fail loudly instead.
min_agent_dirs=10
if [ "${#agent_env[@]}" -le "$min_agent_dirs" ]; then
  echo "e2e isolation: derived only $(( ${#agent_env[@]} - 1 )) agent dir" \
    "overrides from internal/parser/types.go; registry parsing is stale" >&2
  exit 1
fi

# Optional second server that requires a bearer token, so specs can drive
# the authenticated API and event streams. It gets its own data dir and a
# copy of the fixture archive. cleanup stops it with the main server.
if [[ -n "${AGENTSVIEW_E2E_AUTH_PORT-}" ]]; then
  if [[ ! "$AGENTSVIEW_E2E_AUTH_PORT" =~ ^[1-9][0-9]{0,4}$ ]] ||
    (( AGENTSVIEW_E2E_AUTH_PORT > 65535 )); then
    printf 'AGENTSVIEW_E2E_AUTH_PORT must be an integer from 1 to 65535 (got %q)\n' \
      "$AGENTSVIEW_E2E_AUTH_PORT" >&2
    exit 1
  fi
  : "${AGENTSVIEW_E2E_AUTH_TOKEN:?AGENTSVIEW_E2E_AUTH_PORT needs AGENTSVIEW_E2E_AUTH_TOKEN}"
  AUTH_DIR="$TMPDIR/auth"
  mkdir -p "$AUTH_DIR"
  cp "$DB_PATH" "$AUTH_DIR/sessions.db"
  echo "Starting authenticated sqlite e2e server on :$AGENTSVIEW_E2E_AUTH_PORT..."
  env "${agent_env[@]}" \
    AGENTSVIEW_DATA_DIR="$AUTH_DIR" \
    AGENTSVIEW_AUTH_TOKEN="$AGENTSVIEW_E2E_AUTH_TOKEN" \
    "$SERVER" serve \
    --port "$AGENTSVIEW_E2E_AUTH_PORT" \
    --no-browser \
    --require-auth \
    --events-coalesce-interval 0 &
  server_pids+=("$!")
  # Playwright waits only for the main port. Specs that use this server
  # wait for it themselves, so it does not delay the main server.
fi
echo "Starting sqlite e2e server on :$E2E_PORT..."
env "${agent_env[@]}" "$SERVER" serve \
  --port "$E2E_PORT" \
  --no-browser &
main_pid=$!
server_pids+=("$main_pid")
wait "$main_pid"
