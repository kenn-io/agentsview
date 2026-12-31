package sync_test

import (
	"os"
	"strconv"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/sync"
	"go.kenn.io/agentsview/internal/sync/syncenv"
	"go.kenn.io/agentsview/internal/testjsonl"
)

func TestCodexForkRetainsSummaryWithoutOutput(t *testing.T) {
	t.Parallel()
	for _, stage := range []int64{1, 1 << 30} {
		for _, callState := range []string{"kept", "absent", "idless"} {
			for _, blocked := range []bool{false, true} {
				t.Run(strconv.FormatInt(stage, 10)+"/call="+callState+"/blocked="+strconv.FormatBool(blocked), func(t *testing.T) {
					t.Parallel()
					e, d, cp, pp, meta := syncenv.NewCodexFork(t, stage, parser.AgentCodex)
					prefix := meta + testjsonl.JoinJSONL(testjsonl.CodexTurnContextWithIDJSON("gpt-5", "child-turn", syncenv.CodexForkTime), testjsonl.CodexFunctionCallJSON("exec_command", "", syncenv.CodexForkTime))
					require.NoError(t, os.WriteFile(cp, []byte(prefix), 0o600))
					require.Equal(t, 1, e.SyncAll(t.Context(), nil).Deferred)
					id := "codex:" + syncenv.CodexForkChild
					messages, err := d.GetAllMessages(t.Context(), id)
					require.NoError(t, err)
					require.Len(t, messages, 1)
					require.Len(t, messages[0].ToolCalls, 1)
					const output = "command not found"
					if callState == "idless" {
						messages[0].ToolCalls[0].ToolUseID = ""
					}
					messages[0].ToolCalls[0].ResultContent = output
					messages[0].ToolCalls[0].ResultContentLength = len(output)
					require.NoError(t, d.ReplaceSessionMessages(t.Context(), id, messages))
					if blocked {
						sync.EngineWriter(e).BlockedResultCategories = map[string]bool{"Bash": true}
					}
					if callState != "kept" {
						require.NoError(t, os.WriteFile(cp, []byte(meta), 0o600))
					}
					for retry := range 3 {
						if retry == 1 {
							require.NoError(t, os.WriteFile(pp, []byte(testjsonl.JoinJSONL(testjsonl.CodexSessionMetaJSON(syncenv.CodexForkParent, "/work/project", "user", syncenv.CodexForkTime))), 0o600))
						}
						require.NoError(t, e.TrySyncSessionWithSubagentsContext(t.Context(), id))
						stored, err := d.GetAllMessages(t.Context(), id)
						require.NoError(t, err)
						require.Len(t, stored, 1)
						require.Len(t, stored[0].ToolCalls, 1)
						call := stored[0].ToolCalls[0]
						if blocked {
							assert.Empty(t, call.ResultContent)
						} else {
							assert.Equal(t, output, call.ResultContent)
							session, err := d.GetSessionFull(t.Context(), id)
							require.NoError(t, err)
							assert.Equal(t, 1, session.ToolFailureSignalCount, "retry %d", retry)
							assert.Equal(t, new("errored"), call.ObservedOutcome, "retry %d", retry)
						}
						assert.Equal(t, len(output), call.ResultContentLength, "retry %d", retry)
						assert.Empty(t, call.ResultEvents)
					}
				})
			}
		}
	}
}
