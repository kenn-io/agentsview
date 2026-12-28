package parser

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestShellPaths(t *testing.T) {
	t.Parallel()
	base := filepath.Join(t.TempDir(), "app", "src")
	home, err := os.UserHomeDir()
	require.NoError(t, err)
	join := func(dir, path string) string {
		if filepath.IsAbs(path) {
			return path
		}
		return filepath.Join(dir, path)
	}
	for _, tc := range []struct {
		command string
		want    []string
	}{
		{"cd ../.. && cd payments; cat ./x", []string{"../..", "../../payments", "../../payments/x"}},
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
		{"cd .. | cat ../payments/file", []string{"..", "../payments/file"}},
		{"cd .. & cat ../payments/file", []string{"..", "../payments/file"}},
		{"cd .. > ../payments/log", []string{"../payments/log", ".."}},
		{"bash -c 'cat $1' _ ../payments/file", []string{"../payments/file"}},
		{"[[ -f ../payments/x ]]", []string{"../payments/x"}},
		{"case $f in ../payments/*) echo yes;; esac", []string{"../payments/*"}},
		{"git -C lib log", []string{"lib"}},
		{"cat > ../out/a", []string{"../out/a"}},
		{"cat <<EOF\ncd ../lib\nEOF", nil},
		{"REPO=../lib", []string{"../lib"}},
		{"build --file=../lib/x", []string{"../lib/x"}},
		{`bash -lc 'cd lib; cat "./a b"'; cat ./c`, []string{"lib", "lib/a b", "c"}},
	} {
		for i, path := range tc.want {
			tc.want[i] = join(base, path)
		}
		assert.Equal(t, tc.want, ShellPaths(tc.command, base, join), tc.command)
	}
}
