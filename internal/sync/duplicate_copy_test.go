package sync

import (
	"fmt"
	"os"
	"path/filepath"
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
		{parser.AgentOMP, "encoded-cwd/" + id + ".jsonl", "omp:" + id, piHeader, piPrompt},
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
