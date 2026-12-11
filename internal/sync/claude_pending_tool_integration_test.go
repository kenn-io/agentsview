package sync_test

import (
	"os"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A live sync reads only the new lines, so it has to keep or drop a stored
// "tool call pending" status according to which calls those lines answer.
func TestIncrementalSync_ClaudePendingToolCalls(t *testing.T) {
	t.Parallel()
	const (
		prompt      = `{"type":"user","uuid":"u1","timestamp":"2024-01-01T10:00:00Z","message":{"role":"user","content":"Read both files"}}`
		twoCalls    = `{"type":"assistant","uuid":"a1","parentUuid":"u1","timestamp":"2024-01-01T10:00:01Z","message":{"id":"msg_a1","role":"assistant","model":"claude-x","stop_reason":"tool_use","content":[{"type":"tool_use","id":"toolu_1","name":"Read","input":{"file_path":"a.txt"}},{"type":"tool_use","id":"toolu_2","name":"Read","input":{"file_path":"b.txt"}}]}}`
		firstResult = `{"type":"user","uuid":"r1","parentUuid":"a1","timestamp":"2024-01-01T10:00:02Z","message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"toolu_1","content":"alpha"}]}}`
		lastResult  = `{"type":"user","uuid":"r2","parentUuid":"r1","timestamp":"2024-01-01T10:00:03Z","message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"toolu_2","content":"beta"}]}}`
		oneCall     = `{"type":"assistant","uuid":"a1","parentUuid":"u1","timestamp":"2024-01-01T10:00:01Z","message":{"id":"msg_a1","role":"assistant","model":"claude-x","stop_reason":"tool_use","content":[{"type":"tool_use","id":"toolu_1","name":"Bash","input":{"command":"sleep 60"}}]}}`
		rejected    = `{"type":"user","uuid":"r1","parentUuid":"a1","timestamp":"2024-01-01T10:00:02Z","message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"toolu_1","content":"The user doesn't want to proceed with this tool use.","is_error":true}]}}`
		interrupt   = `{"type":"user","uuid":"i1","parentUuid":"r1","timestamp":"2024-01-01T10:00:02Z","message":{"role":"user","content":[{"type":"text","text":"[Request interrupted by user for tool use]"}]}}`
	)
	lines := func(l ...string) string { return strings.Join(l, "\n") + "\n" }

	for _, tc := range []struct {
		name        string
		call        string
		appends     []string // each is written and synced on its own
		wantPending bool
	}{
		{"one of two parallel calls returned", twoCalls, []string{lines(firstResult)}, true},
		{"both parallel calls returned together", twoCalls, []string{lines(firstResult, lastResult)}, false},
		{"both parallel calls returned in separate syncs", twoCalls, []string{lines(firstResult), lines(lastResult)}, false},
		{"tool call interrupted", oneCall, []string{lines(rejected, interrupt)}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			env := setupTestEnv(t)
			path := env.writeClaudeSession(t, "proj", "pending.jsonl", lines(prompt, tc.call))
			env.engine.SyncAll(t.Context(), nil)
			status := func() string {
				s, err := env.db.GetSessionFull(t.Context(), "pending")
				require.NoError(t, err)
				require.NotNil(t, s)
				if s.TerminationStatus == nil {
					return ""
				}
				return *s.TerminationStatus
			}
			require.Equal(t, "tool_call_pending", status(), "before any result")

			for _, chunk := range tc.appends {
				f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o644)
				require.NoError(t, err)
				_, err = f.WriteString(chunk)
				require.NoError(t, err)
				require.NoError(t, f.Close())
				env.engine.SyncPaths([]string{path})
			}

			if tc.wantPending {
				assert.Equal(t, "tool_call_pending", status())
			} else {
				assert.NotEqual(t, "tool_call_pending", status())
			}
		})
	}
}
