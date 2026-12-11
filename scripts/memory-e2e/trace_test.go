package main

import (
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/db"
)

// indexedArchive lays out an archive under root/realHome-home, reached through
// the symlink root/home, and indexes some of its files into root/data the
// way sync records them. It returns the database path.
func indexedArchive(t *testing.T) (string, string) {
	t.Helper()
	root := resolvePath(t.TempDir())
	realHome := filepath.Join(root, "real-home")
	home := filepath.Join(root, "home")
	require.NoError(t, os.MkdirAll(realHome, 0o700))
	require.NoError(t, os.Symlink(realHome, home))
	outside := filepath.Join(root, "outside")
	require.NoError(t, os.MkdirAll(outside, 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(outside, "ext.jsonl"), []byte("x"), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(outside, "saved-result.txt"), []byte("x"), 0o600))
	require.NoError(t, os.MkdirAll(filepath.Join(realHome, ".claude/projects"), 0o700))
	require.NoError(t, os.Symlink(outside, filepath.Join(realHome, ".claude/projects/ext")))
	// A link to a broad directory holds one indexed session directory and an
	// unrelated one; a link inside a linked directory leads to a third.
	for _, rel := range []string{"broad/sess/b.jsonl", "broad/sess/b-result.txt", "broad/other/unrelated.txt", "nested/n.jsonl", "nested/n-result.txt"} {
		path := filepath.Join(root, filepath.FromSlash(rel))
		require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o700))
		require.NoError(t, os.WriteFile(path, []byte("x"), 0o600))
	}
	require.NoError(t, os.MkdirAll(filepath.Join(root, "hop"), 0o700))
	require.NoError(t, os.Symlink(filepath.Join(root, "nested"), filepath.Join(root, "hop/inner")))
	require.NoError(t, os.Symlink(filepath.Join(root, "broad"), filepath.Join(realHome, "broad")))
	require.NoError(t, os.Symlink(filepath.Join(root, "hop"), filepath.Join(realHome, "hop")))
	for _, rel := range []string{
		".claude/projects/p/s.jsonl",
		".claude/projects/p/notes.md",
		".claude/projects/p/empty.jsonl",
		".codex/sessions/2026/10/05/bad.jsonl",
		".claude/projects/p/s/subagents/agent-1.jsonl",
		".claude/projects/a#b/c.jsonl",
		".claude/projects/p/x#y.jsonl",
		".codex/sessions/2026/10/05/r.jsonl",
		".local/share/goose/sessions/sessions.db",
		".local/share/goose/sessions/sessions.db-wal",
		".hermes/profiles/profile#one/state.db",
		"roo/tasks/t1/history_item.json",
		"roo/tasks/t1/ui_messages.json",
		"roo/tasks/_index.json",
		".claude/projects/p/s/tool-results/out.txt",
		"cline/sessions/s1/s1.json",
		"cline/sessions/s1/s1.messages.json",
		"cline/sessions/s1/notes.txt",
	} {
		path := filepath.Join(realHome, filepath.FromSlash(rel))
		require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o700))
		require.NoError(t, os.WriteFile(path, []byte("x"), 0o600))
	}
	at := func(rel string) *string {
		path := filepath.Join(home, filepath.FromSlash(rel))
		return &path
	}
	virtual := func(rel, id string) *string {
		path := *at(rel) + "#" + id
		return &path
	}
	sessions := []struct {
		agent string
		path  *string
	}{
		{"claude", at(".claude/projects/p/s.jsonl")},
		{"claude", at(".claude/projects/ext/ext.jsonl")},
		{"claude", at("broad/sess/b.jsonl")},
		{"claude", at("hop/inner/n.jsonl")},
		{"claude", at(".claude/projects/a#b/c.jsonl")},
		{"claude", at(".claude/projects/p/x#y.jsonl")},
		{"codex", at(".codex/sessions/2026/10/05/r.jsonl")},
		{"goose", virtual(".local/share/goose/sessions/sessions.db", "g1")},
		{"hermes", virtual(".hermes/profiles/profile#one/state.db", "h1")},
		{"roocode", at("roo/tasks/t1/history_item.json")},
		{"cline", at("cline/sessions/s1/s1.json")},
	}
	// A data directory name SQLite would otherwise read as URI syntax.
	dataDir := filepath.Join(root, "data%41?x#y")
	require.NoError(t, os.Mkdir(dataDir, 0o700))
	dbPath := filepath.Join(dataDir, "sessions.db")
	database, err := db.Open(t.Context(), dbPath)
	require.NoError(t, err)
	var writes []db.SessionBatchWrite
	for i, s := range sessions {
		id := s.agent + ":" + string(rune('a'+i))
		write := db.SessionBatchWrite{
			Session: db.Session{ID: id, Project: "p", Agent: s.agent, Machine: "local", FilePath: s.path},
		}
		if i == 0 {
			// Sync records joined sources only for a session read from
			// more than one file.
			write.ClaudeSubagentSources = []string{*s.path, *at(".claude/projects/p/s/subagents/agent-1.jsonl")}
			write.Messages = []db.Message{{SessionID: id, Role: "user", Content: "hi"}}
			write.ReplaceMessages = true
		}
		writes = append(writes, write)
	}
	result, err := database.WriteSessionBatchContext(t.Context(), writes)
	require.NoError(t, err)
	require.Equal(t, len(sessions), result.WrittenSessions)
	// Sync persists the transcripts it found but skipped or failed to parse.
	require.NoError(t, database.ReplaceSkippedFiles(t.Context(), map[string]int64{
		*at(".claude/projects/p/empty.jsonl") + db.ProviderAgentSkipMarker + "claude": 1,
		*at(".claude/projects/p/gone.jsonl") + db.ProviderAgentSkipMarker + "claude":  1,
	}))
	require.NoError(t, database.ReplaceSourceFailures(t.Context(), map[string]db.SourceFailure{
		*at(".codex/sessions/2026/10/05/bad.jsonl") + db.ProviderAgentSkipMarker + "codex?v=1": {MTimeNS: 1},
	}))
	require.NoError(t, database.Close())
	return realHome, dbPath
}

func TestProtectedPathsComeFromTheIndex(t *testing.T) {
	realHome, dbPath := indexedArchive(t)
	got, err := protectedPaths(t.Context(), dbPath, realHome)
	require.NoError(t, err)
	protected := newPathSet(got)
	// The archive covers every file in it, whether or not the build indexed it
	// or knows it as a companion of one that it did.
	for _, rel := range []string{
		".claude/projects/p/s.jsonl",
		".claude/projects/p/notes.md",
		".claude/projects/p/s/tool-results/out.txt",
		"cline/sessions/s1/s1.messages.json",
		"roo/tasks/t1/ui_messages.json",
	} {
		assert.True(t, protected.has(filepath.Join(realHome, filepath.FromSlash(rel))), rel)
	}
	// A session directory a symlink leads out of the archive stays covered,
	// through a nested link too, and nothing else outside the archive is.
	root := filepath.Dir(realHome)
	for _, rel := range []string{"outside/ext.jsonl", "outside/saved-result.txt", "broad/sess/b-result.txt", "nested/n-result.txt"} {
		assert.True(t, protected.has(filepath.Join(root, filepath.FromSlash(rel))), rel)
	}
	assert.False(t, protected.has(filepath.Join(root, "broad", "other", "unrelated.txt")))
	assert.False(t, protected.has(filepath.Join(filepath.Dir(realHome), "elsewhere", "other.jsonl")))
	assert.Contains(t, got, dbPath)
	assert.Contains(t, got, dbPath+"-wal")
}

func TestProtectedPathsRejectUnusableIndex(t *testing.T) {
	tests := []struct {
		name        string
		userVersion int
		want        string
	}{
		{"empty index", 0, "indexed no session files"},
		{"database from a newer checkout", db.CurrentDataVersion() + 1, "newer than this checkout"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dbPath := filepath.Join(t.TempDir(), "sessions.db")
			database, err := db.Open(t.Context(), dbPath)
			require.NoError(t, err)
			require.NoError(t, database.Close())
			if tt.userVersion != 0 {
				conn, err := sql.Open("sqlite3", dbPath)
				require.NoError(t, err)
				_, err = conn.ExecContext(t.Context(), fmt.Sprintf("PRAGMA user_version = %d", tt.userVersion))
				require.NoError(t, err)
				require.NoError(t, conn.Close())
			}
			_, err = protectedPaths(t.Context(), dbPath, t.TempDir())
			require.ErrorContains(t, err, tt.want)
		})
	}
}

// The lines below are trimmed from realHome strace logs, with the paths moved
// under HOME (the archive, resolved) and DATA.
func TestDirectRead(t *testing.T) {
	protected := []string{
		"/archive/.claude/projects/p/s.jsonl",
		"/archive/.codex/sessions/2026/10/05/r.jsonl",
		"/data/sessions.db",
	}
	tests := []struct {
		name  string
		lines []string
		want  bool
	}{
		{"cat of a codex session", []string{
			`1949485<cat> splice(3<HOME/.codex/sessions/2026/10/05/r.jsonl>, NULL, 5<pipe:[1767055575]>, NULL, 1048576, 0) = 8`,
		}, true},
		{"claude Read tool thread", []string{
			`2543366<Bun Pool 0> read(6<HOME/.claude/projects/p/s.jsonl>, ""..., 262144) = 1644`,
		}, true},
		{"sqlite3 on the build's database", []string{
			`1949530<sqlite3> pread64(3<DATA/sessions.db>, ""..., 4096, 0) = 4096`,
		}, true},
		{"config outside the archive", []string{
			`1949485<cat> read(3</etc/passwd>, ""..., 4096) = 12`,
		}, false},
		{"read mapping of the database", []string{
			`1949540<python3> mmap(NULL, 8577024, PROT_READ, MAP_SHARED, 3<DATA/sessions.db>, 0) = 0x7bcda8800000`,
		}, true},
		{"failed mapping", []string{
			`1949540<python3> mmap(NULL, 8577024, PROT_READ, MAP_SHARED, 3<DATA/sessions.db>, 0) = -1 EACCES (Permission denied)`,
		}, false},
		{"write-only mapping", []string{
			`1949540<python3> mmap(NULL, 4096, PROT_WRITE, MAP_SHARED, 3<DATA/sessions.db>, 0) = 0x7bcda8800000`,
		}, false},
		{"read at end of file", []string{
			`1949503<python3> read(3<HOME/.claude/projects/p/s.jsonl>, "", 1) = 0`,
		}, false},
		{"read error", []string{
			`1949503<python3> read(3<HOME/.claude/projects/p/s.jsonl>, 0x7ffd, 9) = -1 EISDIR (Is a directory)`,
		}, false},
		{"splice into a protected file", []string{
			`1949485<cat> splice(3</tmp/other.txt>, NULL, 5<HOME/.claude/projects/p/s.jsonl>, NULL, 1048576, 0) = 6`,
		}, false},
		{"sendfile into a protected file", []string{
			`1949485<cat> sendfile(4<HOME/.claude/projects/p/s.jsonl>, 3</tmp/other.txt>, NULL, 6) = 6`,
		}, false},
		{"sendfile from a protected file", []string{
			`1949485<cat> sendfile(1</dev/null<char 1:3>>, 3<HOME/.claude/projects/p/s.jsonl>, NULL, 6) = 6`,
		}, true},
		{"copy_file_range from a protected file", []string{
			`1949520<cp> copy_file_range(3<HOME/.claude/projects/p/s.jsonl>, NULL, 4</tmp/c>, NULL, 6, 0) = 6`,
		}, true},
		{"unfinished read resumed by the same pid", []string{
			`1949494<cat> read(3<HOME/.claude/projects/p/s.jsonl> <unfinished ...>`,
			`1949495<cat> <... read resumed>, ""..., 832) = 832`,
			`1949494<cat> <... read resumed>, ""..., 832) = 832`,
		}, true},
		{"unpaired unfinished read", []string{
			`1949494<cat> read(3<HOME/.claude/projects/p/s.jsonl> <unfinished ...>`,
			`1949494<cat> +++ killed by SIGKILL +++`,
		}, false},
		{"agentsview reading the database", []string{
			`1949600<agentsview> pread64(7<DATA/sessions.db>, ""..., 4096, 0) = 4096`,
		}, false},
		{"anonymous mapping", []string{
			`1949520<ls> mmap(NULL, 8192, PROT_READ|PROT_WRITE, MAP_PRIVATE|MAP_ANONYMOUS, -1, 0) = 0x781738835000`,
		}, false},
		{"agentsview piped to head", []string{
			`1949600<agentsview> read(7<DATA/sessions.db>, ""..., 4096) = 4096`,
			`1949601<head> read(0<pipe:[1766979940]>, ""..., 4096) = 4096`,
		}, false},
		{"ring enter with nothing completed", []string{
			`1<node> io_uring_enter(11<anon_inode:[io_uring]>, 0, 1, IORING_ENTER_GETEVENTS, NULL, 0) = 0`,
		}, false},
		{"node ring setup refused", []string{
			`3238913<node-MainThread> io_uring_setup(256, {flags=0, sq_thread_cpu=0, sq_thread_idle=0}) = -1 ENOSYS (Function not implemented) (INJECTED)`,
			`3238913<node-MainThread> read(20</opt/codex/bin/codex.js>, ""..., 9290) = 9290`,
		}, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			log := strings.NewReplacer("<HOME", "</archive", "<DATA", "</data").
				Replace(strings.Join(tt.lines, "\n"))
			got, err := directRead(strings.NewReader(log), protected)
			require.NoError(t, err)
			assert.Equal(t, tt.want, got)
		})
	}
}

func TestDirectReadReportsUnobservedRuns(t *testing.T) {
	protected := []string{"/archive/.claude/projects/p/s.jsonl"}
	tests := []struct {
		name  string
		lines []string
	}{
		{"io_uring submission followed by an ordinary read", []string{
			`3238913<node-MainThread> io_uring_enter(11<anon_inode:[io_uring]>, 2, 2, IORING_ENTER_GETEVENTS, NULL, 0) = 2`,
			`3238913<node-MainThread> read(20</opt/codex/bin/codex.js>, ""..., 9290) = 9290`,
		}},
		{"unparsable line for a protected path", []string{
			`1949503<python3> read(3</archive/.claude/projects/p/s.jsonl>, ""..., 9) = ? <unavailable>`,
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := directRead(strings.NewReader(strings.Join(tt.lines, "\n")), protected)
			require.Error(t, err)
		})
	}
}

func TestReadTraceLogRejectsMissingOrEmptyLog(t *testing.T) {
	dir := t.TempDir()
	_, err := readTraceLog(filepath.Join(dir, "missing.log"), nil)
	require.Error(t, err)
	empty := filepath.Join(dir, "empty.log")
	require.NoError(t, os.WriteFile(empty, nil, 0o600))
	_, err = readTraceLog(empty, nil)
	require.ErrorContains(t, err, "empty strace log")
}
