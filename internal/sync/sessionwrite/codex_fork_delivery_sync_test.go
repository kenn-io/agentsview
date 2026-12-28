package sessionwrite_test

import (
	"os"
	"strconv"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/testjsonl"
)

func TestCodexForkRetainsSpawnLinkWithoutOutput(t *testing.T) {
	t.Parallel()
	for _, stage := range []int64{1, 1 << 30} {
		t.Run(strconv.FormatInt(stage, 10), func(t *testing.T) {
			t.Parallel()
			e, d, cp, pp, meta := forkReviewEngine(t, stage, parser.AgentCodex)
			prefix := meta + testjsonl.JoinJSONL(testjsonl.CodexTurnContextWithIDJSON("gpt-5", "child-turn", forkReviewTime), testjsonl.CodexFunctionCallWithCallIDJSON("spawn_agent", "spawn", map[string]any{"message": "synthetic task"}, forkReviewTime))
			require.NoError(t, os.WriteFile(cp, []byte(prefix+testjsonl.JoinJSONL(testjsonl.CodexFunctionCallOutputJSON("spawn", map[string]any{"agent_id": "agent-1"}, forkReviewTime))), 0o600))
			require.Equal(t, 1, e.SyncAll(t.Context(), nil).Deferred)
			require.NoError(t, os.WriteFile(cp, []byte(prefix), 0o600))
			for _, recovered := range []bool{false, true, true} {
				if recovered {
					require.NoError(t, os.WriteFile(pp, []byte(testjsonl.JoinJSONL(testjsonl.CodexSessionMetaJSON(forkReviewParent, "/work/project", "user", forkReviewTime))), 0o600))
				}
				require.NoError(t, e.TrySyncSessionWithSubagentsContext(t.Context(), "codex:"+forkReviewChild))
				ms, err := d.GetAllMessages(t.Context(), "codex:"+forkReviewChild)
				require.NoError(t, err)
				require.Len(t, ms, 1)
				require.Len(t, ms[0].ToolCalls, 1)
				assert.Equal(t, "codex:agent-1", ms[0].ToolCalls[0].SubagentSessionID)
				assert.Empty(t, ms[0].ToolCalls[0].ResultEvents)
			}
		})
	}
}
