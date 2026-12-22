#!/usr/bin/env bash
# Print true when a change can affect what only the Windows lint job checks.
# The Linux lint job covers every file that also builds on Linux, so Windows
# lint matters for files that build only on Windows and for the lint setup.
#
# Usage: windows-lint-needed.sh BASE
# Compares BASE with HEAD in the current repository.
set -euo pipefail

base=$1
changed=$(git diff --name-only --no-renames "$base" HEAD)

while IFS= read -r file; do
    case "$file" in
    '') continue ;;
    go.mod | go.sum | Makefile | .golangci.yml | .golangci.overlay.yml | .custom-gcl.yml | \
        tools/* | .github/workflows/ci.yml | .github/actions/* | scripts/windows-lint-needed.sh | \
        *_windows.go | *_windows_test.go | *_windows_*.go)
        echo true
        exit 0
        ;;
    *.go)
        # A constraint can be added or removed, so look at both versions.
        for revision in "$base" HEAD; do
            # A file that excludes Windows never reaches this job.
            if git show "$revision:$file" 2>/dev/null | grep -E '^//go:build .*(windows|!)' | grep -qv '!windows'; then
                echo true
                exit 0
            fi
        done
        ;;
    esac
done <<< "$changed"
echo false
