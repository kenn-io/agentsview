#!/usr/bin/env bash
set -euo pipefail

ROOT="$(cd "$(dirname "$0")/.." && pwd)"
TEST_TMP="$(mktemp -d)"
trap 'rm -rf "$TEST_TMP"' EXIT
while IFS= read -r name; do unset "$name"; done < <(env | sed -n 's/^\(GIT_[A-Z_]*\)=.*/\1/p')
export GIT_CONFIG_GLOBAL="$TEST_TMP/gitconfig" GIT_CONFIG_NOSYSTEM=1
: > "$GIT_CONFIG_GLOBAL"
REPO="$TEST_TMP/repo"
mkdir "$REPO"
cd "$REPO"
git init -q .
git config user.name test
git config user.email test@example.com

commit() {
    git add -A
    git commit -qm "$1"
}

check() {
    local want="$1" what="$2" got
    commit "$what"
    got="$(bash "$ROOT/scripts/windows-lint-needed.sh" HEAD^)"
    if [[ "$got" != "$want" ]]; then
        printf '%s: got %s, want %s\n' "$what" "$got" "$want" >&2
        exit 1
    fi
}

mkdir -p internal/a docs
printf 'package a\n' > internal/a/a.go
printf '//go:build !linux\n\npackage a\n' > internal/a/other.go
printf '//go:build linux\n\npackage a\n' > internal/a/linux.go
commit base

printf '\nvar A = 1\n' >> internal/a/a.go
check false 'ordinary Go file'
printf 'text\n' > docs/x.md
check false 'documentation'
printf 'package a\n' > internal/a/a_windows.go
check true 'new Windows file'
printf '\nvar W = 1\n' >> internal/a/a_windows.go
check true 'edited Windows file'
rm internal/a/a_windows.go
check true 'removed Windows file'
printf '\nvar O = 1\n' >> internal/a/other.go
check true 'file excluded from Linux'
printf 'package a\n' > internal/a/other.go
check true 'removed build constraint'
printf '\nvar L = 1\n' >> internal/a/linux.go
check false 'Linux-only file'
printf '//go:build !windows\n\npackage a\n' > internal/a/posix.go
check false 'file excluded from Windows'
printf 'module example.com/a\n' > go.mod
check true 'module file'

printf 'windows lint scope tests passed\n'
