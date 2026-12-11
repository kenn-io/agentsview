package mcp

import (
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/dbtest"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/sync"
	"go.kenn.io/agentsview/internal/testjsonl"
)

// A Claude transcript closed with /exit goes through a real sync, so the
// overview sees /exit as the parser stores it, and reports ended however recent.
func TestOverviewStatus_ClaudeExit(t *testing.T) {
	const id = "11111111-1111-4111-8111-111111111111"
	root := t.TempDir()
	exit := testjsonl.ClaudeUserJSON("<command-name>/exit</command-name>\n<command-message>exit</command-message>\n<command-args></command-args>", fixedNow.Add(-time.Minute).Format(time.RFC3339))
	dbtest.WriteTestFile(t, filepath.Join(root, "-tmp-proj", id+".jsonl"), []byte(testjsonl.JoinJSONL(exit)))
	ts, d := newTestToolset(t)
	e := sync.NewEngine(t.Context(), d, sync.EngineConfig{
		AgentDirs: map[parser.AgentType][]string{parser.AgentClaude: {root}},
		Machine:   "host-a",
	})
	t.Cleanup(e.Close)
	e.SyncAll(t.Context(), nil)

	_, out, err := ts.sessionOverview(t.Context(), nil, sessionOverviewIn{SessionID: id})
	require.NoError(t, err)
	assert.Equal(t, "ended", out.Status)
	assert.Empty(t, out.StatusGuess)
}
