package sync_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/dbtest"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/sync"
)

// Raising cursor_max_transcript_mb imports a transcript an earlier pass
// skipped, even though its skip-cache entry is still warm. This test changes
// the process-wide cap, so it must not run in parallel.
func TestSyncEngineCursorRaisedCapImportsSkippedTranscript(t *testing.T) {
	t.Cleanup(func() { parser.SetCursorMaxTranscriptMB(0) })
	root := t.TempDir()
	transcripts := filepath.Join(root, "Users-helix-Code-app", "agent-transcripts")
	require.NoError(t, os.MkdirAll(transcripts, 0o755))
	id := "aaaaaaaa-bbbb-4ccc-8ddd-000000000003"
	huge := `{"role":"user","message":{"content":[{"type":"text","text":"` +
		strings.Repeat("x", 11<<20) + `"}]}}` + "\n"
	require.NoError(t, os.WriteFile(
		filepath.Join(transcripts, id+".jsonl"), []byte(huge), 0o644,
	))

	d := dbtest.OpenTestDB(t)
	newEngine := func() *sync.Engine {
		e := sync.NewEngine(t.Context(), d, sync.EngineConfig{
			AgentDirs: map[parser.AgentType][]string{parser.AgentCursor: {root}},
			Machine:   "local",
		})
		t.Cleanup(func() { e.Close() })
		return e
	}
	fullID := "cursor:" + id

	e := newEngine()
	stats := e.SyncAll(t.Context(), nil)
	require.Zero(t, stats.Failed)
	require.Equal(t, 1, stats.Skipped)
	stored, err := d.GetSession(t.Context(), fullID)
	require.NoError(t, err)
	require.Nil(t, stored)

	parser.SetCursorMaxTranscriptMB(12)
	stats = e.SyncAll(t.Context(), nil)
	assert.Zero(t, stats.Failed)
	assert.Equal(t, 1, stats.Synced)
	stored, err = d.GetSession(t.Context(), fullID)
	require.NoError(t, err)
	require.NotNil(t, stored)
	assert.Equal(t, 1, stored.MessageCount)

	// Lowering the cap again skips the transcript and keeps the stored session.
	parser.SetCursorMaxTranscriptMB(0)
	stats = newEngine().SyncAll(t.Context(), nil)
	assert.Zero(t, stats.Failed)
	assert.Equal(t, 1, stats.Skipped)
	stored, err = d.GetSession(t.Context(), fullID)
	require.NoError(t, err)
	require.NotNil(t, stored)
	assert.Nil(t, stored.SourceMissingAt)
}
