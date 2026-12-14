package sync

import (
	"context"
	"database/sql"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
)

func TestStartupSignalBackfillLetsWaitersRun(t *testing.T) {
	ctx := t.Context()
	database := openTestDB(t)
	engine := NewEngine(ctx, database, EngineConfig{Machine: "local"})
	t.Cleanup(engine.Close)
	for i := range 100 {
		id := fmt.Sprintf("session-%03d", i)
		require.NoError(t, database.UpsertSession(ctx, db.Session{ID: id, Project: "p", Machine: "m", Agent: "claude", MessageCount: 1}))
		require.NoError(t, database.ReplaceSessionMessages(ctx, id, []db.Message{{SessionID: id, Role: "user", Content: "hello"}}))
	}

	reader, err := sql.Open("sqlite3", database.Path())
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, reader.Close()) })
	writer, err := reader.Conn(ctx)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, writer.Close()) })
	_, err = writer.ExecContext(ctx, `BEGIN IMMEDIATE`)
	require.NoError(t, err)
	t.Cleanup(func() { _, _ = writer.ExecContext(context.WithoutCancel(ctx), `ROLLBACK`) })
	done := make(chan error, 1)
	go func() { done <- engine.RunStartupSignalBackfill(ctx, database) }()
	require.Eventually(t, func() bool { return engine.syncMu.owner.Load() != nil }, 10*time.Second, time.Millisecond)
	type result struct {
		name  string
		stale int
		err   error
	}
	order := make(chan result, 2)
	check := func(name string, live bool) {
		if live {
			engine.syncMu.LockLive()
		} else {
			engine.syncMu.Lock()
		}
		defer engine.syncMu.Unlock()
		var stale int
		err := reader.QueryRowContext(ctx, `SELECT count(*) FROM sessions WHERE quality_signal_version < ?`, db.CurrentQualitySignalVersion).Scan(&stale)
		order <- result{name, stale, err}
	}
	go check("ordinary", false)
	require.Eventually(t, func() bool { return engine.syncMu.waiting() == 1 }, 10*time.Second, time.Millisecond)
	go check("live", true)
	require.Eventually(t, func() bool { return engine.syncMu.waiting() == 2 }, 10*time.Second, time.Millisecond)
	_, err = writer.ExecContext(ctx, `ROLLBACK`)
	require.NoError(t, err)
	var names []string
	for range 2 {
		got := requireReceiveWithin(t, order, 10*time.Second)
		require.NoError(t, got.err)
		names = append(names, got.name)
		assert.Positive(t, got.stale)
	}
	assert.ElementsMatch(t, []string{"live", "ordinary"}, names)
	if err := requireReceiveWithin(t, done, 10*time.Second); err != nil {
		require.ErrorContains(t, err, "backfill incomplete")
		require.NoError(t, engine.RunStartupSignalBackfill(ctx, database))
	}

	var stale, marker int
	require.NoError(t, reader.QueryRowContext(ctx, `SELECT count(*) FROM sessions WHERE quality_signal_version < ?`, db.CurrentQualitySignalVersion).Scan(&stale))
	require.NoError(t, reader.QueryRowContext(ctx, `SELECT value FROM stats WHERE key = 'session_quality_signals_v1'`).Scan(&marker))
	assert.Zero(t, stale)
	assert.Equal(t, 1, marker)
}

func TestStartupSignalBackfillCurrentDoesNotWaitForSyncLock(t *testing.T) {
	database := openTestDB(t)
	engine := NewEngine(t.Context(), database, EngineConfig{Machine: "local"})
	t.Cleanup(engine.Close)
	engine.syncMu.Lock()
	defer engine.syncMu.Unlock()
	done := make(chan error, 1)
	go func() { done <- engine.RunStartupSignalBackfill(t.Context(), database) }()
	err := requireReceiveWithin(t, done, 10*time.Second)
	require.NoError(t, err)
}

func TestStartupSignalBackfillDuringWriterHandoff(t *testing.T) {
	ctx := t.Context()
	database := openTestDB(t)
	engine := NewEngine(ctx, database, EngineConfig{Machine: "local"})
	t.Cleanup(engine.Close)
	for _, id := range []string{"a", "b", "c"} {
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
	require.NoError(t, requireReceiveWithin(t, done, 10*time.Second))

	reader, err := sql.Open("sqlite3", database.Path())
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, reader.Close()) })
	var stale, marker int
	require.NoError(t, reader.QueryRowContext(ctx, `SELECT count(*) FROM sessions WHERE quality_signal_version < ?`, db.CurrentQualitySignalVersion).Scan(&stale))
	require.NoError(t, reader.QueryRowContext(ctx, `SELECT value FROM stats WHERE key = 'session_quality_signals_v1'`).Scan(&marker))
	assert.Zero(t, stale)
	assert.Equal(t, 1, marker)
}

func TestStartupSignalBackfillMatchesDirectBackfill(t *testing.T) {
	ctx := t.Context()
	var results [][]string
	for _, startup := range []bool{false, true} {
		database := openTestDB(t)
		engine := NewEngine(ctx, database, EngineConfig{Machine: "local"})
		t.Cleanup(engine.Close)
		for _, id := range []string{"a", "b", "c"} {
			require.NoError(t, database.UpsertSession(ctx, db.Session{ID: id, Project: "p", Machine: "m", Agent: "claude", MessageCount: 1}))
			require.NoError(t, database.ReplaceSessionMessages(ctx, id, []db.Message{{SessionID: id, Role: "user", Content: "hello"}}))
		}
		if startup {
			require.NoError(t, engine.RunStartupSignalBackfill(ctx, database))
		} else {
			require.NoError(t, database.BackfillSignals(ctx, engine.BackfillSignalComputer()))
		}
		reader, err := sql.Open("sqlite3", database.Path())
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, reader.Close()) })
		rows, err := reader.QueryContext(ctx, `SELECT json_array(id, tool_failure_signal_count, tool_retry_count, edit_churn_count, consecutive_failure_max, outcome, outcome_confidence, ended_with_role, final_failure_streak, compaction_count, mid_task_compaction_count, context_pressure_max, health_score, health_grade, has_tool_calls, has_context_data, quality_signal_version, short_prompt_count, unstructured_start, missing_success_criteria_count, missing_verification_count, duplicate_prompt_count, no_code_context_count, runaway_tool_loop_count) FROM sessions ORDER BY id`)
		require.NoError(t, err)
		defer rows.Close()
		var signals []string
		for rows.Next() {
			var signal string
			require.NoError(t, rows.Scan(&signal))
			signals = append(signals, signal)
		}
		require.NoError(t, rows.Err())
		results = append(results, signals)
	}
	assert.Equal(t, results[0], results[1])
}
