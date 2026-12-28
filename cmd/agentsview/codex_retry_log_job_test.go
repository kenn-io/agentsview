package main

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/cli/clitest"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/dbtest"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/poller"
	syncpkg "go.kenn.io/agentsview/internal/sync"
)

func TestCodexRetryLogJob(t *testing.T) {
	ctx := t.Context()
	home := t.TempDir()
	root := filepath.Join(home, "sessions")
	require.NoError(t, os.MkdirAll(root, 0o700))
	archive := dbtest.OpenTestDB(t)
	engine := syncpkg.NewEngine(ctx, archive, syncpkg.EngineConfig{
		AgentDirs: map[parser.AgentType][]string{parser.AgentCodex: {root}}, Machine: "local",
	})
	t.Cleanup(engine.Close)
	const thread = "11111111-1111-4111-8111-111111111111"
	const turn = "33333333-3333-4333-8333-333333333333"
	store := clitest.NewSessionRetryLog(t, home)
	clitest.WriteSessionRetryWarning(t, store, thread, turn, "Selected model is at capacity.", time.Date(2026, 2, 1, 14, 0, 0, 0, time.UTC))
	list := func() []db.CodexRetryEvent {
		t.Helper()
		events, err := archive.ListCodexRetryEvents(ctx, db.CodexRetryFilter{})
		require.NoError(t, err)
		return events
	}

	active := false
	job := codexRetryLogJob(engine, nil, func() bool { return active })
	require.NoError(t, job.Run(ctx))
	assert.Empty(t, list(), "a paused collection must not read the log")

	// The scheduler collects the warning with no filesystem event at all.
	active = true
	scheduler := poller.Start(ctx, job)
	t.Cleanup(scheduler.Wait)
	require.Eventually(t, func() bool { return len(list()) == 1 }, 10*time.Second, 20*time.Millisecond)
	assert.Equal(t, "Selected model is at capacity.", list()[0].Reason)
}
