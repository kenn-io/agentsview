package agentsview_test

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// goToolchainFixture is a fake version-manager shim named `go` and a fake
// GOROOT whose bin/go logs every call, so a test can tell which one ran. Its
// paths contain a space and an apostrophe, which shell quoting must survive.
type goToolchainFixture struct {
	root           string
	shimDir        string
	gorootBin      string
	logPath        string
	reportedGOROOT string
}

func newGoToolchainFixture(t *testing.T, reportedGOROOT string) goToolchainFixture {
	t.Helper()

	root := filepath.Join(t.TempDir(), "go's toolchain")
	f := goToolchainFixture{
		root:      root,
		shimDir:   filepath.Join(root, "shim"),
		gorootBin: filepath.Join(root, "goroot", "bin"),
		logPath:   filepath.Join(root, "calls.log"),
	}
	require.NoError(t, os.MkdirAll(root, 0o755))
	require.NoError(t, os.WriteFile(f.logPath, nil, 0o644))
	if reportedGOROOT == "" {
		reportedGOROOT = filepath.Dir(f.gorootBin)
	}
	f.reportedGOROOT = reportedGOROOT
	writeExecutable(t, filepath.Join(f.shimDir, "go"), `#!/bin/sh
printf 'shim %s\n' "$*" >> "$CALL_LOG"
if [ "$1" = env ] && [ "$2" = GOROOT ]; then
  printf '%s\n' "$FAKE_GOROOT"
fi
`)
	writeExecutable(t, filepath.Join(f.gorootBin, "go"), `#!/bin/sh
printf 'real %s\n' "$*" >> "$CALL_LOG"
`)
	return f
}

// env returns an environment whose PATH starts with pathDirs, followed by
// the system directories that hold sh, make, git, and coreutils.
func (f goToolchainFixture) env(pathDirs ...string) []string {
	// Drop GOFLAGS too: CI and `make test` set it, and the Makefile skips its
	// `go env GOFLAGS` lookup when GOFLAGS is already defined. Make's own
	// control variables go as well, because `make test GOFLAGS=...` hands the
	// assignment to every child make through MAKEFLAGS.
	env := envWithout("PATH", "CALL_LOG", "AGENTSVIEW_GOROOT_BIN", "GOFLAGS",
		"MAKEFLAGS", "MFLAGS", "MAKEOVERRIDES", "MAKELEVEL")
	path := strings.Join(append(pathDirs, "/usr/bin", "/bin"), string(os.PathListSeparator))
	return append(env, "PATH="+path, "CALL_LOG="+f.logPath, "FAKE_GOROOT="+f.reportedGOROOT)
}

func (f goToolchainFixture) calls(t *testing.T) []string {
	t.Helper()

	raw, err := os.ReadFile(f.logPath)
	require.NoError(t, err)
	return strings.FieldsFunc(string(raw), func(r rune) bool { return r == '\n' })
}

func runHelperScript(t *testing.T, env []string, script string) string {
	t.Helper()

	helper, err := filepath.Abs("scripts/lib/go-toolchain.sh")
	require.NoError(t, err)
	cmd := exec.CommandContext(t.Context(), "/bin/sh", "-c", script, "sh", helper)
	cmd.Env = env
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, "%s", out)
	return strings.TrimSpace(string(out))
}

func TestGoToolchainHelperRunsGoFromGOROOT(t *testing.T) {
	requireUnixShell(t)
	f := newGoToolchainFixture(t, "")

	// A nested script stands in for any tool the script starts that runs
	// `go` itself, as a version manager does when it resolves Go tools.
	out := runHelperScript(t, f.env(f.shimDir), `
. "$1"
go version
sh -c '. "$1"; go env GOPROXY' sh "$1"
printf '%s\n' "$AGENTSVIEW_GOROOT_BIN"
`)

	assert.Equal(t, f.gorootBin, out)
	assert.Equal(t, []string{
		"shim env GOROOT",
		"real version",
		"real env GOPROXY",
	}, f.calls(t), "only the GOROOT lookup may go through the shim")
}

func TestGoToolchainHelperKeepsAnInheritedEarlierGo(t *testing.T) {
	requireUnixShell(t)
	f := newGoToolchainFixture(t, "")
	stubDir := filepath.Join(f.root, "stub")
	writeExecutable(t, filepath.Join(stubDir, "go"), `#!/bin/sh
printf 'stub %s\n' "$*" >> "$CALL_LOG"
`)
	env := append(f.env(stubDir, f.gorootBin, f.shimDir),
		"AGENTSVIEW_GOROOT_BIN="+f.gorootBin)

	runHelperScript(t, env, `. "$1"; go build`)

	assert.Equal(t, []string{"stub build"}, f.calls(t),
		"an inherited toolchain must not jump ahead of an earlier go or ask the shim again")
}

func TestGoToolchainHelperLeavesPathForNonPOSIXGOROOT(t *testing.T) {
	requireUnixShell(t)
	f := newGoToolchainFixture(t, `C:\Go`)

	out := runHelperScript(t, f.env(f.shimDir), `
. "$1"
go version
printf '[%s]\n' "${AGENTSVIEW_GOROOT_BIN:-}"
`)

	assert.Equal(t, "[]", out)
	assert.Equal(t, []string{"shim env GOROOT", "shim version"}, f.calls(t))
}

// runMakeCheck parses the repository Makefile and runs a recipe that calls
// `go version`, so a test sees both the parse-time `go env` calls and a recipe.
func runMakeCheck(t *testing.T, f goToolchainFixture, env []string) {
	t.Helper()

	makeBin := filepath.Join("/usr/bin", "make")
	if _, err := os.Stat(makeBin); err != nil {
		t.Skip("needs /usr/bin/make")
	}
	repo, err := os.Getwd()
	require.NoError(t, err)
	checkMakefile := filepath.Join(f.root, "check.mk")
	require.NoError(t, os.WriteFile(checkMakefile, []byte(
		"include "+filepath.Join(repo, "Makefile")+"\n"+
			"go-toolchain-check:\n\t@go version\n"), 0o644))

	cmd := exec.CommandContext(t.Context(), makeBin, "-s", "-f", checkMakefile, "go-toolchain-check")
	cmd.Dir = repo
	cmd.Env = env
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, "%s", out)
}

func TestMakefileRunsGoFromGOROOT(t *testing.T) {
	requireUnixShell(t)
	f := newGoToolchainFixture(t, "")

	runMakeCheck(t, f, f.env(f.shimDir))

	calls := f.calls(t)
	require.NotEmpty(t, calls)
	assert.Equal(t, "shim env GOROOT", calls[0])
	for _, call := range calls[1:] {
		assert.True(t, strings.HasPrefix(call, "real "),
			"after the GOROOT lookup every go call must reach GOROOT, got %q in %v", call, calls)
	}
	assert.Contains(t, calls, "real env GOFLAGS", "parse-time go env must still run")
	assert.Contains(t, calls, "real version")
}

func TestMakefileKeepsAnInheritedEarlierGo(t *testing.T) {
	requireUnixShell(t)
	f := newGoToolchainFixture(t, "")
	stubDir := filepath.Join(f.root, "stub")
	writeExecutable(t, filepath.Join(stubDir, "go"), `#!/bin/sh
printf 'stub %s\n' "$*" >> "$CALL_LOG"
`)
	env := append(f.env(stubDir, f.gorootBin, f.shimDir),
		"AGENTSVIEW_GOROOT_BIN="+f.gorootBin)

	runMakeCheck(t, f, env)

	calls := f.calls(t)
	require.NotEmpty(t, calls)
	for _, call := range calls {
		assert.True(t, strings.HasPrefix(call, "stub "),
			"parse-time go env and recipes must both use the inherited earlier go, got %q in %v", call, calls)
	}
	assert.Contains(t, calls, "stub env GOFLAGS")
	assert.Contains(t, calls, "stub version")
}
