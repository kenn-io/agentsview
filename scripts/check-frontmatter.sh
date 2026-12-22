#!/usr/bin/env bash
set -euo pipefail

root=$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")/.." && pwd)
base=$(git rev-parse --verify --end-of-options "${DOCS_BASE-HEAD}^{commit}")
paths=$(mktemp)
trap 'rm -f "$paths"' EXIT
# -changed compares timestamps but still validates every tracked page unless
# given explicit paths. Keep Git failures distinct from an empty selection.
git diff --name-only -z --diff-filter=ACMR "$base" -- '*.md' > "$paths"
files=()
while IFS= read -r -d '' file; do
  files+=("$file")
done < "$paths"
if ((${#files[@]} == 0)); then
  exit 0
fi

# Resolve the pinned tool from this checkout, because the repository being
# checked may have no go.mod.
kennlint=$(go -C "$root" tool -modfile=tools/go.mod -n kennlint)
if ! "$kennlint" frontmatter -changed "$base" \
  -exclude 'plugins/agentsview-memory/agents/**' \
  -exclude 'plugins/agentsview-memory/skills/**' -- "${files[@]}"; then
  echo 'Check type, title, description and generated. For content edits, set generated.by to the editor and advance generated.at in UTC.' >&2
  echo 'See https://github.com/kenn-io/kit/blob/main/docs/adopting-docs.md' >&2
  exit 1
fi
