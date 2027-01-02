#!/usr/bin/env bash
# Shrink GOMODCACHE to the modules that go.mod and tools/go.mod select. A cache
# restored after a go.sum change still holds the versions from before it.
set -euo pipefail

modules="$(go env GOMODCACHE)"
keep="$(mktemp)"
trap 'rm -f "$keep"' EXIT
for file in go.mod tools/go.mod; do
  go list -modfile="$file" -m -f '{{.Dir}}' all
done > "$keep"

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
