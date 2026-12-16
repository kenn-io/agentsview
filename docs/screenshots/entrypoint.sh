#!/usr/bin/env bash
set -euo pipefail
umask 077

export AGENTSVIEW_TELEMETRY_ENABLED=0
export AGENTSVIEW_NO_DAEMON=1
export AGENTSVIEW_DATA_DIR=/state/sqlite
export AGENTSVIEW_FIXED_NOW="$SCREENSHOT_NOW"
export TZ=UTC
APP=/application/agentsview
PORT=8090
PG_PORT=8091
mkdir -p /state/home /state/sqlite /state/pg /work/tests
# Step timings for the job's trace: span <TAB> name <TAB> start ns <TAB> end ns <TAB> attributes.
install -m 600 -o "$CAPTURE_UID" -g "$CAPTURE_GID" /dev/null /result/spans.tsv
span() {
  printf 'span\t%s\t%s\t%s\t%s\n' "$1" "$2" "$(date +%s%N)" "${3:-"{}"}" >> /result/spans.tsv
}
# Record the machine this capture ran on, so step timings can be compared
# across workers: CPUs, memory, and disk flush latency where state lives.
t=$(date +%s%N)
span environment "$t" "$(python3 /capture/probe.py /state /var/lib/postgresql)"
INSTALL_ID='11111111111141118111111111111111'
printf '%s\n' "$INSTALL_ID" > /state/sqlite/telemetry-install-id
printf '%s %s\n' "$INSTALL_ID" "$SCREENSHOT_NOW" > /state/sqlite/telemetry-install-created
printf '%s\n' "$INSTALL_ID" > /state/pg/telemetry-install-id
printf '%s %s\n' "$INSTALL_ID" "$SCREENSHOT_NOW" > /state/pg/telemetry-install-created
printf '%s\n' 'local_machine_name = "dev-laptop"' > /state/sqlite/config.toml
cp /capture/playwright.config.ts /capture/global-setup.ts /work/
cp /capture/tests/*.ts /work/tests/
ln -s /opt/playwright/node_modules /work/node_modules
cd /work

SERVER_PID=""
PG_SERVER_PID=""
cleanup() {
  for pid in "$SERVER_PID" "$PG_SERVER_PID"; do
    if [[ -n "$pid" ]]; then kill "$pid" 2>/dev/null || true; fi
  done
}
trap cleanup EXIT
cmp /capture/package-lock.json /opt/playwright/package-lock.json
node -e 'const p = require("playwright"); const c = require("child_process"); console.log(JSON.stringify({node: process.version, playwright: require("playwright/package.json").version, browser: c.execFileSync(p.chromium.executablePath(), ["--version"], {encoding:"utf8"}).trim()}));' > /result/runtime.json
chown "$CAPTURE_UID:$CAPTURE_GID" /result/runtime.json

wait_ready() {
  local port="$1"
  local pid="$2"
  for _ in $(seq 1 60); do
    kill -0 "$pid" || return 1
    if curl -fsS "http://127.0.0.1:$port/api/v1/stats" > /dev/null 2>&1; then
      return 0
    fi
    sleep 1
  done
  echo "Application did not become ready on port $port" >&2
  return 1
}

# Discover configurable providers from this exact application, with empty state
# and no background sync. No host home or provider variables enter the container.
t=$(date +%s%N)
"$APP" serve --port "$PORT" --no-sync --no-browser --no-update-check &
SERVER_PID=$!
wait_ready "$PORT" "$SERVER_PID"
curl -fsS "http://127.0.0.1:$PORT/api/v1/settings" > /state/providers.json
kill "$SERVER_PID"
wait "$SERVER_PID" || true
SERVER_PID=""
span "discover providers" "$t"
python3 /capture/fixture.py configure /corpus/manifest.json /state/sqlite/config.toml \
  --settings /state/providers.json
python3 /capture/fixture.py pin-metadata /corpus/manifest.json /state/sqlite/sessions.db
t=$(date +%s%N)
# CPU time against wall time shows whether sync computes or waits. The worker
# owns the file from the start, so it stays readable if sync fails.
install -m 600 -o "$CAPTURE_UID" -g "$CAPTURE_GID" /dev/null /result/sync-cpu.pprof
"$APP" sync --cpuprofile /result/sync-cpu.pprof
span sync "$t"
t=$(date +%s%N)
python3 /capture/fixture.py apply /corpus/manifest.json /state/sqlite/sessions.db
span "apply fixtures" "$t"

PG_URL='postgres://agentsview@127.0.0.1:5432/agentsview?sslmode=disable'
cat >> /state/sqlite/config.toml <<TOML

[pg]
url = "$PG_URL"
machine_name = "dev-laptop"
allow_insecure = true
TOML
cat > /state/pg/config.toml <<TOML
local_machine_name = "dev-laptop"
cursor_secret = "QUFBQUFBQUFBQUFBQUFBQUFBQUFBQUFBQUFBQUFBQUE="
[pg]
url = "$PG_URL"
machine_name = "dev-laptop"
allow_insecure = true
TOML
# Only the machine-labels capture reads PostgreSQL, so fill it in the
# background while the other captures run; that capture waits for it. The push
# reads its own copy of the finished archive, so it neither routes through the
# capture server nor competes with it for the archive.
cp -a /state/sqlite /state/pg-source
PG_FAILED=/work/pg-setup-failed
(
  # The machine-labels capture stops waiting as soon as this marker exists:
  # setup failed, or the PostgreSQL server stopped.
  trap 'touch "$PG_FAILED"' EXIT
  t=$(date +%s%N)
  PG_VER=$(pg_lsclusters -h | awk 'NR == 1 {print $1}')
  [[ -n "$PG_VER" ]] || { echo 'No PostgreSQL cluster found' >&2; exit 1; }
  pg_ctlcluster "$PG_VER" main start
  su postgres -c 'createuser agentsview'
  su postgres -c 'createdb -O agentsview agentsview'
  span "start postgresql" "$t"
  t=$(date +%s%N)
  AGENTSVIEW_DATA_DIR=/state/pg-source "$APP" pg push
  span "pg push" "$t"
  psql -U agentsview -h 127.0.0.1 -d agentsview -q -v ON_ERROR_STOP=1 -v ref_now="$SCREENSHOT_NOW" <<'SQL'
SET search_path TO agentsview;
UPDATE sessions SET machine = 'work-desktop'
WHERE id IN (
  SELECT id FROM sessions ORDER BY created_at DESC, id ASC
  LIMIT GREATEST(1, (SELECT COUNT(*) / 3 FROM sessions))
);
UPDATE sessions SET updated_at = :'ref_now'::timestamptz;
SQL
  AGENTSVIEW_DATA_DIR=/state/pg "$APP" pg serve --port "$PG_PORT" --no-browser
) &
PG_SERVER_PID=$!

t=$(date +%s%N)
"$APP" serve --port "$PORT" --no-sync --no-browser --no-update-check &
SERVER_PID=$!
wait_ready "$PORT" "$SERVER_PID"
if curl -fsS -D - "http://127.0.0.1:$PORT/api/v1/stats" -o /dev/null \
  | grep -qi '^X-Agentsview-Archive-Stale: true'; then
  echo 'Screenshot archive still needs a rebuild' >&2
  exit 1
fi
"$APP" usage daily --no-sync --timezone "$SCREENSHOT_TIMEZONE" --since 90d > /dev/null
span "start servers" "$t"

# Write browser artifacts as the worker, including when a container is killed.
mkdir -p /work/home
chown -R "$CAPTURE_UID:$CAPTURE_GID" /work
t=$(date +%s%N)
status=0
PG_BASE_URL="http://127.0.0.1:$PG_PORT" PG_SETUP_FAILED="$PG_FAILED" \
  PLAYWRIGHT_JSON_OUTPUT_NAME=/result/playwright.json \
  setpriv --reuid="$CAPTURE_UID" --regid="$CAPTURE_GID" --clear-groups \
    env HOME=/work/home node /opt/playwright/node_modules/@playwright/test/cli.js test \
    --reporter=list,json || status=$?
span playwright "$t" "{\"status\": \"$([[ $status == 0 ]] && echo ok || echo failed)\", \"exit_code\": $status}"
exit "$status"
