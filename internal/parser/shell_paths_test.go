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
		return filepath.Clean(path)
	}
	return filepath.Join(dir, path)
}

func TestShellPathsHome(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	base := filepath.Join(home, "app")
	assert.Equal(t, []string{filepath.Join(home, "payments", "secret.go")}, ShellPaths("cat ~/payments/secret.go", base, joinShellTestPath))
	assert.Empty(t, ShellPaths("cat $HOMEDIR/x", base, joinShellTestPath))
}

func TestShellPathsSkipNetworkShares(t *testing.T) {
	t.Parallel()
	base := t.TempDir()
	for _, command := range []string{
		`<script src="//cdn.example.com/npm/x">`,
		"cd //host/share && pwd",
		"git -C //host/share log",
	} {
		assert.Empty(t, ShellPaths(command, base, joinShellTestPath), command)
	}
}

func TestShellPaths(t *testing.T) {
	t.Parallel()
	base := filepath.Join(t.TempDir(), "app")
	home, err := os.UserHomeDir()
	require.NoError(t, err)
	join := joinShellTestPath
	for _, tc := range []struct {
		command string
		want    []string
	}{
		{"cd ../.. && cd payments; cat ./x", []string{"../..", "../../payments", "../../payments/x"}},
		{"pushd -- lib; cat ./a", []string{"lib/a"}},
		{"command cd .. && cat payments/secret.go", []string{"..", "../payments/secret.go"}},
		{"/work/payments/bin/bash -c 'pwd'", []string{"/work/payments/bin/bash"}},
		{"/usr/bin/git -C payments log", []string{"/usr/bin/git", "payments"}},
		{`cd "$X"; cat ./a; cat ~/b`, []string{filepath.Join(home, "b")}},
		{"cd -P ../payments; cat ./x", []string{"../payments", "../payments/x"}},
		{"timeout 30 git -C payments log", []string{"payments"}},
		{"git -c color.ui=false -C payments log", []string{"payments"}},
		{"git -C team --no-pager -C payments log", []string{"team", "team/payments"}},
		{"git -C .. -C payments diff ./file; cat ./x", []string{"..", "../payments", "../payments/file", "x"}},
		{"bash --noprofile --norc -c 'cat ../payments/secret.go'", []string{"../payments/secret.go"}},
		{"/usr/bin/env bash -c 'cat ../payments/secret.go'", []string{"../payments/secret.go"}},
		{"bash -c 'cat $1' _ ../payments/file", []string{"../payments/file"}},
		{"[[ -f ../payments/x ]]", []string{"../payments/x"}},
		{"REPO=../lib", []string{"../lib"}},
		{`bash -lc 'cd '\''../payments'\'' && cat ./x'`, []string{"../payments", "../payments/x"}},
		{`bash -c "cd \"../payments\""`, []string{"../payments"}},
		{`git -C lib show "$(cat ../payments/ref)"`, []string{"../payments/ref", "lib"}},
		{`cat $HOME/b ${HOME}/c ~/d`, []string{filepath.Join(home, "b"), filepath.Join(home, "c"), filepath.Join(home, "d")}},
	} {
		paths := ShellPaths(tc.command, base, join)
		for _, path := range tc.want {
			assert.Contains(t, paths, join(base, path), tc.command)
		}
	}
	if runtime.GOOS == "windows" {
		assert.Contains(t, ShellPaths(`cat ..\payments\x`, base, join), join(base, "../payments/x"))
	}
	for input, want := range map[string]string{
		`{"command":["timeout","60","bash","-c","git -C payments log"]}`: "payments",
		`{"command":["cat","../team/file"]}`:                             "../team/file",
	} {
		commands, ok := ShellInputCommands(input)
		require.True(t, ok)
		require.Len(t, commands, 1)
		assert.Contains(t, ShellPaths(commands[0], base, join), join(base, want), input)
	}
}
