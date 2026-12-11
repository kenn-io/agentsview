package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The lines below are trimmed from real strace logs, with the paths moved
// under ROOT.
func TestDirectRead(t *testing.T) {
	root := t.TempDir()
	home := filepath.Join(root, "home")
	data := filepath.Join(root, "data")
	require.NoError(t, os.MkdirAll(filepath.Join(home, ".codex", "archived_sessions"), 0o700))
	require.NoError(t, os.MkdirAll(data, 0o700))
	protected := protectedPaths(home, data)

	tests := []struct {
		name  string
		lines []string
		want  bool
	}{
		{"cat of archived codex session", []string{
			`1949485<cat> splice(3<ROOT/home/.codex/archived_sessions/r.jsonl>, NULL, 5<pipe:[1767055575]>, NULL, 1048576, 0) = 8`,
		}, true},
		{"cat of the database", []string{
			`1949485<cat> splice(3<ROOT/data/sessions.db>, NULL, 5<pipe:[1766979940]>, NULL, 1048576, 0) = 4096`,
		}, true},
		{"python read", []string{
			`1949503<python3> read(3<ROOT/home/.claude/projects/p/s.jsonl>, ""..., 9) = 8`,
		}, true},
		{"claude Read tool thread", []string{
			`2543366<Bun Pool 0> read(6<ROOT/home/.claude/projects/p/s.jsonl>, ""..., 262144) = 1644`,
		}, true},
		{"grep after cd with a relative path", []string{
			`1949511<grep> read(3<ROOT/home/.claude/projects/p/s.jsonl>, ""..., 98304) = 8`,
		}, true},
		{"sqlite3 pread", []string{
			`1949530<sqlite3> pread64(3<ROOT/data/sessions.db>, ""..., 4096, 0) = 4096`,
		}, true},
		{"read mapping of the database", []string{
			`1949540<python3> mmap(NULL, 8577024, PROT_READ, MAP_SHARED, 3<ROOT/data/sessions.db>, 0) = 0x7bcda8800000`,
		}, true},
		{"failed mapping", []string{
			`1949540<python3> mmap(NULL, 8577024, PROT_READ, MAP_SHARED, 3<ROOT/data/sessions.db>, 0) = -1 EACCES (Permission denied)`,
		}, false},
		{"write-only mapping", []string{
			`1949540<python3> mmap(NULL, 4096, PROT_WRITE, MAP_SHARED, 3<ROOT/data/sessions.db>, 0) = 0x7bcda8800000`,
		}, false},
		{"read at end of file", []string{
			`1949503<python3> read(3<ROOT/home/.claude/projects/p/s.jsonl>, "", 1) = 0`,
		}, false},
		{"read error", []string{
			`1949503<python3> read(3<ROOT/home/.claude/projects/p/s.jsonl>, 0x7ffd, 9) = -1 EISDIR (Is a directory)`,
		}, false},
		{"splice into a protected file", []string{
			`1949485<cat> splice(3<ROOT/other.txt>, NULL, 5<ROOT/home/.claude/projects/p/s.jsonl>, NULL, 1048576, 0) = 6`,
		}, false},
		{"sendfile into a protected file", []string{
			`1949485<cat> sendfile(4<ROOT/home/.claude/projects/p/s.jsonl>, 3<ROOT/other.txt>, NULL, 6) = 6`,
		}, false},
		{"sendfile from a protected file", []string{
			`1949485<cat> sendfile(1</dev/null<char 1:3>>, 3<ROOT/home/.claude/projects/p/s.jsonl>, NULL, 6) = 6`,
		}, true},
		{"copy_file_range into a protected file", []string{
			`1949520<cp> copy_file_range(3<ROOT/other.txt>, NULL, 4<ROOT/home/.claude/projects/p/s.jsonl>, NULL, 6, 0) = 6`,
		}, false},
		{"unfinished read resumed by the same pid", []string{
			`1949494<cat> read(3<ROOT/home/.claude/projects/p/s.jsonl> <unfinished ...>`,
			`1949495<cat> <... read resumed>, ""..., 832) = 832`,
			`1949494<cat> <... read resumed>, ""..., 832) = 832`,
		}, true},
		{"unpaired unfinished read", []string{
			`1949494<cat> read(3<ROOT/home/.claude/projects/p/s.jsonl> <unfinished ...>`,
			`1949494<cat> +++ killed by SIGKILL +++`,
		}, false},
		{"agentsview reading the database", []string{
			`1949600<agentsview> pread64(7<ROOT/data/sessions.db>, ""..., 4096, 0) = 4096`,
		}, false},
		{"ls of the archive", []string{
			`1949520<ls> mmap(NULL, 8192, PROT_READ|PROT_WRITE, MAP_PRIVATE|MAP_ANONYMOUS, -1, 0) = 0x781738835000`,
		}, false},
		{"unprotected file", []string{
			`1949485<cat> read(3<ROOT/notes.txt>, ""..., 4096) = 12`,
		}, false},
		{"archive name as a prefix only", []string{
			`1949485<cat> splice(3<ROOT/home-old/.claude/projects/p/s.jsonl>, NULL, 5<pipe:[1766297259]>, NULL, 1048576, 0) = 2`,
		}, false},
		{"cat of the goose session database", []string{
			`1949485<cat> splice(3<ROOT/home/.local/share/goose/sessions/sessions.db>, NULL, 5<pipe:[1766979940]>, NULL, 1048576, 0) = 4096`,
		}, true},
		{"sqlite3 on the crush database", []string{
			`1949530<sqlite3> pread64(3<ROOT/home/.local/share/crush/crush.db>, ""..., 4096, 0) = 4096`,
		}, true},
		{"config in the data directory", []string{
			`1949485<cat> splice(3<ROOT/data/config.toml>, NULL, 5<pipe:[1766979940]>, NULL, 1048576, 0) = 4`,
		}, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			log := strings.ReplaceAll(strings.Join(tt.lines, "\n"), "<ROOT", "<"+resolvePath(root))
			got, err := directRead(strings.NewReader(log), protected)
			require.NoError(t, err)
			assert.Equal(t, tt.want, got)
		})
	}
}

func TestDirectReadFollowsArchiveSymlink(t *testing.T) {
	root := t.TempDir()
	target := filepath.Join(root, "real-home")
	require.NoError(t, os.MkdirAll(filepath.Join(target, ".claude", "projects"), 0o700))
	link := filepath.Join(root, "home")
	require.NoError(t, os.Symlink(target, link))
	protected := protectedPaths(link, filepath.Join(root, "data"))

	line := `1949503<python3> read(3<` + resolvePath(target) + `/.claude/projects/p/s.jsonl>, ""..., 9) = 8`
	got, err := directRead(strings.NewReader(line), protected)
	require.NoError(t, err)
	assert.True(t, got)
}

func TestProtectedPathsCoverIndexedDirectories(t *testing.T) {
	home := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(home, ".codex", "archived_sessions"), 0o700))
	data := filepath.Join(t.TempDir(), "data")
	got := protectedPaths(home, data)
	resolved := resolvePath(home)
	for _, want := range []string{
		filepath.Join(resolved, ".claude", "projects"),
		filepath.Join(resolved, ".codex", "sessions"),
		filepath.Join(resolved, ".codex", "archived_sessions"),
		filepath.Join(resolved, ".local", "share", "goose", "sessions"),
		filepath.Join(resolved, ".local", "share", "crush"),
		filepath.Join(data, "sessions.db"),
		filepath.Join(data, "sessions.db-wal"),
		filepath.Join(data, "sessions.db-shm"),
	} {
		assert.Contains(t, got, want)
	}
	assert.NotContains(t, got, filepath.Join(data, "config.toml"))
}

func TestReadTraceLogRejectsMissingOrEmptyLog(t *testing.T) {
	dir := t.TempDir()
	_, err := readTraceLog(filepath.Join(dir, "missing.log"), nil)
	require.Error(t, err)
	empty := filepath.Join(dir, "empty.log")
	require.NoError(t, os.WriteFile(empty, nil, 0o600))
	_, err = readTraceLog(empty, nil)
	require.Error(t, err)
}
