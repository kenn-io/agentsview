package sync

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/testjsonl"
)

func TestWriteTurnBoundsDetachedCleanupAfterCancellation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		pass, cancel := context.WithCancel(t.Context())
		attempts := 0
		ctx := WithWriteTurn(pass, func(ctx context.Context) (func(), error) {
			attempts++
			cancel()
			<-ctx.Done()
			return nil, ctx.Err()
		})
		guard, stop := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		defer stop()
		start := time.Now()
		require.Error(t, writeTurnFrom(ctx).hold(guard))
		require.Equal(t, 5*time.Second, time.Since(start))
		require.Error(t, writeTurnFrom(ctx).hold(guard))
		require.Equal(t, 1, attempts)
	})
}

func TestWriteTurnCanceledAcquisitionAllowsCleanup(t *testing.T) {
	for _, cancelBefore := range []bool{true, false} {
		t.Run(fmt.Sprintf("cancel_before_%t", cancelBefore), func(t *testing.T) {
			pass, cancel := context.WithCancel(t.Context())
			defer cancel()
			started := make(chan struct{})
			attempts := 0
			ctx := WithWriteTurn(pass, func(ctx context.Context) (func(), error) {
				attempts++
				if attempts == 1 {
					close(started)
					<-ctx.Done()
					return nil, ctx.Err()
				}
				return func() {}, nil
			})
			if cancelBefore {
				cancel()
			}
			done := make(chan error, 1)
			go func() { done <- writeTurnFrom(ctx).hold(ctx) }()
			<-started
			cancel()
			require.ErrorIs(t, <-done, context.Canceled)
			release, err := HoldWriteTurn(context.WithoutCancel(ctx))
			require.NoError(t, err)
			release()
			require.Equal(t, 2, attempts)
		})
	}
}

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

func TestWriteTurnLaterFailureAbortsSync(t *testing.T) {
	for _, route := range []string{"full", "changed"} {
		for _, failAt := range []int{1, 2} {
			t.Run(fmt.Sprintf("%s/turn_%d", route, failAt), func(t *testing.T) {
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
					if attempts == failAt {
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
				require.Equal(t, failAt, attempts)
			})
		}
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

func TestRemoteLinkPagesAllowLocalWrite(t *testing.T) {
	database := openTestDB(t)
	ctx := t.Context()
	for _, id := range []string{"a-parent", "z-child"} {
		require.NoError(t, database.UpsertSession(ctx, db.Session{ID: id, Agent: "claude", Project: "project", Machine: "remote"}))
	}
	require.NoError(t, database.InsertMessages(ctx, []db.Message{{
		SessionID: "a-parent", Ordinal: 0, Role: "assistant", Content: "spawn", HasToolUse: true,
		ToolCalls: []db.ToolCall{{ToolName: "Agent", Category: "Task", SubagentSessionID: "z-child"}},
	}}))
	engine := NewEngine(ctx, database, EngineConfig{Machine: "local"})
	t.Cleanup(engine.Close)
	firstReleased := make(chan struct{})
	localDone := make(chan error, 1)
	go func() {
		<-firstReleased
		localDone <- engine.RunExclusive(func() error {
			_, err := database.InsertInsight(ctx, db.Insight{Type: "daily_activity", DateFrom: "2025-01-15", DateTo: "2025-01-15", Agent: "claude", Content: "summary"})
			return err
		})
	}()
	pages := 0
	var localErr error
	turnCtx := WithWriteTurn(ctx, func(ctx context.Context) (func(), error) {
		release, err := engine.HoldExclusiveCtx(ctx)
		if err != nil {
			return nil, err
		}
		return func() {
			release()
			pages++
			if pages == 1 {
				close(firstReleased)
				select {
				case localErr = <-localDone:
				case <-time.After(10 * time.Second):
					localErr = errors.New("local write waited between pages")
				}
			}
		}, nil
	})
	stats := SyncStats{}
	err := (changedSessionLinks{"a-parent": {}, "z-child": {}}).linkRemotePages(turnCtx, engine, &stats, 1)
	require.NoError(t, err)
	require.NoError(t, localErr)
	require.Equal(t, 2, pages)
	child, err := database.GetSession(ctx, "z-child")
	require.NoError(t, err)
	require.NotNil(t, child)
	require.NotNil(t, child.ParentSessionID)
	require.Equal(t, "a-parent", *child.ParentSessionID)
}

func TestRemoteLinkPagesRetainsFailedRepairs(t *testing.T) {
	database := openTestDB(t)
	ctx := t.Context()
	for _, id := range []string{"a-parent", "z-child"} {
		require.NoError(t, database.UpsertSession(ctx, db.Session{ID: id, Agent: "claude", Project: "project", Machine: "remote"}))
	}
	require.NoError(t, database.InsertMessages(ctx, []db.Message{{
		SessionID: "a-parent", Ordinal: 0, Role: "assistant", Content: "spawn", HasToolUse: true,
		ToolCalls: []db.ToolCall{{ToolName: "Agent", Category: "Task", SubagentSessionID: "z-child"}},
	}}))
	raw, err := sql.Open("sqlite3", database.Path())
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, raw.Close()) })
	_, err = raw.ExecContext(ctx, `CREATE TRIGGER fail_remote_link BEFORE UPDATE OF parent_session_id ON sessions WHEN NEW.id = 'z-child' AND NEW.parent_session_id = 'a-parent' BEGIN SELECT RAISE(FAIL, 'injected link failure'); END`)
	require.NoError(t, err)
	engine := NewEngine(ctx, database, EngineConfig{Machine: "local"})
	t.Cleanup(engine.Close)
	turnCtx := WithWriteTurn(ctx, engine.HoldExclusiveCtx)
	stats := SyncStats{}
	err = (changedSessionLinks{"a-parent": {}, "z-child": {}}).linkRemotePages(turnCtx, engine, &stats, 1)
	require.ErrorContains(t, err, "injected link failure")
	require.True(t, engine.PendingSubagentLinks())
	var queued int
	require.NoError(t, database.Reader().QueryRowContext(ctx, `SELECT count(*) FROM subagent_parent_repair_queue`).Scan(&queued))
	require.Positive(t, queued)
	_, err = raw.ExecContext(ctx, `DROP TRIGGER fail_remote_link`)
	require.NoError(t, err)
	_, err = database.RepairQueuedSubagentParentsContext(ctx, nil)
	require.NoError(t, err)
	child, err := database.GetSession(ctx, "z-child")
	require.NoError(t, err)
	require.NotNil(t, child.ParentSessionID)
	require.Equal(t, "a-parent", *child.ParentSessionID)
}

func TestRemoteLinkPagesCancellationQueuesRemaining(t *testing.T) {
	for _, beforeFirst := range []bool{true, false} {
		t.Run(fmt.Sprintf("before_first_%t", beforeFirst), func(t *testing.T) {
			database := openTestDB(t)
			ctx := t.Context()
			for _, id := range []string{"a-unrelated", "y-child", "z-parent"} {
				require.NoError(t, database.UpsertSession(ctx, db.Session{ID: id, Agent: "claude", Project: "project", Machine: "remote"}))
			}
			require.NoError(t, database.InsertMessages(ctx, []db.Message{{
				SessionID: "z-parent", Ordinal: 0, Role: "assistant", Content: "spawn", HasToolUse: true,
				ToolCalls: []db.ToolCall{{ToolName: "Agent", Category: "Task", SubagentSessionID: "y-child"}},
			}}))
			engine := NewEngine(ctx, database, EngineConfig{Machine: "local"})
			t.Cleanup(engine.Close)
			pass, cancel := context.WithCancel(ctx)
			defer cancel()
			pages := 0
			turnCtx := WithWriteTurn(pass, func(ctx context.Context) (func(), error) {
				release, err := engine.HoldExclusiveCtx(ctx)
				if err != nil {
					return nil, err
				}
				return func() {
					release()
					pages++
					if !beforeFirst && pages == 1 {
						cancel()
					}
				}, nil
			})
			if beforeFirst {
				cancel()
			}
			stats := SyncStats{Aborted: beforeFirst}
			_ = (changedSessionLinks{"a-unrelated": {}, "y-child": {}, "z-parent": {}}).linkRemotePages(turnCtx, engine, &stats, 1)
			child, err := database.GetSession(ctx, "y-child")
			require.NoError(t, err)
			require.Nil(t, child.ParentSessionID)
			_, err = database.RepairQueuedSubagentParentsContext(ctx, nil)
			require.NoError(t, err)
			child, err = database.GetSession(ctx, "y-child")
			require.NoError(t, err)
			require.NotNil(t, child.ParentSessionID)
			require.Equal(t, "z-parent", *child.ParentSessionID)
		})
	}
}

func TestRemoteWriteQueuesRepairBeforeOwnerBlocksCleanup(t *testing.T) {
	ctx := t.Context()
	database := openTestDB(t)
	owner := NewEngine(ctx, database, EngineConfig{Machine: "local"})
	remote := NewEngine(ctx, database, EngineConfig{Machine: "remote", Ephemeral: true})
	t.Cleanup(owner.Close)
	t.Cleanup(remote.Close)
	require.NoError(t, database.UpsertSession(ctx, db.Session{ID: "parent", Agent: "zencoder", Project: "project", Machine: "remote"}))
	require.NoError(t, database.InsertMessages(ctx, []db.Message{{
		SessionID: "parent", Ordinal: 0, Role: "assistant", Content: "spawn", HasToolUse: true,
		ToolCalls: []db.ToolCall{{ToolName: "Agent", Category: "Task", SubagentSessionID: "child"}},
	}}))
	path := filepath.Join(t.TempDir(), "child.jsonl")
	results := make(chan syncJob, 1)
	results <- syncJob{agent: parser.AgentZencoder, path: path, machine: "remote", processResult: processResult{results: []parser.ParseResult{{
		Session: parser.ParsedSession{ID: "child", Project: "project", Machine: "remote", Agent: parser.AgentZencoder, File: parser.FileInfo{Path: path, Size: 1, Mtime: 1}},
	}}}}
	close(results)
	pass, cancel := context.WithCancel(ctx)
	defer cancel()
	written := false
	var releaseOwner func()
	t.Cleanup(func() {
		if releaseOwner != nil {
			releaseOwner()
		}
	})
	turnCtx := WithWriteTurn(pass, func(ctx context.Context) (func(), error) {
		release, err := owner.HoldExclusiveCtx(ctx)
		if err != nil {
			return nil, err
		}
		return func() {
			release()
			if written && releaseOwner == nil {
				releaseOwner, err = owner.HoldExclusiveCtx(t.Context())
				cancel()
			}
		}, nil
	})
	stats := remote.collectAndBatchWithOptions(turnCtx, results, 1, 1, nil, syncWriteDefault, collectAndBatchOptions{afterWrite: func() { written = true }})
	require.True(t, written)
	require.True(t, stats.Aborted)
	require.NotNil(t, releaseOwner)
	releaseOwner()
	releaseOwner = nil
	child, err := database.GetSession(ctx, "child")
	require.NoError(t, err)
	require.NotNil(t, child)
	require.Nil(t, child.ParentSessionID)
	_, err = database.RepairQueuedSubagentParentsContext(ctx, nil)
	require.NoError(t, err)
	child, err = database.GetSession(ctx, "child")
	require.NoError(t, err)
	require.NotNil(t, child.ParentSessionID)
	require.Equal(t, "parent", *child.ParentSessionID)
}

func TestRemoteQueuedRepairsYieldAndRetry(t *testing.T) {
	for _, failSecond := range []bool{false, true} {
		t.Run(fmt.Sprintf("fail_second_%t", failSecond), func(t *testing.T) {
			ctx := t.Context()
			database := openTestDB(t)
			owner := NewEngine(ctx, database, EngineConfig{Machine: "local"})
			remote := NewEngine(ctx, database, EngineConfig{Machine: "remote", Ephemeral: true})
			t.Cleanup(owner.Close)
			t.Cleanup(remote.Close)
			require.NoError(t, database.UpsertSession(ctx, db.Session{ID: "parent", Agent: "claude", Project: "project", Machine: "local"}))
			var ids []string
			var calls []db.ToolCall
			for i := range 251 {
				id := fmt.Sprintf("child-%03d", i)
				ids = append(ids, id)
				calls = append(calls, db.ToolCall{ToolName: "Agent", Category: "Task", SubagentSessionID: id})
				require.NoError(t, database.UpsertSession(ctx, db.Session{ID: id, Agent: "claude", Project: "project", Machine: "local"}))
			}
			require.NoError(t, database.InsertMessages(ctx, []db.Message{{SessionID: "parent", Ordinal: 0, Role: "assistant", Content: "spawn", HasToolUse: true, ToolCalls: calls}}))
			require.NoError(t, database.QueueSubagentParentRepairs(ctx, ids))
			var repairing bool
			var attempts int
			localDone := make(chan error, 1)
			turnCtx := WithWriteTurn(ctx, func(ctx context.Context) (func(), error) {
				if repairing {
					attempts++
					if failSecond && attempts == 1 {
						return nil, errors.New("maintenance interrupted repair")
					}
				}
				return owner.HoldExclusiveCtx(ctx)
			})
			turnCtx = context.WithValue(turnCtx, deferGlobalLinkContextKey{}, true)
			stats := remote.collectAndBatch(turnCtx, nil, 0, 0, func(p Progress) {
				if p.Detail == finalizingParentRepairDetail {
					repairing = true
				}
				if p.Detail == finalizingParentRepairDetail && p.SessionsDone == 250 {
					go func() {
						localDone <- owner.RunExclusive(func() error {
							_, err := database.InsertInsight(ctx, db.Insight{Type: "daily_activity", DateFrom: "2025-01-15", DateTo: "2025-01-15", Agent: "claude", Content: "summary"})
							return err
						})
					}()
					guard := time.NewTimer(10 * time.Second)
					defer guard.Stop()
					for owner.syncMu.waiting() == 0 {
						select {
						case <-guard.C:
							require.FailNow(t, "local write did not queue during repair")
						default:
							runtime.Gosched()
						}
					}
				}
			}, syncWriteBulk)
			select {
			case err := <-localDone:
				require.NoError(t, err)
			case <-time.After(10 * time.Second):
				require.FailNow(t, "local write did not run between repair pages")
			}
			var pending int
			require.NoError(t, database.Reader().QueryRow(ctx, "SELECT count(*) FROM subagent_parent_repair_queue").Scan(&pending))
			if failSecond {
				require.NotZero(t, stats.Failed)
				require.Equal(t, 1, pending)
				_, err := database.RepairQueuedSubagentParentsContext(ctx, nil)
				require.NoError(t, err)
			} else {
				require.Zero(t, stats.Failed)
				require.Zero(t, pending)
			}
			for _, id := range []string{ids[0], ids[250]} {
				child, err := database.GetSession(ctx, id)
				require.NoError(t, err)
				require.NotNil(t, child.ParentSessionID)
				require.Equal(t, "parent", *child.ParentSessionID)
			}
		})
	}
}
