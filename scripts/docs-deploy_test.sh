#!/bin/bash
# Behavioral tests for scripts/docs-deploy.sh. A stub vercel records where and
# how it ran, so no test reaches Vercel.
set -euo pipefail

REPO_ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"

fail() {
  echo "FAIL: $*" >&2
  exit 1
}

tmpdir="$(mktemp -d)"
trap 'rm -rf "$tmpdir"' EXIT

mkdir -p "$tmpdir/repo/scripts" "$tmpdir/repo/docs" "$tmpdir/bin"
cp "$REPO_ROOT/scripts/docs-deploy.sh" "$tmpdir/repo/scripts/"
docs="$(cd "$tmpdir/repo/docs" && pwd -P)"
calls="$tmpdir/vercel-calls"
cat > "$tmpdir/bin/vercel" <<EOF
#!/bin/sh
printf '%s|%s\n' "\$(pwd -P)" "\$*" >> "$calls"
EOF
chmod +x "$tmpdir/bin/vercel"

deploy() {
  : > "$calls"
  set +e
  PATH="$tmpdir/bin:$PATH" bash "$tmpdir/repo/scripts/docs-deploy.sh" "$@" \
    > "$tmpdir/out" 2>&1
  status=$?
  set -e
}

link() {
  mkdir -p "$docs/.vercel"
  printf '%s' "$1" > "$docs/.vercel/project.json"
}

# Without a link the Vercel CLI would offer to create a new project.
deploy
[ "$status" -eq 1 ] || fail "unlinked docs/: exit $status, want 1"
[ ! -s "$calls" ] || fail "unlinked docs/ ran vercel: $(cat "$calls")"
grep -q 'vercel link --project agentsview.io' "$tmpdir/out" ||
  fail "unlinked docs/ did not print the link command"

link '{"projectId":"prj_example","orgId":"team_example","projectName":"docs"}'
deploy --prod
[ "$status" -eq 1 ] || fail "wrong project: exit $status, want 1"
[ ! -s "$calls" ] || fail "wrong project ran vercel: $(cat "$calls")"
grep -q '"docs", not "agentsview.io"' "$tmpdir/out" ||
  fail "wrong project did not name both projects"

link '{"projectId":"prj_example","orgId":"team_example","projectName":"agentsview.io"}'
deploy
[ "$status" -eq 0 ] || fail "preview: exit $status: $(cat "$tmpdir/out")"
[ "$(cat "$calls")" = "$docs|deploy" ] ||
  fail "preview ran: $(cat "$calls"), want $docs|deploy"

link '{
  "projectId": "prj_example",
  "orgId": "team_example",
  "projectName": "agentsview.io"
}'
deploy --prod
[ "$status" -eq 0 ] || fail "production: exit $status: $(cat "$tmpdir/out")"
[ "$(cat "$calls")" = "$docs|deploy --prod" ] ||
  fail "production ran: $(cat "$calls"), want $docs|deploy --prod"

for args in "--production" "--prod --yes"; do
  # shellcheck disable=SC2086
  deploy $args
  [ "$status" -eq 2 ] || fail "arguments '$args': exit $status, want 2"
  [ ! -s "$calls" ] || fail "arguments '$args' ran vercel: $(cat "$calls")"
done

echo "PASS: docs-deploy"
