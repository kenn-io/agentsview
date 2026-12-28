package sync

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	gosync "sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/sync/sessionwrite"
)

// A backup or a synced folder can hold an older copy of a session that is
// still growing in another root.
func TestSyncKeepsLongerCopyOfSessionInTwoRoots(t *testing.T) {
	t.Parallel()
	const at = "2026-01-01T00:00:00Z"
	const id = "0198c0de-0000-7000-8000-000000004712"
	piHeader := fmt.Sprintf(`{"type":"session","version":3,"id":%q,"timestamp":%q,"cwd":"/workspace/app"}`, id, at)
	piPrompt := func(i int) string {
		return fmt.Sprintf(`{"type":"message","id":"m%d","timestamp":%q,"message":{"role":"user","content":[{"type":"text","text":"prompt %d"}]}}`, i, at, i)
	}
	for _, tc := range []struct {
		agent            parser.AgentType
		path, id, header string
		prompt           func(i int) string
	}{
		{parser.AgentPi, "encoded-cwd/" + id + ".jsonl", "pi:" + id, piHeader, piPrompt},
		{
			parser.AgentQwen, "project/chats/" + id + ".jsonl", "qwen:" + id, "",
			func(i int) string {
				return fmt.Sprintf(`{"uuid":"u%d","sessionId":%q,"timestamp":%q,"type":"user","cwd":"/workspace/app","message":{"role":"user","parts":[{"text":"prompt %d"}]}}`, i, id, at, i)
			},
		},
	} {
		for _, backupFirst := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/backup first %t", tc.agent, backupFirst), func(t *testing.T) {
				t.Parallel()
				live, backup := t.TempDir(), t.TempDir()
				roots := []string{live, backup}
				if backupFirst {
					live, backup = backup, live
				}
				tick := time.Now().Add(-time.Hour)
				write := func(root string, prompts int) string {
					t.Helper()
					lines := []string{}
					if tc.header != "" {
						lines = append(lines, tc.header)
					}
					for i := range prompts {
						lines = append(lines, tc.prompt(i))
					}
					path := filepath.Join(root, filepath.FromSlash(tc.path))
					require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
					require.NoError(t, os.WriteFile(path, []byte(strings.Join(lines, "\n")+"\n"), 0o600))
					tick = tick.Add(time.Minute)
					require.NoError(t, os.Chtimes(path, tick, tick))
					return path
				}
				database := openTestDB(t)
				engine := NewEngine(t.Context(), database, EngineConfig{
					AgentDirs: map[parser.AgentType][]string{tc.agent: roots}, Machine: "local",
				})
				t.Cleanup(engine.Close)
				count := func() int {
					t.Helper()
					msgs, err := database.GetAllMessages(t.Context(), tc.id)
					require.NoError(t, err)
					session, err := database.GetSessionFull(t.Context(), tc.id)
					require.NoError(t, err)
					require.NotNil(t, session)
					assert.Equal(t, len(msgs), session.MessageCount, "the session row counts its messages")
					return len(msgs)
				}

				write(live, 8)
				write(backup, 2)
				engine.SyncAll(t.Context(), nil)
				assert.Equal(t, 8, count(), "first sync")

				engine.SyncPaths([]string{write(backup, 2)})
				assert.Equal(t, 8, count(), "after the watcher reported the older copy")

				write(backup, 2)
				engine.SyncAll(t.Context(), nil)
				assert.Equal(t, 8, count(), "after only the older copy was touched")

				write(live, 10)
				write(backup, 4)
				engine.SyncAll(t.Context(), nil)
				assert.Equal(t, 10, count(), "after both copies grew")

				engine.ResyncAll(t.Context(), nil)
				assert.Equal(t, 10, count(), "after a full resync")

				write(live, 11)
				require.NoError(t, engine.ReconcileWatchRoots(t.Context(), roots, false))
				assert.Equal(t, 11, count(), "after a scan of the watched folders")

				require.NoError(t, os.Remove(filepath.Join(live, filepath.FromSlash(tc.path))))
				write(backup, 4)
				engine.SyncAll(t.Context(), nil)
				assert.Equal(t, 11, count(), "after the longer file was deleted")

				stats := engine.ResyncAll(t.Context(), nil)
				assert.False(t, stats.Aborted, "%v", stats.Warnings)
				assert.Equal(t, 11, count(), "after a full resync without the longer file")

				write(backup, 12)
				engine.SyncAll(t.Context(), nil)
				assert.Equal(t, 12, count(), "after the other copy became the longer one")

				// Once the stored file is shorter, the rebuild must not fall below
				// the longest copy on disk.
				write(backup, 4)
				write(live, 8)
				engine.ResyncAll(t.Context(), nil)
				assert.GreaterOrEqual(t, count(), 8, "after the stored file was shortened")
				write(live, 4)
				write(backup, 7)
				engine.ResyncAll(t.Context(), nil)
				assert.GreaterOrEqual(t, count(), 7, "after the other file was shortened")
			})
		}
	}
}

func writePiCopy(t *testing.T, root, id string, prompts int) string {
	t.Helper()
	lines := []string{fmt.Sprintf(`{"type":"session","version":3,"id":%q,"timestamp":"2026-01-01T00:00:00Z","cwd":"/workspace/app"}`, id)}
	for i := range prompts {
		lines = append(lines, fmt.Sprintf(`{"type":"message","id":"m%d","message":{"role":"user","content":[{"type":"text","text":"prompt %d"}]}}`, i, i))
	}
	path := filepath.Join(root, "encoded-cwd", id+".jsonl")
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
	require.NoError(t, os.WriteFile(path, []byte(strings.Join(lines, "\n")+"\n"), 0o600))
	return path
}

// The folder of the longer copy can leave the configuration while its files
// stay on disk. The rebuild does not read them then.
func TestResyncKeepsLongerCopyFromRemovedRoot(t *testing.T) {
	t.Parallel()
	const id = "0198c0de-0000-7000-8000-000000004716"
	live, backup := t.TempDir(), t.TempDir()
	writePiCopy(t, live, id, 8)
	writePiCopy(t, backup, id, 2)
	database := openTestDB(t)
	for _, roots := range [][]string{{live, backup}, {backup}} {
		engine := NewEngine(t.Context(), database, EngineConfig{
			AgentDirs: map[parser.AgentType][]string{parser.AgentPi: roots}, Machine: "local",
		})
		t.Cleanup(engine.Close)
		stats := engine.ResyncAll(t.Context(), nil)
		assert.False(t, stats.Aborted, "%v", stats.Warnings)
		msgs, err := database.GetAllMessages(t.Context(), "pi:"+id)
		require.NoError(t, err)
		assert.Len(t, msgs, 8, "%d folders configured", len(roots))
		engine.Close()
	}
}

// A rebuild can miss the longer copy although its file is on disk in or below
// a configured folder.
func TestResyncKeepsLongerQwenCopyItMisses(t *testing.T) {
	t.Parallel()
	const id = "0198c0de-0000-7000-8000-000000004720"
	const other = "0198c0de-0000-7000-8000-000000004721"
	const chat, child = "project/chats/" + id + ".jsonl", "project/subagents/" + id + "/agent-one.jsonl"
	write := func(t *testing.T, root, name, id, cwd string, prompts int) string {
		t.Helper()
		var lines strings.Builder
		for i := range prompts {
			fmt.Fprintf(&lines, `{"uuid":"u%d","sessionId":%q,"timestamp":"2026-01-01T00:00:00Z","type":"user","cwd":%q,"message":{"role":"user","parts":[{"text":"prompt %d"}]}}`+"\n", i, id, cwd, i)
		}
		path := filepath.Join(root, filepath.FromSlash(name))
		require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
		require.NoError(t, os.WriteFile(path, []byte(lines.String()), 0o600))
		return path
	}
	for _, tc := range []struct {
		name, path, session string
		// hide changes the files or the configuration before the rebuild.
		hide func(t *testing.T, live, path string, cfg *EngineConfig)
	}{
		{"folder above the sessions configured", chat, "qwen:" + id, func(_ *testing.T, live, _ string, cfg *EngineConfig) {
			cfg.AgentDirs[parser.AgentQwen][0] = filepath.Dir(live)
		}},
		{"working directory left out", chat, "qwen:" + id, func(_ *testing.T, _, _ string, cfg *EngineConfig) {
			cfg.IncludeCwdPrefixes = []string{"/backup"}
		}},
		{"file cut below the backup", chat, "qwen:" + id, func(t *testing.T, live, _ string, _ *EngineConfig) {
			t.Helper()
			write(t, live, chat, id, "/workspace/app", 1)
		}},
		{"unreadable subagent metadata", child, "qwen:" + id + ":subagent:agent-one", func(t *testing.T, _, path string, _ *EngineConfig) {
			t.Helper()
			if os.Geteuid() <= 0 {
				t.Skip("needs file permissions that apply to the current user")
			}
			meta := strings.TrimSuffix(path, ".jsonl") + ".meta.json"
			require.NoError(t, os.WriteFile(meta, []byte("{}"), 0o600))
			require.NoError(t, os.Chmod(meta, 0))
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			live, backup := filepath.Join(t.TempDir(), "projects"), t.TempDir()
			path := write(t, live, tc.path, id, "/workspace/app", 8)
			write(t, backup, tc.path, id, "/backup/app", 2)
			// A rebuild that saves nothing is dropped, so it needs another session.
			write(t, backup, "project/chats/"+other+".jsonl", other, "/backup/app", 1)
			database := openTestDB(t)
			cfg := EngineConfig{
				AgentDirs: map[parser.AgentType][]string{parser.AgentQwen: {live, backup}}, Machine: "local",
			}
			resync := func() int {
				engine := NewEngine(t.Context(), database, cfg)
				t.Cleanup(engine.Close)
				stats := engine.ResyncAll(t.Context(), nil)
				assert.False(t, stats.Aborted, "%v", stats.Warnings)
				engine.Close()
				return len(messageContents(t, database, tc.session))
			}
			require.Equal(t, 8, resync())
			tc.hide(t, live, path, &cfg)
			assert.Equal(t, 8, resync())
			session, err := database.GetSessionFull(t.Context(), tc.session)
			require.NoError(t, err)
			require.NotNil(t, session)
			assert.Equal(t, 8, session.MessageCount)
		})
	}
}

// The orphan copy leaves out sessions that a parser excluded. Removing the
// rebuilt one as well would lose the session.
func TestRestoreLongerCopiesKeepsExcludedSession(t *testing.T) {
	t.Parallel()
	rebuilt, archive := openTestDB(t), openTestDB(t)
	for _, id := range []string{"pi:carried", "pi:excluded"} {
		for path, database := range map[string]*db.DB{"/backup/a.jsonl": rebuilt, "/live/a.jsonl": archive} {
			messages := map[*db.DB]int{rebuilt: 2, archive: 8}[database]
			require.NoError(t, database.UpsertSession(t.Context(), db.Session{
				ID: id, Agent: "pi", Machine: "local", Project: "app", FilePath: &path, MessageCount: messages,
			}))
			require.NoError(t, database.SetSessionDataVersion(t.Context(), id, db.CurrentDataVersion()))
		}
	}
	engine := NewEngine(t.Context(), rebuilt, EngineConfig{Machine: "local"})
	t.Cleanup(engine.Close)
	engine.writer.LongerArchived = &gosync.Map{}
	engine.writer.LongerArchived.Store("pi:carried", nil)
	engine.writer.LongerArchived.Store("pi:excluded", nil)
	require.NoError(t, engine.restoreLongerCopies(t.Context(), rebuilt, archive, []string{"pi:excluded"}))

	carried, err := rebuilt.GetSessionFull(t.Context(), "pi:carried")
	require.NoError(t, err)
	assert.Nil(t, carried, "removed for the orphan copy")
	excluded, err := rebuilt.GetSessionFull(t.Context(), "pi:excluded")
	require.NoError(t, err)
	assert.NotNil(t, excluded)
}

// A file that did not change is not parsed again, whether its copy won or lost.
func TestSyncParsesUnchangedCopiesOnce(t *testing.T) {
	t.Parallel()
	const id = "0198c0de-0000-7000-8000-000000004714"
	live, backup := t.TempDir(), t.TempDir()
	writePiCopy(t, live, id, 8)
	path := writePiCopy(t, backup, id, 2)
	database := openTestDB(t)
	cfg := EngineConfig{AgentDirs: map[parser.AgentType][]string{parser.AgentPi: {live, backup}}, Machine: "local"}
	engine := NewEngine(t.Context(), database, cfg)
	t.Cleanup(func() { engine.Close() })
	engine.SyncAll(t.Context(), nil)
	engine.SyncAll(t.Context(), nil)
	assert.Equal(t, 2, engine.SyncAll(t.Context(), nil).Skipped, "third pass")

	engine.Close()
	engine = NewEngine(t.Context(), database, cfg)
	assert.Equal(t, 2, engine.SyncAll(t.Context(), nil).Skipped, "after a restart")

	info, err := os.Stat(path)
	require.NoError(t, err)
	writePiCopy(t, backup, id, 9)
	// Some file systems keep times too coarse to tell the two writes apart.
	require.NoError(t, os.Chtimes(path, info.ModTime(), info.ModTime()))
	require.Equal(t, 1, engine.SyncAll(t.Context(), nil).Synced)
	msgs, err := database.GetAllMessages(t.Context(), "pi:"+id)
	require.NoError(t, err)
	assert.Len(t, msgs, 9, "a changed copy is read again")
}

// A shorter copy can grow between the read and the note that it lost, and some
// file systems keep times too coarse to show it.
func TestShorterCopyThatGrewAfterReadIsReadAgain(t *testing.T) {
	t.Parallel()
	const id = "0198c0de-0000-7000-8000-000000004719"
	root := t.TempDir()
	path := writePiCopy(t, root, id, 2)
	read, err := os.Stat(path)
	require.NoError(t, err)
	engine := NewEngine(t.Context(), openTestDB(t), EngineConfig{
		AgentDirs: map[parser.AgentType][]string{parser.AgentPi: {root}}, Machine: "local",
	})
	t.Cleanup(engine.Close)
	lost := sessionwrite.PendingWrite{Sess: parser.ParsedSession{Agent: parser.AgentPi, File: parser.FileInfo{
		Path: path, Size: read.Size(), Mtime: read.ModTime().UnixNano(),
	}}}
	file := parser.DiscoveredFile{Path: path, Agent: parser.AgentPi}

	writePiCopy(t, root, id, 9)
	require.NoError(t, os.Chtimes(path, read.ModTime(), read.ModTime()))
	engine.writer.CacheLongerCopyKept(lost)
	assert.False(t, engine.longerCopyKept(file), "grown since the read")

	writePiCopy(t, root, id, 2)
	require.NoError(t, os.Chtimes(path, read.ModTime(), read.ModTime()))
	engine.writer.CacheLongerCopyKept(lost)
	assert.True(t, engine.longerCopyKept(file), "unchanged since the read")
}

// Editing a prompt in VS Code Copilot removes the later ones, so a copy from
// before the edit has more messages and is still the older one.
func TestSyncFollowsEditedChatDespiteLongerCopy(t *testing.T) {
	t.Parallel()
	for _, rebuild := range []bool{false, true} {
		t.Run(fmt.Sprintf("rebuild %t", rebuild), func(t *testing.T) {
			t.Parallel()
			live, backup := t.TempDir(), t.TempDir()
			tick := time.Now().Add(-time.Hour)
			write := func(root string, prompts ...string) string {
				t.Helper()
				var requests []string
				for i, prompt := range prompts {
					requests = append(requests, fmt.Sprintf(`{"requestId":"r%d","message":{"text":%q},"response":[],"timestamp":%d}`, i, prompt, 1704103200000+i))
				}
				path := filepath.Join(root, "workspaceStorage", "abc123", "chatSessions", "chat.json")
				require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
				require.NoError(t, os.WriteFile(path, []byte(`{"version":1,"sessionId":"chat","creationDate":1704103200000,"lastMessageDate":1704103260000,"requests":[`+strings.Join(requests, ",")+`]}`), 0o600))
				tick = tick.Add(time.Minute)
				require.NoError(t, os.Chtimes(path, tick, tick))
				return path
			}
			database := openTestDB(t)
			engine := NewEngine(t.Context(), database, EngineConfig{
				AgentDirs: map[parser.AgentType][]string{parser.AgentVSCodeCopilot: {live, backup}}, Machine: "local",
			})
			t.Cleanup(engine.Close)
			write(live, "one", "two", "three", "four")
			engine.SyncAll(t.Context(), nil)
			engine.SyncPaths([]string{write(backup, "one", "two", "three", "four")})

			write(live, "one", "edited")
			if rebuild {
				engine.ResyncAll(t.Context(), nil)
			}
			engine.SyncPaths([]string{write(live, "one", "edited", "next")})
			msgs, err := database.GetAllMessages(t.Context(), "vscode-copilot:chat")
			require.NoError(t, err)
			var texts []string
			for _, msg := range msgs {
				texts = append(texts, msg.Content)
			}
			assert.Equal(t, []string{"one", "edited", "next"}, texts)
		})
	}
}
