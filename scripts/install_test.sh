#!/bin/bash
set -euo pipefail
scripts=$(cd "$(dirname "$0")" && pwd)
work=$(mktemp -d)
cleanup() {
    if [[ -n ${old:-} ]]; then
        kill "$old" 2>/dev/null || true
        wait "$old" 2>/dev/null || true
    fi
    find "$work" -delete
}
trap cleanup EXIT
export SHELL=/bin/sh HOME="$work" AGENTSVIEW_INSTALL_DIR="$work/bin" AGENTSVIEW_SKIP_CHECKSUM=1
unset ZDOTDIR XDG_CONFIG_HOME AGENTSVIEW_NO_MODIFY_PATH
mkdir "$work/bin"
printf '#!/bin/sh\necho installed\n' > "$work/agentsview"

# Serve a release through the same redirects and archive names as GitHub.
curl() {
    local url="${!#}"
    if [[ "$url" == */releases/latest ]]; then
        printf '%s' "$redirect"
        return "$status"
    fi
    [[ "$url" == */download/"$tag"/agentsview_"${tag#v}"_*.tar.gz ]] || return 1
    while [[ $1 != -o ]]; do shift; done
    tar -czf "$2" -C "$HOME" agentsview
}
export -f curl
cp "$(command -v bash)" "$work/bin/agentsview"
mkfifo "$work/input"
"$work/bin/agentsview" -c 'read -rt 60' <>"$work/input" &
old=$!
export tag redirect status=0
for tag in v0.8.0 v0.30.1 v0.9.0-rc1; do
    redirect="https://github.com/kenn-io/agentsview/releases/tag/$tag"
    bash < "$scripts/install.sh"
done

kill -0 "$old"
[[ $("$work/bin/agentsview") == installed ]]

mkdir "$work/empty"
for shell in bash zsh fish; do
    shell_path=$(command -v "$shell") || { echo "Required shell missing: $shell" >&2; exit 1; }
    SHELL="$shell_path" bash < "$scripts/install.sh"
    [[ $(PATH="$work/empty" "$shell_path" -ic 'agentsview') == installed ]]
done

for redirect in https://github.com/kenn-io/agentsview/releases{,/latest} ''; do
    if [[ -z "$redirect" ]]; then status=22; fi
    if bash < "$scripts/install.sh"; then exit 1; fi
done
status=0
redirect="https://github.com/kenn-io/agentsview/releases/tag/$tag"
mkdir "$work/clash" "$work/clash/agentsview"
if AGENTSVIEW_INSTALL_DIR="$work/clash" bash < "$scripts/install.sh"; then exit 1; fi

bash "$scripts/make_install_test.sh"
