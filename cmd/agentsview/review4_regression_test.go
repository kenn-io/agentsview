package main

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/testjsonl"

	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/sync"
)

func TestReviewInProcessUpgradeClears(t *testing.T) {
	t.Setenv("T3CODE_HOME", t.TempDir())
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("requires filesystem read permissions")
	}
	cfg := testConfigWithClaudeFixture(t)
	database, _ := openTestWriteDB(t, cfg)
	require.NoError(t, database.Update(t.Context(), func(tx *sql.Tx) error {
		_, err := tx.ExecContext(t.Context(), "INSERT OR REPLACE INTO stats(key, value) VALUES ('scoped_upgrade_pending', 1)")
		return err
	}))
	bad := filepath.Join(cfg.AgentDirs[parser.AgentClaude][0], "-home-proj0", "session0.jsonl")
	require.NoError(t, os.Chmod(bad, 0))
	defer func() { _ = os.Chmod(bad, 0o600) }()
	engine := sync.NewEngine(t.Context(), database, workerEngineConfig(cfg))
	defer engine.Close()
	for pass := 1; pass <= 3; pass++ {
		stats := engine.SyncAll(t.Context(), nil)
		pending, err := database.ScopedUpgradePending(t.Context())
		require.NoError(t, err)
		t.Logf("pass %d synced=%d skipped=%d failed=%d reconciled=%v pending=%v", pass, stats.Synced, stats.Skipped, stats.Failed, engine.StartupReconciled(), pending)
		if pass == 3 {
			require.False(t, pending, "upgrade_pending must clear in process")
		}
	}
}

func reviewWrite(t *testing.T, path string) {
	t.Helper()
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
	require.NoError(t, os.WriteFile(path, []byte(testjsonl.NewSessionBuilder().
		AddClaudeUser("2026-01-01T00:00:00Z", "hello").
		AddClaudeAssistant("2026-01-01T00:00:01Z", "hi").String()), 0o644))
}

// Walk: daemon startup with one permanently unreadable source among many.
func TestReviewStartupWalkOneBadFile(t *testing.T) {
	t.Setenv("T3CODE_HOME", t.TempDir())
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("requires filesystem read permissions")
	}
	cfg := testConfigWithClaudeFixture(t)
	root := cfg.AgentDirs[parser.AgentClaude][0]
	for i := range 270 {
		reviewWrite(t, filepath.Join(root, "-home-zz", fmt.Sprintf("s%05d.jsonl", i)))
	}
	bad := filepath.Join(root, "-home-proj0", "a0000.jsonl")
	reviewWrite(t, bad)
	require.NoError(t, os.Chmod(bad, 0))
	defer func() { _ = os.Chmod(bad, 0o600) }()
	database, lock := openTestWriteDB(t, cfg)
	require.NoError(t, database.Update(t.Context(), func(tx *sql.Tx) error {
		_, err := tx.ExecContext(t.Context(), "INSERT OR REPLACE INTO stats(key, value) VALUES ('scoped_upgrade_pending', 1)")
		return err
	}))
	var batches []sync.WatchBatch
	ecfg := workerEngineConfig(cfg)
	ecfg.OnRebuildDeferred = func(b sync.WatchBatch) bool { batches = append(batches, b); return true }
	engine := sync.NewEngine(t.Context(), database, ecfg)
	defer engine.Close()
	restore := stubLaunchSyncWorker(t, func(ctx context.Context, cfg config.Config, req syncWorkerRequest, _ func(workerLine)) (workerResult, error) {
		var result workerResult
		err := runSyncWorkerStartup(ctx, cfg, req, func(l workerLine) {
			if l.Result != nil {
				result = *l.Result
			}
		}, func(sync.Progress) {})
		if result.Status != "ok" {
			return result, &workerReportedError{detail: result.Error}
		}
		return result, err
	})
	defer restore()

	// Same sequence as runServe's completeWorkerStartup.
	result, err := runWorkerWritePass(t.Context(), t.Context(), cfg, engine, database, lock, "startup", nil)
	t.Logf("worker: status=%s failed=%d onlyFile=%v err=%v", result.Status, result.Failed, result.OnlyFileFailures, err)
	pending, pendingErr := database.ScopedUpgradePending(t.Context())
	require.NoError(t, pendingErr)
	assert.True(t, pending, "the worker must leave the marker set until its failed file is queued")
	wr, _ := startupWorkerOutcome(result, err)
	stats := statsFromWorkerResult(wr)
	if !queueWorkerRetries(t.Context(), engine, database, wr, &stats, err) {
		stats.Aborted = true
	}
	pending, pendingErr = database.ScopedUpgradePending(t.Context())
	require.NoError(t, pendingErr)
	assert.False(t, pending, "the daemon may clear the marker after retaining the retry")
	later := filepath.Join(root, "-home-zz", "s00269.jsonl")
	f, openErr := os.OpenFile(later, os.O_APPEND|os.O_WRONLY, 0)
	require.NoError(t, openErr)
	_, openErr = f.WriteString(testjsonl.NewSessionBuilder().AddClaudeUser("2026-01-01T00:00:02Z", "later").String())
	require.NoError(t, openErr)
	require.NoError(t, f.Close())
	completeWorkerStartupReconciliation(t.Context(), reconcileRootPaths(cfg), stats,
		engine.RetainSubagentLinkRetry, engine,
		func(b sync.WatchBatch) bool { batches = append(batches, b); return true },
		func(s sync.SyncStats, e error) { t.Logf("recorded gapErr=%v", e); engine.RecordStartupReconciled(s, e) })
	assert.True(t, engine.StartupReconciled(), "startup_pending must clear when only a separately retried file failed")

	require.NotEmpty(t, batches)
	assert.Equal(t, []string{bad}, batches[0].Paths)
	assert.False(t, batches[0].FullSync)
	require.Len(t, batches, 2)
	assert.Equal(t, []string{bad}, batches[1].Paths)
	laterSession, getErr := database.GetSessionFull(t.Context(), "s00269")
	require.NoError(t, getErr)
	require.NotNil(t, laterSession)
	assert.Equal(t, 3, laterSession.MessageCount)
}

func TestReviewUnavailableWatcherQueue(t *testing.T) {
	t.Setenv("T3CODE_HOME", t.TempDir())
	original := newFileWatcher
	t.Cleanup(func() { newFileWatcher = original })
	newFileWatcher = func(time.Duration, time.Duration, sync.WatchCallback, []string, sync.WatcherOptions) (*sync.Watcher, error) {
		return nil, errors.New("unavailable")
	}
	watcher := startFileWatcher(config.Config{}, time.Second, nil, nil, sync.WatcherOptions{})
	assert.Nil(t, watcher.queueRetry)
	cfg := testConfigWithClaudeFixture(t)
	database, _ := openTestWriteDB(t, cfg)
	require.NoError(t, database.Update(t.Context(), func(tx *sql.Tx) error {
		_, err := tx.ExecContext(t.Context(), "INSERT OR REPLACE INTO stats(key, value) VALUES ('scoped_upgrade_pending', 1)")
		return err
	}))
	ingestion := &daemonIngestion{watchers: &ingestionWatchers{queueRetry: watcher.queueRetry}}
	ecfg := workerEngineConfig(cfg)
	ecfg.OnRebuildDeferred = ingestion.QueueWatchRetry
	engine := sync.NewEngine(t.Context(), database, ecfg)
	t.Cleanup(engine.Close)
	result := workerResult{Status: "failed", DiscoveryComplete: true, Failed: 1, OnlyFileFailures: true, FileRetry: sync.WatchBatch{Paths: []string{"/unreadable"}}}
	stats := statsFromWorkerResult(result)
	assert.False(t, queueWorkerRetries(t.Context(), engine, database, result, &stats, &workerReportedError{detail: "unreadable"}))
	pending, err := database.ScopedUpgradePending(t.Context())
	require.NoError(t, err)
	assert.True(t, pending)
}
