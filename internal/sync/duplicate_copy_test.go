package sync

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/testjsonl"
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
		{
			parser.AgentCodex, "2026/01/01/rollout-2026-01-01T00-00-00-" + id + ".jsonl", "codex:" + id,
			testjsonl.CodexSessionMetaJSON(id, "/workspace/app", "user", at),
			func(i int) string { return testjsonl.CodexMsgJSON("user", fmt.Sprintf("prompt %d", i), at) },
		},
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

func writeCodexCopy(t *testing.T, sessions, id string, at time.Time, lines ...string) string {
	t.Helper()
	path := filepath.Join(sessions, "2026", "01", "01", "rollout-2026-01-01T00-00-00-"+id+".jsonl")
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
	require.NoError(t, os.WriteFile(path, []byte(testjsonl.JoinJSONL(lines...)), 0o600))
	require.NoError(t, os.Chtimes(path, at, at))
	return path
}

// A quick sync reads only files changed since a cutoff and one copy of each
// Codex session.
func TestQuickSyncReadsGrownCodexCopyBesideNewerBackup(t *testing.T) {
	t.Parallel()
	const id, ts = "0198c0de-0000-7000-8000-000000004717", "2026-01-01T00:00:00Z"
	live, backup := t.TempDir(), t.TempDir()
	prompts := func(n int) []string {
		lines := []string{testjsonl.CodexSessionMetaJSON(id, "/workspace/app", "user", ts)}
		for i := range n {
			lines = append(lines, testjsonl.CodexMsgJSON("user", fmt.Sprintf("prompt %d", i), ts))
		}
		return lines
	}
	database := openTestDB(t)
	engine := NewEngine(t.Context(), database, EngineConfig{
		AgentDirs: map[parser.AgentType][]string{parser.AgentCodex: {live, backup}}, Machine: "local",
	})
	t.Cleanup(engine.Close)
	cutoff := time.Now().Add(-time.Hour)
	writeCodexCopy(t, live, id, cutoff.Add(-time.Minute), prompts(8)...)
	engine.SyncAll(t.Context(), nil)

	writeCodexCopy(t, live, id, cutoff.Add(time.Minute), prompts(10)...)
	writeCodexCopy(t, backup, id, cutoff.Add(2*time.Minute), prompts(4)...)
	engine.SyncAllSince(t.Context(), cutoff, nil)
	assert.Len(t, messageContents(t, database, "codex:"+id), 10)
}

// A labeled run home names the project, so it comes before an ordinary copy of
// any length.
func TestLabeledCodexCopyReplacesLongerOrdinaryCopy(t *testing.T) {
	t.Parallel()
	const id, ts = "0198c0de-0000-7000-8000-000000004718", "2026-01-01T00:00:00Z"
	ordinary, logs := t.TempDir(), t.TempDir()
	meta := testjsonl.CodexSessionMetaJSON(id, "/workspace/app", "codex_exec", ts)
	database := openTestDB(t)
	engine := NewEngine(t.Context(), database, EngineConfig{
		AgentDirs: map[parser.AgentType][]string{parser.AgentCodex: {ordinary, logs}}, Machine: "local",
	})
	t.Cleanup(engine.Close)
	at := time.Now().Add(-time.Hour)
	writeCodexCopy(t, ordinary, id, at, meta, testjsonl.CodexMsgJSON("user", "one", ts), testjsonl.CodexMsgJSON("user", "two", ts))
	engine.SyncAll(t.Context(), nil)
	writeCodexCopy(t, filepath.Join(logs, "label", ".codex-run-v1-abc", "sessions"), id, at, meta, testjsonl.CodexMsgJSON("user", "one", ts))
	for _, sync := range []func(){
		func() { engine.SyncAll(t.Context(), nil) },
		func() { engine.ResyncAll(t.Context(), nil) },
	} {
		sync()
		session, err := database.GetSessionFull(t.Context(), "codex:"+id)
		require.NoError(t, err)
		require.NotNil(t, session)
		assert.Equal(t, "label", session.Project)
		assert.Equal(t, []string{"one"}, messageContents(t, database, "codex:"+id))
	}
}

// A fork loses the messages it copied once its parent's file turns up, so the
// same file then has fewer messages than the archive.
func TestCodexForkCopyDropsInheritedMessages(t *testing.T) {
	t.Parallel()
	const parent, child = "11111111-1111-4111-8111-111111111111", "22222222-2222-4222-8222-222222222222"
	const page, ts = "33333333-3333-4333-8333-333333333333", "2026-09-01T10:00:00Z"
	first, second := t.TempDir(), t.TempDir()
	database := openTestDB(t)
	engine := NewEngine(t.Context(), database, EngineConfig{
		AgentDirs: map[parser.AgentType][]string{parser.AgentCodex: {first, second}}, Machine: "local",
	})
	t.Cleanup(engine.Close)
	turn := func(id, answer string) []string {
		return []string{testjsonl.CodexTurnContextWithIDJSON("gpt-5", id, ts), testjsonl.CodexMsgJSON("assistant", answer, ts)}
	}
	head, inherited := turn("head-turn", "head answer"), turn("page-turn", "page answer")
	at := time.Now().Add(-time.Hour)
	fork := slices.Concat([]string{testjsonl.CodexForkedSessionMetaJSON(child, parent, "/workspace/app", "user", ts)},
		head, inherited, turn("child-turn", "child answer"))
	writeCodexCopy(t, first, parent, at, slices.Concat([]string{testjsonl.CodexSessionMetaJSON(parent, "/workspace/app", "user", ts)}, head)...)
	path := writeCodexCopy(t, first, child, at, fork...)
	engine.SyncAll(t.Context(), nil)
	require.Equal(t, []string{"page answer", "child answer"}, messageContents(t, database, "codex:"+child))

	pageMeta := testjsonl.CodexSessionMetaWithFieldsJSON(parent, "/workspace/app", "user", ts, map[string]any{
		"history_mode": "paginated", "history_base": map[string]any{"thread_id": parent, "end_ordinal_exclusive": 3},
	})
	writeCodexCopy(t, first, parent+"_"+page, at, slices.Concat([]string{pageMeta}, inherited)...)
	require.NoError(t, os.Remove(path))
	engine.SyncPaths([]string{writeCodexCopy(t, second, child, at, fork...)})
	assert.Equal(t, []string{"child answer"}, messageContents(t, database, "codex:"+child))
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
