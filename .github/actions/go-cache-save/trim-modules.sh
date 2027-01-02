#!/usr/bin/env bash
# Shrink GOMODCACHE to the modules that go.mod and tools/go.mod select. A cache
# restored after a go.sum change still holds the versions from before it.
set -euo pipefail

modules="$(go env GOMODCACHE)"
keep="$(mktemp)"
trap 'rm -f "$keep"' EXIT
for file in go.mod tools/go.mod; do
  go list -modfile="$file" -m -f '{{.Dir}}' all
done | sed '/^$/d' > "$keep"
# Go prints Windows paths with backslashes and find prints slashes. Without the
# same form on both sides, no path matches and every module is deleted.
if [ "${RUNNER_OS:-}" = 'Windows' ]; then
  modules="$(cygpath -u "$modules")"
  cygpath -u -f "$keep" > "$keep.unix"
  mv "$keep.unix" "$keep"
fi

# A module directory is named path@version. The cache directory holds downloads.
find "$modules" -path "$modules/cache" -prune -o -type d -name '*@*' -prune -print |
  awk 'FILENAME == ARGV[1] { keep[$0]; next } !($0 in keep) { printf "%s%c", $0, 0 }' "$keep" - |
  while IFS= read -r -d '' dir; do
    chmod -R u+w "$dir"
    rm -rf "$dir"
  done

# Go reads an unpacked module without its zip file. Only `go mod download` wants
# the zip, and fetches it again.
find "$modules/cache/download" -name '*.zip' -delete
