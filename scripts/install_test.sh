#!/bin/bash
set -euo pipefail
scripts=$(cd "$(dirname "$0")" && pwd)
work=$(mktemp -d)
trap 'find "$work" -delete' EXIT
export HOME="$work" AGENTSVIEW_INSTALL_DIR="$work/bin" AGENTSVIEW_SKIP_CHECKSUM=1
unset ZDOTDIR XDG_CONFIG_HOME AGENTSVIEW_NO_MODIFY_PATH
printf '#!/bin/sh\necho installed\n' > "$work/agentsview"

# Serve a release through the same redirects and archive names as GitHub.
curl() {
    local url="${!#}"
    if [[ "$url" == */releases/latest ]]; then
        printf '%s' "$redirect"
        return 0
    fi
    [[ "$url" == */download/"$tag"/agentsview_"${tag#v}"_*.tar.gz ]] || return 1
    while [[ $1 != -o ]]; do shift; done
    tar -czf "$2" -C "$HOME" agentsview
}
export -f curl
export tag=v0.30.1
export redirect="https://github.com/kenn-io/agentsview/releases/tag/$tag"

mkdir "$work/empty"
for shell in bash zsh fish; do
    shell_path=$(command -v "$shell") || { echo "Required shell missing: $shell" >&2; exit 1; }
    [[ $shell != zsh ]] || echo 'export PATH=/usr/bin:/bin' > "$HOME/.zshrc"
    SHELL="$shell_path" bash < "$scripts/install.sh"
    [[ $(PATH="$work/empty" "$shell_path" -ic 'agentsview') == installed ]]
done

bash "$scripts/make_install_test.sh"
