//go:build !windows

package sync

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/testjsonl"
)

func TestIncrementalAppendKeepsUnverifiedCodexCheckoutUnknown(t *testing.T) {
	for _, nested := range []bool{true, false} {
		name := "root cwd"
		if nested {
			name = "nested cwd"
		}
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			database := openTestDB(t)
			root := t.TempDir()
			checkout := filepath.Join(t.TempDir(), "checkout")
			for _, args := range [][]string{
				{"init", checkout},
				{"-C", checkout, "remote", "add", "origin", "https://example.com/org/today.git"},
			} {
				out, err := exec.CommandContext(t.Context(), "git", args...).CombinedOutput()
				require.NoError(t, err, "%s", out)
			}
			cwd := checkout
			if nested {
				cwd = filepath.Join(checkout, "sub")
				require.NoError(t, os.MkdirAll(cwd, 0o755))
			}
			id := "019eb791-cf7d-75c1-8439-9ed74c122c02"
			path := filepath.Join(root, "rollout-2024-01-01T10-00-00-"+id+".jsonl")
			initial := testjsonl.JoinJSONL(
				testjsonl.CodexSessionMetaJSON(id, cwd, "codex_cli_rs", "2024-01-01T10:00:00Z"),
				testjsonl.CodexMsgJSON("user", "start", "2024-01-01T10:00:01Z"))
			require.NoError(t, os.WriteFile(path, []byte(initial), 0o644))
			engine := NewEngine(ctx, database, EngineConfig{AgentDirs: map[parser.AgentType][]string{parser.AgentCodex: {root}}, Machine: "local"})
			t.Cleanup(engine.Close)
			require.Equal(t, 1, engine.SyncAll(ctx, nil).Synced)

			snapshot := func() (remote string, exact int) {
				require.NoError(t, database.Reader().QueryRow(ctx,
					`SELECT COALESCE(git_remote, ''), path_exact FROM session_project_identity_snapshots WHERE session_id = ?`,
					"codex:"+id).Scan(&remote, &exact))
				return remote, exact
			}
			remoteBefore, exactBefore := snapshot()

			appendFile(t, path, testjsonl.JoinJSONL(testjsonl.CodexMsgJSON("assistant", "next", "2024-01-01T10:00:02Z")))
			require.Equal(t, 1, engine.SyncAll(ctx, nil).Synced)
			var count int
			require.NoError(t, database.Reader().QueryRow(ctx, `SELECT message_count FROM sessions WHERE id = ?`, "codex:"+id).Scan(&count))
			require.Equal(t, 2, count, "the append must have been ingested")

			remoteAfter, exactAfter := snapshot()
			assert.Equal(t, remoteBefore, remoteAfter)
			assert.Equal(t, exactBefore, exactAfter)
			if nested {
				assert.Empty(t, remoteAfter, "an append must not learn today's checkout for an unverified session")
				assert.Zero(t, exactAfter)
			}
		})
	}
}
