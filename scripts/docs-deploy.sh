#!/usr/bin/env bash
# Deploy the built docs site to the agentsview.io Vercel project.
#
# Usage: scripts/docs-deploy.sh [--prod]
#
# Without --prod this creates a preview deployment. The Vercel project's root
# directory is the docs folder itself, so the deploy runs from docs/ and uses
# the link in docs/.vercel. Without that link, the Vercel CLI offers to create
# a new project instead of deploying to agentsview.io, so this script refuses
# to run until docs/ is linked to the right project.
set -euo pipefail

project="agentsview.io"
script_dir="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
docs_dir="$(cd "$script_dir/../docs" && pwd)"
link="$docs_dir/.vercel/project.json"

# Bash 3.2, the macOS default, rejects "${array[@]}" for an empty array under
# set -u, so the deploy arguments stay in the positional parameters.
case "$#:${1:-}" in
  0:) ;;
  1:--prod) ;;
  *)
    printf 'usage: %s [--prod]\n' "$(basename "$0")" >&2
    exit 2
    ;;
esac

if [[ ! -f "$link" ]]; then
  printf 'ERROR: docs/ is not linked to a Vercel project.\n' >&2
  printf 'Link it once with: (cd docs && vercel link --project %s)\n' "$project" >&2
  exit 1
fi

linked="$(sed -n 's/.*"projectName"[[:space:]]*:[[:space:]]*"\([^"]*\)".*/\1/p' "$link")"
if [[ "$linked" != "$project" ]]; then
  printf 'ERROR: docs/ is linked to Vercel project "%s", not "%s".\n' "$linked" "$project" >&2
  printf 'Relink it with: (cd docs && vercel link --project %s)\n' "$project" >&2
  exit 1
fi

cd "$docs_dir"
exec vercel deploy "$@"
