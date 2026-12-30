package parsediff_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/dbtest"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/sync"
	"go.kenn.io/agentsview/internal/sync/parsediff"
)

// A Cursor transcript over the read cap is skipped, not failed, so one
// oversized file cannot mark a whole sync pass as failed, and a session
// archived before the transcript grew past the cap keeps its stored rows.
func TestSyncEngineCursorOversizedTranscriptIsSkipped(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	transcripts := filepath.Join(root, "Users-helix-Code-app", "agent-transcripts")
	require.NoError(t, os.MkdirAll(transcripts, 0o755))
	grownID := "aaaaaaaa-bbbb-4ccc-8ddd-000000000001"
	grownPath := filepath.Join(transcripts, grownID+".jsonl")
	require.NoError(t, os.WriteFile(grownPath, []byte(
		`{"role":"user","message":{"content":"first question"}}`+"\n",
	), 0o644))

	d := dbtest.OpenTestDB(t)
	newEngine := func() *sync.Engine {
		e := sync.NewEngine(t.Context(), d, sync.EngineConfig{
			AgentDirs: map[parser.AgentType][]string{parser.AgentCursor: {root}},
			Machine:   "local",
		})
		t.Cleanup(func() { e.Close() })
		return e
	}

	first := newEngine()
	stats := first.SyncAll(t.Context(), nil)
	require.Zero(t, stats.Failed)
	grownFullID := "cursor:" + grownID
	stored, err := d.GetSession(t.Context(), grownFullID)
	require.NoError(t, err)
	require.NotNil(t, stored)
	require.Equal(t, 1, stored.MessageCount)

	// One JSONL record larger than the whole-file cap, as Cursor writes
	// when a message embeds a huge fetched payload.
	huge := `{"role":"user","message":{"content":[{"type":"text","text":"` +
		strings.Repeat("x", 11<<20) + `"}]}}` + "\n"
	require.NoError(t, os.WriteFile(grownPath, []byte(
		`{"role":"user","message":{"content":"first question"}}`+"\n"+huge,
	), 0o644))
	changedAt := time.Now().Add(2 * time.Second)
	require.NoError(t, os.Chtimes(grownPath, changedAt, changedAt))
	freshID := "aaaaaaaa-bbbb-4ccc-8ddd-000000000002"
	require.NoError(t, os.WriteFile(
		filepath.Join(transcripts, freshID+".jsonl"), []byte(huge), 0o644,
	))

	second := newEngine()
	stats = second.SyncAll(t.Context(), nil)
	assert.Zero(t, stats.Failed)
	assert.False(t, stats.Aborted)
	assert.GreaterOrEqual(t, stats.Skipped, 2)

	stored, err = d.GetSession(t.Context(), grownFullID)
	require.NoError(t, err)
	require.NotNil(t, stored)
	assert.Equal(t, 1, stored.MessageCount)
	assert.Nil(t, stored.DeletedAt)
	assert.Nil(t, stored.SourceMissingAt)

	fresh, err := d.GetSession(t.Context(), "cursor:"+freshID)
	require.NoError(t, err)
	assert.Nil(t, fresh)

	// Parse-diff must not report the archived session as parser drift just
	// because its transcript is now too large to parse.
	diff := sync.NewDiffEngine(t.Context(), d, sync.EngineConfig{
		AgentDirs: map[parser.AgentType][]string{parser.AgentCursor: {root}},
		Machine:   "local",
	})
	t.Cleanup(func() { diff.Close() })
	report, err := parsediff.Run(t.Context(), diff, parsediff.Options{
		Agents: []parser.AgentType{parser.AgentCursor},
	})
	require.NoError(t, err)
	assert.Zero(t, report.Totals.Changed)
	assert.Zero(t, report.Totals.ParseErrors)
	assert.False(t, report.HasFailures())
}
