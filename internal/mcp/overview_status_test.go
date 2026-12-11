package mcp

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/dbtest"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/service"
	"go.kenn.io/agentsview/internal/sync"
)

// Parser-driven overview status tests: transcripts go through a real sync,
// so the stored termination, ended_at, and relationship come from parsers.

const overviewClaudeID = "11111111-1111-4111-8111-111111111111"

func ago(d time.Duration) string { return fixedNow.Add(-d).Format(time.RFC3339) }

func writeTranscript(t *testing.T, path string, lines ...string) {
	t.Helper()
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
	require.NoError(t, os.WriteFile(path, []byte(strings.Join(lines, "\n")+"\n"), 0o644))
}

func claudeUserLine(entry, ts, uuid, parent, content string) string {
	return fmt.Sprintf(`{"type":"user","timestamp":%q,"uuid":%q,"parentUuid":%s,"sessionId":%q,"cwd":"/tmp/proj","entrypoint":%q,"message":{"role":"user","content":%s}}`,
		ts, uuid, parent, overviewClaudeID, entry, content)
}

func claudeAsstLine(entry, ts, uuid, parent, stop, content string) string {
	return fmt.Sprintf(`{"type":"assistant","timestamp":%q,"uuid":%q,"parentUuid":%q,"sessionId":%q,"cwd":"/tmp/proj","entrypoint":%q,"message":{"id":"msg_%s","role":"assistant","model":"claude-x","stop_reason":%q,"content":%s}}`,
		ts, uuid, parent, overviewClaudeID, entry, uuid, stop, content)
}

func claudeTranscript(root string) string {
	return filepath.Join(root, "-tmp-proj", overviewClaudeID+".jsonl")
}

// A watcher syncs a running transcript, then syncs only what was appended.
func TestOverviewStatus_ClaudeLiveAppend(t *testing.T) {
	prompt := claudeUserLine("cli", ago(3*time.Hour), "u1", "null", `"fix the login timeout"`)
	reply := claudeAsstLine("cli", ago(2*time.Hour), "a1", "u1", "end_turn", `[{"type":"text","text":"Fixed."}]`)
	oneShotPrompt := fmt.Sprintf(`{"type":"user","timestamp":%q,"uuid":"u1","parentUuid":null,"sessionId":%q,"cwd":"/tmp/proj","entrypoint":"sdk-cli","turnOrigin":"sdk","message":{"role":"user","content":"fix the login timeout"}}`,
		ago(3*time.Hour), overviewClaudeID)
	oneShotReply := claudeAsstLine("sdk-cli", ago(2*time.Hour), "a1", "u1", "end_turn", `[{"type":"text","text":"Fixed."}]`)
	sidechain := func(line string) string {
		return strings.Replace(line, `{"type"`, `{"isSidechain":true,"agentId":"abc123","type"`, 1)
	}
	bookkeeping := fmt.Sprintf(`{"type":"system","subtype":"turn_duration","durationMs":1200,"timestamp":%q,"uuid":"s1","parentUuid":"a1","sessionId":%q}`,
		ago(2*time.Hour), overviewClaudeID)
	followUp := claudeUserLine("cli", ago(5*time.Second), "u2", `"a1"`, `"one more thing"`)
	exit := claudeUserLine("cli", ago(time.Minute), "u2", `"a1"`, `"<command-name>/exit</command-name>\n<command-message>exit</command-message>\n<command-args></command-args>"`)
	bye := claudeUserLine("cli", ago(time.Minute), "u3", `"u2"`, `"<local-command-stdout>Bye!</local-command-stdout>"`)

	tests := []struct {
		name            string
		subagent        bool
		stored, written []string
		status          string
		noGuess         bool
	}{
		{"interactive turn finishes", false, []string{prompt}, []string{reply}, "waiting_on_user", false},
		{"one-shot run finishes", false, []string{oneShotPrompt}, []string{oneShotReply}, "ended", false},
		{"subagent finishes", true, []string{sidechain(prompt)}, []string{sidechain(reply)}, "ended", false},
		{"bookkeeping after finished turn", false, []string{prompt, reply}, []string{bookkeeping}, "waiting_on_user", false},
		{"new prompt after finished turn", false, []string{prompt, reply}, []string{followUp}, "possibly_working", false},
		// A session closed with /exit ended, however recent.
		{"exit after finished turn", false, []string{prompt, reply}, []string{exit, bye}, "ended", true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			path, id := claudeTranscript(root), overviewClaudeID
			if tc.subagent {
				writeTranscript(t, path, prompt)
				path = filepath.Join(root, "-tmp-proj", overviewClaudeID, "subagents", "agent-abc123.jsonl")
				id = "agent-abc123"
			}
			writeTranscript(t, path, tc.stored...)
			d := dbtest.OpenTestDB(t)
			e := sync.NewEngine(t.Context(), d, sync.EngineConfig{
				AgentDirs: map[parser.AgentType][]string{parser.AgentClaude: {root}},
				Machine:   "host-a",
			})
			t.Cleanup(e.Close)
			e.SyncAll(t.Context(), nil)

			f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o644)
			require.NoError(t, err)
			_, err = f.WriteString(strings.Join(tc.written, "\n") + "\n")
			require.NoError(t, err)
			require.NoError(t, f.Close())
			e.SyncPaths([]string{path})

			ts := &toolset{svc: service.NewDirectBackend(d, nil), now: func() time.Time { return fixedNow }}
			_, out, err := ts.sessionOverview(t.Context(), nil, sessionOverviewIn{SessionID: id})
			require.NoError(t, err)
			assert.Equal(t, tc.status, out.Status)
			if tc.noGuess {
				assert.Empty(t, out.StatusGuess)
			}
		})
	}
}
