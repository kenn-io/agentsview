#!/usr/bin/env bash
set -euo pipefail

check="$PWD/scripts/check-frontmatter.sh"
repo=$(mktemp -d)
trap 'rm -rf "$repo"' EXIT
cd -P "$repo"
unset DOCS_BASE
git init -q
echo 'Unrelated legacy page' > old.md
cat > 'a guide.md' << 'PAGE'
---
type: Guide
title: A guide
description: A short guide.
generated: { by: human:writer, at: "2025-01-01T00:00:00Z" }
---

A short guide.
PAGE
git add old.md 'a guide.md'
git -c user.name=Writer -c user.email=writer@example.org commit -qm base

expect_failure() {
  if bash "$check" > result 2>&1; then
    echo "Expected failure for $1" >&2
    exit 1
  fi
  grep -Fq -- "$1" result
}

bash "$check"
DOCS_BASE=missing-ref expect_failure fatal
git mv -- old.md -new.md
expect_failure '-new.md: missing opening'
git rm -fq -- -new.md
bash "$check"
echo 'No header' > README.md
git add README.md
printf '\n' >> 'a guide.md'
bash "$check"
echo 'New instructions.' >> 'a guide.md'
expect_failure 'a guide.md: content changed without a later generated.at'
sed 's/2025-01/2025-02/' 'a guide.md' > edited
mv edited 'a guide.md'
bash "$check"
