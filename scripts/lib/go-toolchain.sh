# shellcheck shell=sh
#
# Source this file to put the Go toolchain's own bin directory first on PATH.
#
# Version managers can install `go` as a shim that starts the manager on every
# call. A manager that runs `go` itself, for example to read GOPROXY while it
# resolves Go-installed tools, then reaches its own shim again, and the calls
# can multiply into hundreds of processes. Looking up GOROOT once and
# running "$GOROOT/bin/go" from then on keeps every later `go` call, and every
# tool these scripts start, off the shim.
#
# The result is exported as AGENTSVIEW_GOROOT_BIN, so nested scripts and make
# reuse it instead of asking `go` again. Nothing changes when `go` is missing,
# when the lookup fails, or when GOROOT is not an absolute POSIX path, such as
# a Windows path under Git Bash.

agentsview_use_go_toolchain() {
	if [ -n "${AGENTSVIEW_GOROOT_BIN:-}" ]; then
		# Inherited: a caller already chose the toolchain. Keep any PATH entry
		# placed ahead of it on purpose, such as a test's stub `go`.
		case ":$PATH:" in
		*":$AGENTSVIEW_GOROOT_BIN:"*) ;;
		*)
			PATH="$AGENTSVIEW_GOROOT_BIN:$PATH"
			export PATH
			;;
		esac
		return 0
	fi

	command -v go >/dev/null 2>&1 || return 0
	agentsview_goroot=$(go env GOROOT 2>/dev/null) || return 0
	case "$agentsview_goroot" in
	/*) ;;
	*) return 0 ;;
	esac
	[ -x "$agentsview_goroot/bin/go" ] || return 0

	AGENTSVIEW_GOROOT_BIN="$agentsview_goroot/bin"
	PATH="$AGENTSVIEW_GOROOT_BIN:$PATH"
	export AGENTSVIEW_GOROOT_BIN PATH
	unset agentsview_goroot
}

agentsview_use_go_toolchain
