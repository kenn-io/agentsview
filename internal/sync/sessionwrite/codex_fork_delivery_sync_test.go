package sessionwrite_test

import (
	"os"
	"strconv"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/sync/syncenv"
	"go.kenn.io/agentsview/internal/testjsonl"
)

func TestCodexForkRetainsSpawnLinkWithoutOutput(t *testing.T) {
	t.Parallel()
	for _, stage := range []int64{1, 1 << 30} {
		t.Run(strconv.FormatInt(stage, 10), func(t *testing.T) {
			t.Parallel()
			e, d, cp, pp, meta := syncenv.NewCodexFork(t, stage, parser.AgentCodex)
			prefix := meta + testjsonl.JoinJSONL(testjsonl.CodexTurnContextWithIDJSON("gpt-5", "child-turn", syncenv.CodexForkTime), testjsonl.CodexFunctionCallWithCallIDJSON("spawn_agent", "spawn", map[string]any{"message": "synthetic task"}, syncenv.CodexForkTime))
			require.NoError(t, os.WriteFile(cp, []byte(prefix+testjsonl.JoinJSONL(testjsonl.CodexFunctionCallOutputJSON("spawn", map[string]any{"agent_id": "agent-1"}, syncenv.CodexForkTime))), 0o600))
			require.Equal(t, 1, e.SyncAll(t.Context(), nil).Deferred)
			require.NoError(t, os.WriteFile(cp, []byte(prefix), 0o600))
			for _, recovered := range []bool{false, true, true} {
				if recovered {
					require.NoError(t, os.WriteFile(pp, []byte(testjsonl.JoinJSONL(testjsonl.CodexSessionMetaJSON(syncenv.CodexForkParent, "/work/project", "user", syncenv.CodexForkTime))), 0o600))
				}
				require.NoError(t, e.TrySyncSessionWithSubagentsContext(t.Context(), "codex:"+syncenv.CodexForkChild))
				ms, err := d.GetAllMessages(t.Context(), "codex:"+syncenv.CodexForkChild)
				require.NoError(t, err)
				require.Len(t, ms, 1)
				require.Len(t, ms[0].ToolCalls, 1)
				assert.Equal(t, "codex:agent-1", ms[0].ToolCalls[0].SubagentSessionID)
				assert.Empty(t, ms[0].ToolCalls[0].ResultEvents)
			}
		})
	}
}
