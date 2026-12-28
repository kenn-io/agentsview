package parser

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func joinShellTestPath(dir, path string) string {
	if filepath.IsAbs(path) {
		return path
	}
	return filepath.Join(dir, path)
}

func TestShellPaths(t *testing.T) {
	t.Parallel()
	base := filepath.Join(t.TempDir(), "app", "src")
	home, err := os.UserHomeDir()
	require.NoError(t, err)
	join := joinShellTestPath
	for _, tc := range []struct {
		command string
		want    []string
	}{
		{"cd ../.. && cd payments; cat ./x", []string{"../..", "../../payments", "../../payments/x"}},
		{"command cd .. && cat payments/secret.go", []string{"..", "../payments/secret.go"}},
		{"command cd; cat ./x", nil},
		{"/work/payments/bin/git status", []string{"/work/payments/bin/git"}},
		{"/work/payments/bin/bash -c 'pwd'", []string{"/work/payments/bin/bash"}},
		{"/usr/bin/git -C payments log", []string{"/usr/bin/git", "payments"}},
		{"(cd lib; cat ./a); cat ./b", []string{"lib", "lib/a", "b"}},
		{"echo $(cd lib); cat ./b", []string{"lib", "b"}},
		{"f() { cd lib; }; cat ./b", []string{"lib", "b"}},
		{`cd "$X"; cat ./a; cat ~/b`, []string{filepath.Join(home, "b")}},
		{`cd "$(cat ../lib/dir)"; cat ./a`, []string{"../lib/dir"}},
		{"for f in ../lib/*.go; do echo $f; done", []string{"../lib/*.go"}},
		{"cd -; cat ./a", nil},
		{"cd; cat ./a", nil},
		{"cd -P ../payments; cat ./x", []string{"../payments", "../payments/x"}},
		{"cd -L -; cat ./x", nil},
		{`cat ../pay\ ments/file`, []string{"../pay ments/file"}},
		{"git -C .. -C payments diff ./file; cat ./x", []string{"..", "../payments", "../payments/file", "x"}},
		{"cd .. & cat ../payments/file", []string{"..", "../payments/file"}},
		{"cd .. > ../payments/log", []string{"../payments/log", ".."}},
		{"bash -c 'cat $1' _ ../payments/file", []string{"../payments/file"}},
		{"[[ -f ../payments/x ]]", []string{"../payments/x"}},
		{"case $f in ../payments/*) echo yes;; esac", []string{"../payments/*"}},
		{"git -C lib log", []string{"lib"}},
		{"cat > ../out/a", []string{"../out/a"}},
		{"cat <<EOF\ncd ../lib\nEOF", nil},
		{"REPO=../lib", []string{"../lib"}},
		{`bash -lc 'cd '\''../payments'\'' && cat ./x'`, []string{"../payments", "../payments/x"}},
		{`bash -c "cd \"../payments\""`, []string{"../payments"}},
		{"cd -- -payments && cat ./x", []string{"-payments", "-payments/x"}},
		{"grep -C 3 foo file", nil},
		{`git -C lib show "$(cat ../payments/ref)"`, []string{"../payments/ref", "lib"}},
		{`git -C "$(cat ../payments/dir)" log`, []string{"../payments/dir"}},
		{`cat $HOME/b ${X}/b $1/b`, []string{filepath.Join(home, "b")}},
		{`cat '~/b'`, []string{"~/b"}},
		{`bash -lc 'cd lib; cat "./a b"'; cat ./c`, []string{"lib", "lib/a b", "c"}},
	} {
		for i, path := range tc.want {
			tc.want[i] = join(base, path)
		}
		assert.Equal(t, tc.want, ShellPaths(tc.command, base, join), tc.command)
	}
	if runtime.GOOS == "windows" {
		assert.Equal(t, []string{join(base, "../payments/x")}, ShellPaths(`cat ..\payments\x`, base, join))
	}
	for input, want := range map[string]string{
		`{"command":["bash","-lc","cd '../payments'"]}`: "../payments",
		`{"command":["cat","../team's/file"]}`:          "../team's/file",
	} {
		commands, ok := ShellInputCommands(input)
		require.True(t, ok)
		require.Len(t, commands, 1)
		assert.Equal(t, []string{join(base, want)}, ShellPaths(commands[0], base, join), input)
	}
}

func TestShellPathsCommandOptions(t *testing.T) {
	t.Parallel()
	base := t.TempDir()
	join := joinShellTestPath
	for _, input := range []string{
		`{"command":"env bash -lc 'cd payments && ls'"}`,
		`{"command":["timeout","60","bash","-c","git -C payments log"]}`,
		`{"command":"timeout 30 git -C payments log"}`,
		`{"command":"git --no-pager -C payments log"}`,
		`{"command":"git -c color.ui=false -C payments log"}`,
	} {
		commands, ok := ShellInputCommands(input)
		require.True(t, ok)
		require.Len(t, commands, 1)
		assert.Equal(t, []string{join(base, "payments")}, ShellPaths(commands[0], base, join), input)
	}
	assert.Equal(t, []string{join(base, "team"), join(base, "team/payments")}, ShellPaths("git -C team --no-pager -C payments log", base, join))
}
