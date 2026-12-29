package sync

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/annotationdb"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/sync/sessionwrite"
	"go.kenn.io/agentsview/internal/sync/sourcefile"
	"go.kenn.io/agentsview/internal/testjsonl"
)

func TestWriteTurnBoundsDetachedCleanupAfterCancellation(t *testing.T) {
	t.Parallel()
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
		require.ErrorIs(t, writeTurnFrom(ctx).hold(guard), context.Canceled)
		require.Error(t, writeTurnFrom(ctx).hold(guard))
		require.Equal(t, 1, attempts)
	})
}

func TestWriteTurnCanceledAcquisitionAllowsCleanup(t *testing.T) {
	t.Parallel()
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
	done := make(chan error, 1)
	go func() { done <- writeTurnFrom(ctx).hold(ctx) }()
	<-started
	cancel()
	require.ErrorIs(t, <-done, context.Canceled)
	release, err := HoldWriteTurn(context.WithoutCancel(ctx))
	require.NoError(t, err)
	release()
	require.Equal(t, 2, attempts)
}

func TestWriteTurnHoldDrop(t *testing.T) {
	t.Parallel()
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

func TestRemoteReplacementRepairsChildrenAfterQueueDrained(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	database := openTestDB(t)
	owner := NewEngine(ctx, database, EngineConfig{Machine: "local"})
	remote := NewEngine(ctx, database, EngineConfig{Machine: "remote", Ephemeral: true})
	t.Cleanup(owner.Close)
	t.Cleanup(remote.Close)
	for _, id := range []string{"parent", "other", "child"} {
		require.NoError(t, database.UpsertSession(ctx, db.Session{ID: id, Agent: "zencoder", Project: "project", Machine: "remote"}))
	}
	for _, id := range []string{"parent", "other"} {
		require.NoError(t, database.InsertMessages(ctx, []db.Message{{SessionID: id, Ordinal: 0, Role: "assistant", Content: "spawn", HasToolUse: true, ToolCalls: []db.ToolCall{{ToolName: "Agent", Category: "Task", SubagentSessionID: "child"}}}}))
	}
	require.NoError(t, database.QueueSubagentParentRepairs(ctx, []string{"child"}))
	_, err := database.RepairQueuedSubagentParentsContext(ctx, nil)
	require.NoError(t, err)
	child, err := database.GetSession(ctx, "child")
	require.NoError(t, err)
	require.NotNil(t, child.ParentSessionID)
	parent := *child.ParentSessionID
	path := filepath.Join(t.TempDir(), "parent.jsonl")
	results := make(chan FileResult, 2)
	job := FileResult{agent: parser.AgentZencoder, Path: path, machine: "remote"}
	result := sourcefile.Result{ForceReplace: true, Results: []parser.ParseResult{{
		Session:  parser.ParsedSession{ID: parent, Project: "project", Machine: "remote", Agent: parser.AgentZencoder, File: parser.FileInfo{Path: path, Size: 1, Mtime: 1}},
		Messages: []parser.ParsedMessage{{Role: parser.RoleAssistant, Content: "Finished without a subagent."}},
	}}}
	job.Result = result
	results <- job
	results <- FileResult{Skip: true}
	close(results)
	attempts := 0
	turnCtx := WithWriteTurn(ctx, func(ctx context.Context) (func(), error) {
		release, err := owner.HoldExclusiveCtx(ctx)
		if err == nil {
			attempts++
			if attempts == 2 {
				_, err = database.RepairQueuedSubagentParentsContext(ctx, nil)
				if err != nil {
					release()
					return nil, err
				}
			}
		}
		return release, err
	})
	turnCtx = context.WithValue(turnCtx, deferGlobalLinkContextKey{}, true)
	stats := remote.collectAndBatch(turnCtx, results, 2, 2, nil, sessionwrite.ModeDefault)
	require.True(t, stats.ProcessingComplete())
	child, err = database.GetSession(ctx, "child")
	require.NoError(t, err)
	require.NotNil(t, child.ParentSessionID)
	require.NotEqual(t, parent, *child.ParentSessionID)
}

func TestRemoteQueuedRepairLinksWrittenSession(t *testing.T) {
	for _, abort := range []bool{false, true} {
		t.Run(fmt.Sprintf("abort_%t", abort), func(t *testing.T) {
			ctx := t.Context()
			database := openTestDB(t)
			owner := NewEngine(ctx, database, EngineConfig{Machine: "local"})
			remote := NewEngine(ctx, database, EngineConfig{Machine: "remote", Ephemeral: true})
			t.Cleanup(owner.Close)
			t.Cleanup(remote.Close)
			require.NoError(t, database.UpsertSession(ctx, db.Session{ID: "parent", Agent: "zencoder", Project: "project", Machine: "remote"}))
			require.NoError(t, database.InsertMessages(ctx, []db.Message{{SessionID: "parent", Ordinal: 0, Role: "assistant", Content: "spawn", HasToolUse: true, ToolCalls: []db.ToolCall{{ToolName: "Agent", Category: "Task", SubagentSessionID: "child"}}}}))
			path := filepath.Join(t.TempDir(), "child.jsonl")
			results := make(chan FileResult, 1)
			job := FileResult{agent: parser.AgentZencoder, Path: path, machine: "remote"}
			result := sourcefile.Result{Results: []parser.ParseResult{{Session: parser.ParsedSession{ID: "child", Project: "project", Machine: "remote", Agent: parser.AgentZencoder, File: parser.FileInfo{Path: path, Size: 1, Mtime: 1}}}}}
			job.Result = result
			results <- job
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
					if abort && written && releaseOwner == nil {
						releaseOwner, err = owner.HoldExclusiveCtx(t.Context())
						cancel()
					}
				}, nil
			})
			writeTurnFrom(turnCtx).grace = 50 * time.Millisecond
			turnCtx = context.WithValue(turnCtx, deferGlobalLinkContextKey{}, true)
			stats := remote.collectAndBatchWithOptions(turnCtx, results, 1, 1, nil, sessionwrite.ModeDefault, collectAndBatchOptions{afterWrite: func() { written = true }})
			require.True(t, written)
			if abort {
				require.True(t, stats.Aborted)
				require.NotNil(t, releaseOwner)
				releaseOwner()
				releaseOwner = nil
				child, err := database.GetSession(ctx, "child")
				require.NoError(t, err)
				require.Nil(t, child.ParentSessionID)
				_, err = database.RepairQueuedSubagentParentsContext(ctx, nil)
				require.NoError(t, err)
			} else {
				require.True(t, stats.ProcessingComplete())
			}
			child, err := database.GetSession(ctx, "child")
			require.NoError(t, err)
			require.NotNil(t, child.ParentSessionID)
			require.Equal(t, "parent", *child.ParentSessionID)
		})
	}
}

func TestRemoteQueuedRepairsYieldAndRetry(t *testing.T) {
	pageSize := db.SubagentParentRepairPageSize
	t.Cleanup(func() { db.SubagentParentRepairPageSize = pageSize })
	db.SubagentParentRepairPageSize = 2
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
			for i := range 3 {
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
			var localWrote atomic.Bool
			localWroteBeforeLastPage := false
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
				if p.Detail == finalizingParentRepairDetail && p.SessionsDone == 3 {
					localWroteBeforeLastPage = localWrote.Load()
				}
				if p.Detail == finalizingParentRepairDetail && p.SessionsDone == 2 {
					go func() {
						localDone <- owner.RunExclusive(func() error {
							_, err := database.InsertInsight(ctx, annotationdb.Insight{Type: "daily_activity", DateFrom: "2025-01-15", DateTo: "2025-01-15", Agent: "claude", Content: "summary"})
							localWrote.Store(err == nil)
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
			}, sessionwrite.ModeBulk)
			select {
			case err := <-localDone:
				require.NoError(t, err)
			case <-time.After(10 * time.Second):
				require.FailNow(t, "local write did not finish")
			}
			if failSecond {
				require.NotZero(t, stats.Failed)
				return
			}
			require.Zero(t, stats.Failed)
			require.True(t, localWroteBeforeLastPage, "local write must run between repair pages")
			for _, id := range []string{ids[0], ids[2]} {
				child, err := database.GetSession(ctx, id)
				require.NoError(t, err)
				require.NotNil(t, child.ParentSessionID)
				require.Equal(t, "parent", *child.ParentSessionID)
			}
		})
	}
}
