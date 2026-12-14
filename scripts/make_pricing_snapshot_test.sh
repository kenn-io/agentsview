#!/bin/bash
# Behavioral tests verifying that Makefile Go, desktop, and E2E targets
# automatically restore the LiteLLM pricing snapshot before running.
set -euo pipefail

REPO_ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"

fail() {
    echo "FAIL: $*" >&2
    exit 1
}

tmpdir="$(mktemp -d)"
trap 'rm -rf "$tmpdir"' EXIT

fakebin="$tmpdir/bin"
mkdir -p "$fakebin"
cat > "$fakebin/go" <<'EOF'
#!/bin/sh
if [ "${1:-}" = "env" ]; then
    case "${2:-}" in
        GOPATH) printf '%s\n' "${TEST_FAKE_GOPATH:-/tmp/fake-gopath}" ;;
        GOBIN) ;;
        GOEXE) ;;
        GOFLAGS) ;;
        GOROOT) ;;
    esac
    exit 0
fi
echo "unexpected go command: $*" >&2
exit 1
EOF
chmod +x "$fakebin/go"

run_plan() {
    PATH="$fakebin:$PATH" TEST_FAKE_GOPATH="$tmpdir/go" AGENTSVIEW_GOROOT_BIN="" \
        make -C "$REPO_ROOT" -n "$@"
}

assert_restore_before() {
    local target="$1"
    local expected_cmd="$2"
    local plan restore_line cmd_line

    plan="$(run_plan "$target")"

    restore_line="$(printf '%s\n' "$plan" | grep -nF 'go run ./internal/pricing/cmd/litellm-snapshot -restore' | head -n 1 | cut -d: -f1 || true)"
    [ -n "$restore_line" ] || fail "target '$target' did not schedule pricing-snapshot restore"

    cmd_line="$(printf '%s\n' "$plan" | grep -nF "$expected_cmd" | head -n 1 | cut -d: -f1 || true)"
    [ -n "$cmd_line" ] || fail "target '$target' plan missing expected command: $expected_cmd"

    [ "$restore_line" -lt "$cmd_line" ] ||
        fail "target '$target' ran '$expected_cmd' (line $cmd_line) before pricing-snapshot restore (line $restore_line)"

    echo "PASS: $target restores pricing snapshot before '$expected_cmd'"
}

assert_restore_before build 'go build -tags fts5'
assert_restore_before build-go 'go build -tags fts5'
assert_restore_before build-release 'go build -tags fts5'
assert_restore_before homebrew 'go build -tags fts5'
assert_restore_before desktop-dev 'npm run tauri:dev'
assert_restore_before desktop-build 'npm run tauri:build'
assert_restore_before desktop-macos-app 'npm run tauri:build:macos-app'
assert_restore_before desktop-macos-dmg 'npm run tauri:build:macos-dmg'
assert_restore_before desktop-windows-installer 'npm run tauri:build:windows'
assert_restore_before desktop-linux-appimage 'npm run tauri:build:linux'
assert_restore_before test 'go test'
assert_restore_before test-short 'go test'
assert_restore_before bench-pg-usage-run 'go test -tags "fts5,pgtest"'
assert_restore_before test-postgres-tool-search-run 'go test -tags "fts5,pgtest"'
assert_restore_before test-postgres-run 'go test -tags "fts5,pgtest"'
assert_restore_before test-clickhouse-run 'go test -tags "fts5,chtest"'
assert_restore_before e2e 'npx playwright test'
assert_restore_before vet 'go vet -tags fts5'
assert_restore_before lint-golangci './custom-gcl run --fix ./...'
assert_restore_before lint-golangci-ci './custom-gcl run ./...'
assert_restore_before lint-huma 'huma-check -fix=false ./...'
assert_restore_before nilaway './custom-gcl run --config .golangci.nilaway.yml ./...'
assert_restore_before tidy 'go mod tidy'
assert_restore_before release 'go build -tags fts5'

# build-go skips the frontend build while still ensuring the embed stub dir.
build_go_plan="$(run_plan build-go)"
if grep -Fq 'npm run build' <<< "$build_go_plan"; then
    fail "build-go unexpectedly runs frontend build"
fi
grep -Fq 'internal/web/dist/.keep' <<< "$build_go_plan" ||
    fail "build-go did not ensure internal/web/dist/.keep"
echo "PASS: build-go skips frontend rebuild and ensures embed dir"

# Focused test and test-short invocations forward TEST_PACKAGES and TEST_ARGS
# after restoring the pricing snapshot.
for target in test test-short; do
    focused_plan="$(run_plan "$target" TEST_PACKAGES=./internal/pricing TEST_ARGS='-run ^TestFallback$')"
    restore_line="$(grep -nF 'go run ./internal/pricing/cmd/litellm-snapshot -restore' <<< "$focused_plan" | head -n 1 | cut -d: -f1 || true)"
    [ -n "$restore_line" ] || fail "focused '$target' did not restore pricing snapshot"
    cmd_line="$(grep -nF './internal/pricing -run ^TestFallback$' <<< "$focused_plan" | head -n 1 | cut -d: -f1 || true)"
    [ -n "$cmd_line" ] || fail "focused '$target' did not forward TEST_PACKAGES and TEST_ARGS"
    [ "$restore_line" -lt "$cmd_line" ] ||
        fail "focused '$target' ran go test before pricing-snapshot restore"
    if [ "$target" = "test-short" ]; then
        grep -Fq './internal/pricing -run ^TestFallback$ -short' <<< "$focused_plan" ||
            fail "focused test-short lost -short flag"
    fi
    echo "PASS: focused $target restores pricing snapshot and forwards TEST_PACKAGES/TEST_ARGS"
done
