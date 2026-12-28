#!/usr/bin/env bash
set -euo pipefail

ROOT="$(cd "$(dirname "$0")/.." && pwd)"
TEST_TMP="$(mktemp -d)"
trap 'rm -rf "$TEST_TMP"' EXIT
while IFS= read -r name; do unset "$name"; done < <(env | sed -n 's/^\(GIT_[A-Z_]*\)=.*/\1/p')
export GIT_CONFIG_GLOBAL="$TEST_TMP/gitconfig" GIT_CONFIG_NOSYSTEM=1
# Keep detached maintenance from writing to .git during cleanup.
git config --global maintenance.auto false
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
    got="$(python3 "$ROOT/scripts/windows-lint-needed.py" HEAD^)"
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

constraint() {
    printf '//go:build %s\n\npackage a\n' "$2" > internal/a/constraint.go
    check "$1" "constraint $2"
    rm internal/a/constraint.go
    commit "remove constraint $2"
}
constraint true '(windows && amd64) || (!windows && arm64)'
constraint true '(windows && cgo) || (!windows && !cgo)'
constraint true '!unix'
constraint true 'fts5 && windows'
constraint true 'windows &&'
constraint false '!darwin'
constraint false '!windows && !linux'
constraint false 'windows && !cgo'
constraint true 'windows && !go1.99'
constraint true 'windows && amd64.v1'
constraint false 'fts5 && !race'
printf 'package a\n' > internal/a/a_windows_arm64.go
check false 'Windows file for another architecture'
printf 'package a\n' > internal/a/a_windows_test.go
check true 'Windows test file'
printf 'package a\n\nconst fixture = `\n//go:build linux\n`\n' > internal/a/fixture_windows_test.go
check true 'Windows file with a constraint in a string'
printf '/* Example:\n//go:build linux\n*/\npackage a\n' > internal/a/comment_windows.go
check true 'Windows file with a constraint in a block comment'
printf '// License.\n\n/* Note */\n//go:build linux\n\npackage a\n' > internal/a/header.go
check false 'constraint after other header comments'
printf '//go:build\twindows\n\npackage a\n' > internal/a/tab.go
check true 'constraint after a tab'
printf '// +build windows\n\npackage a\n' > internal/a/old.go
check true 'old constraint syntax'
printf 'module example.com/a\n' > go.mod
check true 'module file'

printf 'windows lint scope tests passed\n'
