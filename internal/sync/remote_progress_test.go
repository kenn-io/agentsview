package sync_test

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/dbtest"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/sync"
)

func TestRemoteResumeStoredIdentity(t *testing.T) {
	t.Parallel()
	for _, agent := range []parser.AgentType{parser.AgentCodebuff, parser.AgentCursorIDE} {
		t.Run(string(agent), func(t *testing.T) {
			t.Parallel()
			var root, id string
			switch agent {
			case parser.AgentCodebuff:
				root, _ = createCodebuffSingleSession(t)
				id = "freebuff:project-0:2026-07-15T10-00-00.000Z"
			case parser.AgentCursorIDE:
				root = t.TempDir()
				createCursorIDEStateDB(t, filepath.Join(root, "state.vscdb"), []cursorIDESyncComposer{{
					id: "chat", name: "Chat", createdAt: 1782026756842, updatedAt: 1782026791522,
					bubbles: []cursorIDESyncBubble{{
						id: "b1", bubbleType: 1, text: "hello", createdAt: "2026-06-21T07:27:29.606Z",
					}},
				}})
				id = "cursor-ide:chat"
			}
			database := dbtest.OpenTestDB(t)
			progress := make(sync.RemoteImportProgress)
			cfg := sync.EngineConfig{
				AgentDirs: map[parser.AgentType][]string{agent: {root}},
				Machine:   "remote", IDPrefix: "remote~", Ephemeral: true, RemoteProgress: progress,
			}
			plan := sync.ChangedPathPlan{FallbackProviders: []parser.AgentType{agent}}
			opts := sync.ChangedPathSyncOptions{ForceFullParse: sync.ChangedPathPruneScope{FallbackProviders: plan.FallbackProviders}}
			first := sync.NewEngine(t.Context(), database, cfg)
			sync.SetPendingBatchLimit(first, 1)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			interrupted, err := first.SyncChangedPathPlanWithOptionsContext(ctx, plan, opts, func(p sync.Progress) {
				if p.SessionsDone == 1 {
					cancel()
				}
			})
			first.Close()
			require.ErrorIs(t, err, context.Canceled)
			require.Equal(t, 1, interrupted.Stats.Synced)
			require.NotEmpty(t, database.GetSessionFilePath(t.Context(), "remote~"+id))

			retry := sync.NewEngine(t.Context(), database, cfg)
			t.Cleanup(retry.Close)
			result, err := retry.SyncChangedPathPlanWithOptionsContext(t.Context(), plan, opts, nil)
			require.NoError(t, err)
			require.Zero(t, result.FilesProcessed)

			require.NoError(t, database.SetSessionDataVersion(t.Context(), "remote~"+id, 0))
			result, err = retry.SyncChangedPathPlanWithOptionsContext(t.Context(), plan, opts, nil)
			require.NoError(t, err)
			require.Equal(t, 1, result.Stats.Synced)
		})
	}
}
