package sync

import (
	"database/sql"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/testutil"
)

func TestStartupSignalBackfillLetsWaitersRun(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	database := openTestDB(t)
	engine := NewEngine(ctx, database, EngineConfig{Machine: "local"})
	t.Cleanup(engine.Close)
	for i := range 2 {
		id := fmt.Sprintf("session-%03d", i)
		require.NoError(t, database.UpsertSession(ctx, db.Session{ID: id, Project: "p", Machine: "m", Agent: "claude", MessageCount: 1}))
		require.NoError(t, database.ReplaceSessionMessages(ctx, id, []db.Message{{SessionID: id, Role: "user", Content: "hello"}}))
	}

	reader, err := sql.Open("sqlite3", database.Path())
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, reader.Close()) })
	writerHeld := make(chan struct{})
	releaseWriter := make(chan struct{})
	writerDone := make(chan error, 1)
	go func() {
		writerDone <- database.WithSessionParentWriter(ctx, func(*db.SessionParentWriter) error {
			close(writerHeld)
			select {
			case <-releaseWriter:
			case <-ctx.Done():
				return ctx.Err()
			}
			return nil
		})
	}()
	<-writerHeld
	t.Cleanup(func() { require.NoError(t, testutil.RequireReceiveWithin(t, writerDone, 10*time.Second)) })
	released := false
	t.Cleanup(func() {
		if !released {
			close(releaseWriter)
		}
	})
	done := make(chan error, 1)
	go func() { done <- engine.RunStartupSignalBackfill(ctx, database) }()
	require.Eventually(t, func() bool { return engine.syncMu.owner.Load() != nil }, 10*time.Second, time.Millisecond)
	type result struct {
		stale int
		err   error
	}
	order := make(chan result, 1)
	go func() {
		engine.syncMu.LockLive()
		defer engine.syncMu.Unlock()
		var stale int
		err := reader.QueryRowContext(ctx, `SELECT count(*) FROM sessions WHERE quality_signal_version < ?`, db.CurrentQualitySignalVersion).Scan(&stale)
		order <- result{stale, err}
	}()
	require.Eventually(t, func() bool { return engine.syncMu.waiting() == 1 }, 10*time.Second, time.Millisecond)
	close(releaseWriter)
	released = true
	got := testutil.RequireReceiveWithin(t, order, 10*time.Second)
	require.NoError(t, got.err)
	assert.Positive(t, got.stale)
	require.NoError(t, testutil.RequireReceiveWithin(t, done, 10*time.Second))
}

func TestStartupSignalBackfillCurrentDoesNotWaitForSyncLock(t *testing.T) {
	t.Parallel()
	database := openTestDB(t)
	require.NoError(t, database.MarkSignalsBackfillDone(t.Context()))
	engine := NewEngine(t.Context(), database, EngineConfig{Machine: "local"})
	t.Cleanup(engine.Close)
	engine.syncMu.Lock()
	defer engine.syncMu.Unlock()
	done := make(chan error, 1)
	go func() { done <- engine.RunStartupSignalBackfill(t.Context(), database) }()
	err := testutil.RequireReceiveWithin(t, done, 10*time.Second)
	require.NoError(t, err)
}

func TestStartupSignalBackfillDuringWriterHandoff(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	database := openTestDB(t)
	engine := NewEngine(ctx, database, EngineConfig{Machine: "local"})
	t.Cleanup(engine.Close)
	for _, id := range []string{"a"} {
		require.NoError(t, database.UpsertSession(ctx, db.Session{ID: id, Project: "p", Machine: "m", Agent: "claude", MessageCount: 1}))
		require.NoError(t, database.ReplaceSessionMessages(ctx, id, []db.Message{{SessionID: id, Role: "user", Content: "hello"}}))
	}

	engine.syncMu.Lock()
	locked := true
	t.Cleanup(func() {
		if database.WriterClosed() {
			assert.NoError(t, database.ReopenWriter())
		}
		if locked {
			engine.syncMu.Unlock()
		}
	})
	require.NoError(t, database.CloseWriter())
	done := make(chan error, 1)
	go func() { done <- engine.RunStartupSignalBackfill(ctx, database) }()
	require.Eventually(t, func() bool { return engine.syncMu.waiting() > 0 || len(done) > 0 }, 10*time.Second, time.Millisecond)
	require.NoError(t, database.ReopenWriter())
	engine.syncMu.Unlock()
	locked = false
	require.NoError(t, testutil.RequireReceiveWithin(t, done, 10*time.Second))
}
