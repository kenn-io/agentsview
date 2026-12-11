package mcp

import (
	"fmt"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/dbtest"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/service"
	"go.kenn.io/agentsview/internal/sync"
	"go.kenn.io/agentsview/internal/testjsonl"
)

// Parser-driven overview status tests: transcripts go through a real sync,
// so the stored termination, ended_at, and relationship come from parsers.

const overviewClaudeID = "11111111-1111-4111-8111-111111111111"

func ago(d time.Duration) string { return fixedNow.Add(-d).Format(time.RFC3339) }

// Each transcript goes through a full sync before the overview reads it.
func TestOverviewStatus_ClaudeTranscripts(t *testing.T) {
	prompt := testjsonl.ClaudeUserJSON("fix the login timeout", ago(3*time.Hour))
	reply := testjsonl.ClaudeAssistantJSON([]map[string]string{{"type": "text", "text": "Fixed."}}, ago(2*time.Hour))
	oneShotPrompt := fmt.Sprintf(`{"type":"user","timestamp":%q,"uuid":"u1","parentUuid":null,"sessionId":%q,"cwd":"/tmp/proj","entrypoint":"sdk-cli","turnOrigin":"sdk","message":{"role":"user","content":"You are a code reviewer. Check the login timeout fix."}}`,
		ago(3*time.Hour), overviewClaudeID)
	oneShotReply := fmt.Sprintf(`{"type":"assistant","timestamp":%q,"uuid":"a1","parentUuid":"u1","sessionId":%q,"cwd":"/tmp/proj","entrypoint":"sdk-cli","message":{"id":"msg_a1","role":"assistant","model":"claude-x","stop_reason":"end_turn","content":[{"type":"text","text":"Fixed."}]}}`,
		ago(2*time.Hour), overviewClaudeID)
	exit := testjsonl.ClaudeUserJSON("<command-name>/exit</command-name>\n<command-message>exit</command-message>\n<command-args></command-args>", ago(time.Minute))
	bye := testjsonl.ClaudeUserJSON("<local-command-stdout>Bye!</local-command-stdout>", ago(time.Minute))

	tests := []struct {
		name    string
		lines   []string
		status  string
		noGuess bool
	}{
		{"automated one-shot run finishes", []string{oneShotPrompt, oneShotReply}, "ended", false},
		// A session closed with /exit ended, however recent.
		{"exit after finished turn", []string{prompt, reply, exit, bye}, "ended", true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			dbtest.WriteTestFile(t, filepath.Join(root, "-tmp-proj", overviewClaudeID+".jsonl"),
				[]byte(testjsonl.JoinJSONL(tc.lines...)))
			d := dbtest.OpenTestDB(t)
			e := sync.NewEngine(t.Context(), d, sync.EngineConfig{
				AgentDirs: map[parser.AgentType][]string{parser.AgentClaude: {root}},
				Machine:   "host-a",
			})
			t.Cleanup(e.Close)
			e.SyncAll(t.Context(), nil)

			ts := &toolset{svc: service.NewDirectBackend(d, nil), now: func() time.Time { return fixedNow }}
			_, out, err := ts.sessionOverview(t.Context(), nil, sessionOverviewIn{SessionID: overviewClaudeID})
			require.NoError(t, err)
			assert.Equal(t, tc.status, out.Status)
			if tc.noGuess {
				assert.Empty(t, out.StatusGuess)
			}
		})
	}
}
