#!/bin/bash
set -euo pipefail
scripts=$(cd "$(dirname "$0")" && pwd)
work=$(mktemp -d)
trap 'find "$work" -delete' EXIT
export SHELL=/bin/sh HOME="$work" AGENTSVIEW_INSTALL_DIR="$work/bin" AGENTSVIEW_SKIP_CHECKSUM=1
unset ZDOTDIR XDG_CONFIG_HOME AGENTSVIEW_NO_MODIFY_PATH
printf '#!/bin/sh\necho installed\n' > "$work/agentsview"

# Serve a release through the same redirects and archive names as GitHub.
curl() {
    local url="${!#}"
    if [[ "$url" == */releases/latest ]]; then
        printf '%s' "$redirect"
        return "$status"
    fi
    if [[ "$url" == */download/"$tag"/SHA256SUMS ]]; then
        while [[ $1 != -o ]]; do shift; done
        cp "$HOME/sums" "$2"
        return
    fi
    [[ "$url" == */download/"$tag"/agentsview_"${tag#v}"_*.tar.gz ]] || return 1
    while [[ $1 != -o ]]; do shift; done
    printf 'wrong  %s\n' "${url##*/}" > "$HOME/sums"
    tar -czf "$2" -C "$HOME" agentsview
}
export -f curl
export tag=v0.30.1 status=0
export redirect="https://github.com/kenn-io/agentsview/releases/tag/$tag"

SHELL=/bin/bash AGENTSVIEW_NO_MODIFY_PATH=1 bash < "$scripts/install.sh"
[[ $("$work/bin/agentsview") == installed ]]
[[ -z $(find "$HOME" -name '.*') ]]

if output=$(AGENTSVIEW_SKIP_CHECKSUM=0 bash < "$scripts/install.sh" 2>&1); then exit 1; fi
[[ "$output" == *"Checksum mismatch"* ]]

mkdir "$work/empty"
for shell in bash zsh fish; do
    shell_path=$(command -v "$shell") || { echo "Required shell missing: $shell" >&2; exit 1; }
    [[ $shell != zsh ]] || echo 'export PATH=/usr/bin:/bin' > "$HOME/.zshrc"
    SHELL="$shell_path" bash < "$scripts/install.sh"
    [[ $(PATH="$work/empty" "$shell_path" -ic 'agentsview') == installed ]]
done

for redirect in https://github.com/kenn-io/agentsview/releases{,/latest} ''; do
    if [[ -z "$redirect" ]]; then status=22; fi
    if bash < "$scripts/install.sh"; then exit 1; fi
done

bash "$scripts/make_install_test.sh"
