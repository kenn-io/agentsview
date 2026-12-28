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
    if [[ "$url" == */download/"$tag"/SHA256SUMS ]]; then
        [[ -z ${no_sums:-} ]] || return 22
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
export tag=v0.30.1
export redirect="https://github.com/kenn-io/agentsview/releases/tag/$tag"

# A running copy can be in a different directory from the new install.
(
    pgrep() { [[ ${!#} == agentsview && $running == yes ]]; }
    export -f pgrep
    export AGENTSVIEW_NO_MODIFY_PATH=1
    output=$(running=yes bash < "$scripts/install.sh")
    [[ "$output" == *"Installed agentsview in $AGENTSVIEW_INSTALL_DIR"*"start it again from the folder named above"* ]]
    [[ "$output" == *"background server: agentsview serve stop"* ]]
    [[ "$output" == *"desktop app updates separately"* ]]
    output=$(running=no bash < "$scripts/install.sh")
    [[ "$output" != *"stop AgentsView"* ]]
)

mkdir "$work/empty"
for shell in bash zsh fish; do
    shell_path=$(command -v "$shell") || { echo "Required shell missing: $shell" >&2; exit 1; }
    [[ $shell != zsh ]] || echo 'export PATH=/usr/bin:/bin' > "$HOME/.zshrc"
    SHELL="$shell_path" bash < "$scripts/install.sh"
    [[ $(PATH="$work/empty" "$shell_path" -ic 'agentsview') == installed ]]
done

# A refused download leaves the installed program in place.
printf '#!/bin/sh\necho downloaded\n' > "$work/agentsview"
refused() {
    local output
    if output=$(bash < "$scripts/install.sh" 2>&1); then exit 1; fi
    [[ "$output" == *"$1"* && $("$work/bin/agentsview") == installed ]] ||
        { echo "$output" >&2; exit 1; }
}
AGENTSVIEW_SKIP_CHECKSUM=0 refused "Checksum mismatch"
AGENTSVIEW_SKIP_CHECKSUM=0 no_sums=1 refused "Could not download SHA256SUMS"
printf '#!/bin/sh\nexit 1\n' > "$work/agentsview"
refused "cannot run on this computer"

bash "$scripts/make_install_test.sh"
