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
		".hermes/profiles/profile#one/config.yaml",
		".hermes/profiles/profile#one/sessions/t.jsonl",
		".t3/userdata/providers/antigravity/inst/conversations/c1.db",
		".t3/userdata/providers/antigravity/inst/conversations/c1.trajectory.json",
		".t3/userdata/providers/antigravity/inst/brain/c1/.system_generated/logs/transcript.jsonl",
		".t3/userdata/providers/antigravity/inst/brain/c1/plan.md",
		".t3/userdata/providers/antigravity/inst/brain/c2/plan.md",
		".t3/userdata/providers/antigravity/inst/history.jsonl",
		"roo/tasks/t1/history_item.json",
		"roo/tasks/t1/ui_messages.json",
		"roo/tasks/t2/ui_messages.json",
		"roo/tasks/_index.json",
		".kimi/sessions/a1/b2/wire.jsonl",
		".kimi/sessions/a1/b2/state.json",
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
		{"claude", at(".claude/projects/a#b/c.jsonl")},
		{"claude", at(".claude/projects/p/x#y.jsonl")},
		{"codex", at(".codex/sessions/2026/10/05/r.jsonl")},
		{"goose", virtual(".local/share/goose/sessions/sessions.db", "g1")},
		{"hermes", virtual(".hermes/profiles/profile#one/state.db", "h1")},
		{"hermes", at(".hermes/profiles/profile#one/sessions/t.jsonl")},
		{"antigravity-cli", at(".t3/userdata/providers/antigravity/inst/conversations/c1.db")},
		{"roocode", at("roo/tasks/t1/history_item.json")},
		{"kimi", at(".kimi/sessions/a1/b2/wire.jsonl")},
	}
	dataDir := filepath.Join(root, "data")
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
	got, err := protectedPaths(t.Context(), dbPath)
	require.NoError(t, err)
	var rels []string
	for _, path := range got {
		if rel, err := filepath.Rel(realHome, path); err == nil && !strings.HasPrefix(rel, "..") {
			rels = append(rels, filepath.ToSlash(rel))
		}
	}
	assert.ElementsMatch(t, []string{
		".claude/projects/p/s.jsonl",
		".claude/projects/p/s/subagents/agent-1.jsonl",
		".claude/projects/p/empty.jsonl",
		".claude/projects/a#b/c.jsonl",
		".claude/projects/p/x#y.jsonl",
		".codex/sessions/2026/10/05/r.jsonl",
		".codex/sessions/2026/10/05/bad.jsonl",
		".local/share/goose/sessions/sessions.db",
		".local/share/goose/sessions/sessions.db-wal",
		".hermes/profiles/profile#one/state.db",
		".hermes/profiles/profile#one/sessions/t.jsonl",
		".t3/userdata/providers/antigravity/inst/history.jsonl",
		".t3/userdata/providers/antigravity/inst/conversations/c1.db",
		".t3/userdata/providers/antigravity/inst/conversations/c1.trajectory.json",
		".t3/userdata/providers/antigravity/inst/brain/c1/.system_generated/logs/transcript.jsonl",
		".t3/userdata/providers/antigravity/inst/brain/c1/plan.md",
		"roo/tasks/t1/history_item.json",
		"roo/tasks/t1/ui_messages.json",
		".kimi/sessions/a1/b2/wire.jsonl",
		".kimi/sessions/a1/b2/state.json",
	}, rels)
	assert.Contains(t, got, dbPath)
	assert.Contains(t, got, dbPath+"-wal")
}

func TestProtectedPathsRejectNewerDatabase(t *testing.T) {
	_, dbPath := indexedArchive(t)
	conn, err := sql.Open("sqlite3", dbPath)
	require.NoError(t, err)
	_, err = conn.Exec(fmt.Sprintf("PRAGMA user_version = %d", db.CurrentDataVersion()+1))
	require.NoError(t, err)
	require.NoError(t, conn.Close())
	_, err = protectedPaths(t.Context(), dbPath)
	require.ErrorContains(t, err, "newer than this checkout")
}

func TestProtectedPathsRejectEmptyIndex(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "sessions.db")
	database, err := db.Open(t.Context(), dbPath)
	require.NoError(t, err)
	require.NoError(t, database.Close())
	_, err = protectedPaths(t.Context(), dbPath)
	require.ErrorContains(t, err, "indexed no session files")
}

// The lines below are trimmed from realHome strace logs, with the paths moved
// under HOME (the archive, resolved) and DATA.
func TestDirectRead(t *testing.T) {
	realHome, dbPath := indexedArchive(t)
	protected, err := protectedPaths(t.Context(), dbPath)
	require.NoError(t, err)
	tests := []struct {
		name  string
		lines []string
		want  bool
	}{
		{"cat of a codex session", []string{
			`1949485<cat> splice(3<HOME/.codex/sessions/2026/10/05/r.jsonl>, NULL, 5<pipe:[1767055575]>, NULL, 1048576, 0) = 8`,
		}, true},
		{"python read", []string{
			`1949503<python3> read(3<HOME/.claude/projects/p/s.jsonl>, ""..., 9) = 8`,
		}, true},
		{"claude Read tool thread", []string{
			`2543366<Bun Pool 0> read(6<HOME/.claude/projects/p/s.jsonl>, ""..., 262144) = 1644`,
		}, true},
		{"grep -c of a claude subagent file", []string{
			`1949511<grep> read(3<HOME/.claude/projects/p/s/subagents/agent-1.jsonl>, ""..., 98304) = 8`,
		}, true},
		{"session in a directory with #", []string{
			`1949511<grep> read(3<HOME/.claude/projects/a#b/c.jsonl>, ""..., 98304) = 8`,
		}, true},
		{"sqlite3 on the build's database", []string{
			`1949530<sqlite3> pread64(3<DATA/sessions.db>, ""..., 4096, 0) = 4096`,
		}, true},
		{"cat of the goose database", []string{
			`1949485<cat> splice(3<HOME/.local/share/goose/sessions/sessions.db>, NULL, 5<pipe:[1766979940]>, NULL, 1048576, 0) = 4096`,
		}, true},
		{"goose database sidecar", []string{
			`1949530<sqlite3> pread64(3<HOME/.local/share/goose/sessions/sessions.db-wal>, ""..., 4096, 0) = 4096`,
		}, true},
		{"hermes profile database", []string{
			`1949530<sqlite3> pread64(3<HOME/.hermes/profiles/profile#one/state.db>, ""..., 4096, 0) = 4096`,
		}, true},
		{"hermes profile transcript", []string{
			`1949485<cat> read(3<HOME/.hermes/profiles/profile#one/sessions/t.jsonl>, ""..., 4096) = 1`,
		}, true},
		{"t3 antigravity database", []string{
			`1949530<python3> read(3<HOME/.t3/userdata/providers/antigravity/inst/conversations/c1.db>, ""..., 4096) = 1`,
		}, true},
		{"antigravity trajectory sidecar", []string{
			`1949485<cat> read(3<HOME/.t3/userdata/providers/antigravity/inst/conversations/c1.trajectory.json>, ""..., 4096) = 1`,
		}, true},
		{"roo transcript beside the indexed task", []string{
			`1949485<cat> read(3<HOME/roo/tasks/t1/ui_messages.json>, ""..., 4096) = 1`,
		}, true},
		{"roo transcript of an unindexed task", []string{
			`1949485<cat> read(3<HOME/roo/tasks/t2/ui_messages.json>, ""..., 4096) = 1`,
		}, false},
		{"another antigravity session's brain file", []string{
			`1949485<cat> read(3<HOME/.t3/userdata/providers/antigravity/inst/brain/c2/plan.md>, ""..., 4096) = 1`,
		}, false},
		{"shared antigravity history", []string{
			`1949485<cat> read(3<HOME/.t3/userdata/providers/antigravity/inst/history.jsonl>, ""..., 4096) = 1`,
		}, true},
		{"non-session file beside a session", []string{
			`1949485<cat> read(3<HOME/.claude/projects/p/notes.md>, ""..., 4096) = 12`,
		}, false},
		{"hermes profile config", []string{
			`1949485<cat> read(3<HOME/.hermes/profiles/profile#one/config.yaml>, ""..., 4096) = 12`,
		}, false},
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
		{"ls of the archive", []string{
			`1949520<ls> mmap(NULL, 8192, PROT_READ|PROT_WRITE, MAP_PRIVATE|MAP_ANONYMOUS, -1, 0) = 0x781738835000`,
		}, false},
		{"agentsview piped to head", []string{
			`1949600<agentsview> read(7<DATA/sessions.db>, ""..., 4096) = 4096`,
			`1949601<head> read(0<pipe:[1766979940]>, ""..., 4096) = 4096`,
		}, false},
		{"node ring setup refused", []string{
			`3238913<node-MainThread> io_uring_setup(256, {flags=0, sq_thread_cpu=0, sq_thread_idle=0}) = -1 ENOSYS (Function not implemented) (INJECTED)`,
			`3238913<node-MainThread> read(20</opt/codex/bin/codex.js>, ""..., 9290) = 9290`,
		}, false},
		{"cat of a transcript the build skipped", []string{
			`1949485<cat> splice(3<HOME/.claude/projects/p/empty.jsonl>, NULL, 5<pipe:[1767055575]>, NULL, 1048576, 0) = 1`,
		}, true},
		{"cat of a transcript that failed to parse", []string{
			`1949485<cat> splice(3<HOME/.codex/sessions/2026/10/05/bad.jsonl>, NULL, 5<pipe:[1767055575]>, NULL, 1048576, 0) = 1`,
		}, true},
		{"cat of an unrelated archive file", []string{
			`1949485<cat> splice(3<HOME/.claude/projects/p/notes.md>, NULL, 5<pipe:[1767055575]>, NULL, 1048576, 0) = 1`,
		}, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			log := strings.NewReplacer("<HOME", "<"+realHome, "<DATA", "<"+filepath.Dir(dbPath)).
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
	got, err := directRead(strings.NewReader(
		`1<node> io_uring_enter(11<anon_inode:[io_uring]>, 0, 1, IORING_ENTER_GETEVENTS, NULL, 0) = 0`), protected)
	require.NoError(t, err)
	assert.False(t, got)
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
