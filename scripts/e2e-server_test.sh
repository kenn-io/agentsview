#!/usr/bin/env bash
set -euo pipefail

ROOT="$(cd "$(dirname "$0")/.." && pwd)"
TEST_TMP="$(mktemp -d)"
trap 'rm -rf "$TEST_TMP"' EXIT

FIXTURE="$TEST_TMP/testfixture"
SERVER="$TEST_TMP/agentsview"
ARGS_FILE="$TEST_TMP/server-args"
FIXTURE_MARKER="$TEST_TMP/fixture-ran"

# The quoted variables below belong to the generated fixture scripts and must
# expand only when those scripts run.
# shellcheck disable=SC2016
printf '%s\n' \
    '#!/usr/bin/env bash' \
    'set -euo pipefail' \
    ': > "${E2E_TEST_FIXTURE_MARKER:?}"' \
    ': > "${2:?missing fixture output path}"' \
    > "$FIXTURE"
cat > "$SERVER" <<'EOF'
#!/usr/bin/env bash
set -euo pipefail
dir="$(dirname "$0")"
[[ -d "$HOME" && "$HOME" == "$dir/run/"* && "$USERPROFILE" == "$HOME" ]] || exit 1
[[ -z "${T3CODE_HOME-}" && -z "${XDG_DATA_HOME-}" && -z "${CLAUDE_PROJECTS_DIR-}" ]] || exit 1
if [[ -f "$dir/wait" ]]; then
    pid_file="$dir/server-pid"
    if [[ -n "${AGENTSVIEW_AUTH_TOKEN-}" ]]; then
        pid_file="$dir/auth-server-pid"
    fi
    printf '%s\n' "$$" > "$pid_file.tmp"
    mv "$pid_file.tmp" "$pid_file"
    exec sleep 600
fi
printf '%s\n' "$@" > "$dir/server-args"
EOF
chmod +x "$FIXTURE" "$SERVER"

# e2e-server.sh makes its data dir under TMPDIR, which must be empty again once
# the script has exited.
RUN_TMP="$TEST_TMP/run"
mkdir "$RUN_TMP"

common_env=(
    "TMPDIR=$RUN_TMP"
    "E2E_PREBUILT_FIXTURE=$FIXTURE"
    "E2E_PREBUILT_SERVER=$SERVER"
    "AGENTSVIEW_E2E_AUTH_PORT="
    "HOME=$TEST_TMP"
    "USERPROFILE=$TEST_TMP"
    "T3CODE_HOME=$TEST_TMP/t3"
    "XDG_DATA_HOME=$TEST_TMP/data"
    "CLAUDE_PROJECTS_DIR=$TEST_TMP/projects"
    "E2E_TEST_FIXTURE_MARKER=$FIXTURE_MARKER"
)

assert_server_port() {
    local want="$1"
    local args=()
    while IFS= read -r arg; do
        args[${#args[@]}]="$arg"
    done < "$ARGS_FILE"
    local i
    for ((i = 0; i + 1 < ${#args[@]}; i++)); do
        if [[ "${args[$i]}" == "--port" && "${args[$((i + 1))]}" == "$want" ]]; then
            return
        fi
    done
    printf 'server args did not contain --port %s: %s\n' "$want" "${args[*]}" >&2
    exit 1
}

assert_run_tmp_empty() {
    local leftovers
    leftovers="$(ls -A "$RUN_TMP")"
    if [[ -n "$leftovers" ]]; then
        printf 'e2e-server.sh left files in TMPDIR: %s\n' "$leftovers" >&2
        exit 1
    fi
}

run_valid() {
    local mode="$1"
    local value="$2"
    local want="$3"
    rm -f "$ARGS_FILE" "$FIXTURE_MARKER"
    if [[ "$mode" == "unset" ]]; then
        env -u AGENTSVIEW_E2E_PORT "${common_env[@]}" \
            bash "$ROOT/scripts/e2e-server.sh" > "$TEST_TMP/stdout" 2> "$TEST_TMP/stderr"
    else
        env "${common_env[@]}" "AGENTSVIEW_E2E_PORT=$value" \
            bash "$ROOT/scripts/e2e-server.sh" > "$TEST_TMP/stdout" 2> "$TEST_TMP/stderr"
    fi
    test -f "$FIXTURE_MARKER"
    assert_server_port "$want"
    assert_run_tmp_empty
}

run_invalid() {
    local value="$1"
    rm -f "$ARGS_FILE" "$FIXTURE_MARKER"
    if env "${common_env[@]}" "AGENTSVIEW_E2E_PORT=$value" \
        bash "$ROOT/scripts/e2e-server.sh" > "$TEST_TMP/stdout" 2> "$TEST_TMP/stderr"; then
        printf 'expected invalid AGENTSVIEW_E2E_PORT=%q to fail\n' "$value" >&2
        exit 1
    fi
    grep -q 'AGENTSVIEW_E2E_PORT must be an integer from 1 to 65535' \
        "$TEST_TMP/stderr"
    if [[ -e "$FIXTURE_MARKER" || -e "$ARGS_FILE" ]]; then
        printf 'invalid port %q reached the fixture or server\n' "$value" >&2
        exit 1
    fi
    assert_run_tmp_empty
}

# CI and Playwright stop the script with SIGTERM while the server is running.
run_terminated() {
    local pid_file="$TEST_TMP/server-pid" auth_pid_file="$TEST_TMP/auth-server-pid"
    rm -f "$ARGS_FILE" "$FIXTURE_MARKER" "$pid_file" "$auth_pid_file"
    touch "$TEST_TMP/wait"
    env "${common_env[@]}" \
        AGENTSVIEW_E2E_AUTH_PORT=48124 AGENTSVIEW_E2E_AUTH_TOKEN=test-token \
        bash "$ROOT/scripts/e2e-server.sh" > "$TEST_TMP/stdout" 2> "$TEST_TMP/stderr" &
    local script_pid=$!
    local tries=0
    until [[ -s "$pid_file" && -s "$auth_pid_file" ]]; do
        if ! kill -0 "$script_pid" 2> /dev/null || ((++tries > 100)); then
            printf 'server stub did not start\n' >&2
            cat "$TEST_TMP/stderr" >&2
            kill -TERM "$script_pid" 2> /dev/null || true
            wait "$script_pid" 2> /dev/null || true
            exit 1
        fi
        sleep 0.1
    done
    kill -TERM "$script_pid"
    local status=0
    wait "$script_pid" || status=$?
    if [[ "$status" -ne 143 ]]; then
        printf 'expected exit status 143 after SIGTERM, got %s\n' "$status" >&2
        exit 1
    fi
    local server_pid
    for server_pid in "$(cat "$pid_file")" "$(cat "$auth_pid_file")"; do
        if kill -0 "$server_pid" 2> /dev/null; then
            kill -KILL "$server_pid"
            printf 'e2e-server.sh left server %s running after SIGTERM\n' "$server_pid" >&2
            exit 1
        fi
    done
    assert_run_tmp_empty
}

run_valid unset "" 8090
run_valid set "" 8090
run_valid set 48123 48123

for invalid in 0 -1 65536 1.5 abc " 80 "; do
    run_invalid "$invalid"
done

run_terminated

printf 'e2e server port tests passed\n'
