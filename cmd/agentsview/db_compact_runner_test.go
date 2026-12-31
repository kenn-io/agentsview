package main

import (
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/archivedb"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/rebuilddb"
	syncpkg "go.kenn.io/agentsview/internal/sync"
)

func TestForegroundCompactRunnerResultAndBusy(t *testing.T) {
	database, err := archivedb.Wrap(db.Open(t.Context(), filepath.Join(t.TempDir(), "sessions.db")))
	require.NoError(t, err)
	defer database.Close()
	engine := syncpkg.NewEngine(t.Context(), database, syncpkg.EngineConfig{})
	defer engine.Close()

	result, err := newForegroundCompactRunner(engine, database)(
		t.Context(), rebuilddb.CompactOptions{StagingDir: t.TempDir()},
	)
	require.NoError(t, err)
	require.Positive(t, result.Before.DatabaseBytes)
	require.Positive(t, result.After.DatabaseBytes)

	started, release := make(chan struct{}), make(chan struct{})
	done := make(chan error, 1)
	go func() { done <- engine.TryRunExclusive(func() error { close(started); <-release; return nil }) }()
	<-started
	_, err = newForegroundCompactRunner(engine, database)(t.Context(), rebuilddb.CompactOptions{StagingDir: t.TempDir()})
	close(release)
	require.NoError(t, <-done)
	require.ErrorIs(t, err, syncpkg.ErrSyncInProgress)
}
