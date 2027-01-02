#!/usr/bin/env bash
# Runs the module cache trim of the go-cache-save action on a small module cache.
set -euo pipefail

ROOT="$(cd "$(dirname "$0")/.." && pwd)"
work="$(mktemp -d)"
if [ "${RUNNER_OS:-}" = 'Windows' ]; then work="$(cygpath -m "$work")"; fi
trap 'chmod -R u+w "$work"; rm -rf "$work"' EXIT

export GOPROXY="file:///${work#/}/proxy" GOMODCACHE="$work/modules" GOCACHE="$work/build"
export GONOSUMDB='*' GOSUMDB=off GOFLAGS=-mod=mod GOWORK=off GOTOOLCHAIN=local

# publish NAME VERSION adds a module without dependencies to the proxy.
publish() {
  local dir="$work/proxy/example.com/$1/@v" source="$work/source/example.com/$1@$2"
  mkdir -p "$dir" "$source"
  printf 'module example.com/%s\n\ngo 1.24\n' "$1" | tee "$source/go.mod" > "$dir/$2.mod"
  printf 'package %s\n' "$1" > "$source/$1.go"
  printf '{"Version":"%s"}\n' "$2" > "$dir/$2.info"
  # Go rejects a module zip with directory entries.
  python3 -c 'import sys, zipfile
with zipfile.ZipFile(sys.argv[1], "w") as z:
    for name in sys.argv[3:]:
        z.write(f"{sys.argv[2]}/{name}", name)' \
    "$dir/$2.zip" "$work/source" "example.com/$1@$2/go.mod" "example.com/$1@$2/$1.go"
  rm -rf "$work/source"
}

publish app v1.0.0
publish app v1.1.0
publish tool v1.0.0

mkdir -p "$work/repo/tools"
cd "$work/repo"
printf 'module example.com/repo\n\ngo 1.24\n\nrequire example.com/app v1.1.0\n' > go.mod
printf 'module example.com/repo/tools\n\ngo 1.24\n\nrequire example.com/tool v1.0.0\n' > tools/go.mod
go mod download example.com/app@v1.0.0 example.com/app@v1.1.0 example.com/tool@v1.0.0

fail() {
  echo "FAIL: $1" >&2
  exit 1
}
trim() { bash "$ROOT/.github/actions/go-cache-save/trim-modules.sh"; }
modules="$GOMODCACHE/example.com"

# An unreadable go.mod must not count as one that selects nothing.
mv tools/go.mod tools/saved
if trim 2> /dev/null; then fail "trim passed without tools/go.mod"; fi
[ -d "$modules/app@v1.0.0" ] || fail "trim deleted modules after an error"
mv tools/saved tools/go.mod

trim
[ ! -e "$modules/app@v1.0.0" ] || fail "kept a version that no go.mod selects"
[ -d "$modules/app@v1.1.0" ] || fail "deleted the version that go.mod selects"
[ -d "$modules/tool@v1.0.0" ] || fail "deleted the version that tools/go.mod selects"
[ -z "$(find "$GOMODCACHE/cache" -name '*.zip')" ] || fail "kept zip files"

# Go must still accept the trimmed modules without a proxy.
printf 'package repo\n\nimport _ "example.com/app"\n' > repo.go
GOPROXY=off go build ./... || fail "the trimmed module cache does not build"
echo "trim-modules: ok"
