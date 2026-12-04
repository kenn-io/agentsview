package sync

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/testjsonl"
)

func TestWriteTurnHoldDrop(t *testing.T) {
	acquired, released := 0, 0
	ctx := WithWriteTurn(t.Context(), func(context.Context) (func(), error) {
		acquired++
		return func() { released++ }, nil
	})
	turn := writeTurnFrom(ctx)
	require.NoError(t, turn.hold(ctx))
	require.NoError(t, turn.hold(ctx))
	turn.drop()
	turn.drop()
	require.Equal(t, 1, acquired)
	require.Equal(t, 1, released)
	release, err := HoldWriteTurn(t.Context())
	require.NoError(t, err)
	release()
}

func TestWriteTurnFailureAbortsBatch(t *testing.T) {
	want := errors.New("lock failed")
	ctx := WithWriteTurn(t.Context(), func(context.Context) (func(), error) { return nil, want })
	e := &Engine{}
	results := make(chan syncJob, 1)
	results <- syncJob{}
	stats := e.collectAndBatchWithOptions(ctx, results, 1, 1, nil, syncWriteDefault, collectAndBatchOptions{})
	require.True(t, stats.Aborted)
	require.Zero(t, stats.Synced)
}

func TestWriteTurnLaterFailureAbortsSync(t *testing.T) {
	for _, route := range []string{"full", "changed"} {
		t.Run(route, func(t *testing.T) {
			root := t.TempDir()
			project := filepath.Join(root, "project")
			require.NoError(t, os.MkdirAll(project, 0o700))
			path := filepath.Join(project, "session.jsonl")
			content := testjsonl.NewSessionBuilder().AddClaudeUser("2024-01-01T00:00:00Z", "session").String()
			require.NoError(t, os.WriteFile(path, []byte(content), 0o600))
			database := openTestDB(t)
			engine := NewEngine(t.Context(), database, EngineConfig{AgentDirs: map[parser.AgentType][]string{parser.AgentClaude: {root}}, Machine: "local", Ephemeral: true})
			t.Cleanup(engine.Close)
			attempts := 0
			ctx := WithWriteTurn(t.Context(), func(context.Context) (func(), error) {
				attempts++
				if attempts == 2 {
					return nil, errors.New("turn failed")
				}
				return func() {}, nil
			})
			if route == "full" {
				stats := engine.SyncAll(ctx, nil)
				require.True(t, stats.Aborted)
			} else {
				result, err := engine.SyncChangedPathPlanContext(ctx, ChangedPathPlan{Files: []parser.DiscoveredFile{{Path: path, Agent: parser.AgentClaude}}}, nil)
				require.Error(t, err)
				require.True(t, result.Stats.Aborted)
			}
			require.Equal(t, 2, attempts)
		})
	}
}

func TestRemoteFinalizationLetsLocalWriteRun(t *testing.T) {
	root := t.TempDir()
	project := filepath.Join(root, "project")
	require.NoError(t, os.MkdirAll(project, 0o700))
	path := filepath.Join(project, "session.jsonl")
	content := testjsonl.NewSessionBuilder().AddClaudeUser("2024-01-01T00:00:00Z", "session").String()
	require.NoError(t, os.WriteFile(path, []byte(content), 0o600))
	database := openTestDB(t)
	owner := NewEngine(t.Context(), database, EngineConfig{Machine: "local"})
	remote := NewEngine(t.Context(), database, EngineConfig{AgentDirs: map[parser.AgentType][]string{parser.AgentClaude: {root}}, Machine: "remote", Ephemeral: true})
	t.Cleanup(owner.Close)
	t.Cleanup(remote.Close)
	ctx := WithWriteTurn(t.Context(), owner.HoldExclusiveCtx)
	finalizing, resume := make(chan struct{}), make(chan struct{})
	done := make(chan SyncStats, 1)
	go func() {
		var stats SyncStats
		_ = remote.RunExclusive(func() error {
			stats = remote.syncAllLocked(ctx, func(p Progress) {
				if p.Detail == finalizingAllLinksDetail {
					close(finalizing)
					<-resume
				}
			}, time.Time{}, nil, syncWriteBulk, false, false)
			return nil
		})
		done <- stats
	}()
	select {
	case <-finalizing:
	case <-time.After(10 * time.Second):
		require.FailNow(t, "remote finalization did not start")
	}
	localDone := make(chan error, 1)
	go func() {
		localDone <- owner.RunExclusive(func() error {
			_, err := database.InsertInsight(t.Context(), db.Insight{Type: "daily_activity", DateFrom: "2025-01-15", DateTo: "2025-01-15", Agent: "claude", Content: "summary"})
			return err
		})
	}()
	select {
	case err := <-localDone:
		require.NoError(t, err)
	case <-time.After(10 * time.Second):
		close(resume)
		require.FailNow(t, "local write waited for paused finalization")
	}
	close(resume)
	select {
	case stats := <-done:
		require.True(t, stats.ProcessingComplete())
	case <-time.After(10 * time.Second):
		require.FailNow(t, "remote finalization did not finish")
	}
}
