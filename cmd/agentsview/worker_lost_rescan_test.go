package main

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/sync"
	"go.kenn.io/agentsview/internal/testjsonl"
)

type vanishingClaudeFactory struct {
	parser.ProviderFactory
	vanishing []string
}

func (f vanishingClaudeFactory) NewProvider(cfg parser.ProviderConfig) parser.Provider {
	p := f.ProviderFactory.NewProvider(cfg)
	return vanishingClaudeProvider{
		Provider:                  p,
		ParseSourceSizer:          p.(parser.ParseSourceSizer),
		ScopedStreamingDiscoverer: p.(parser.ScopedStreamingDiscoverer),
		MultiFileStatHasher:       p.(parser.MultiFileStatHasher),
		vanishing:                 f.vanishing,
	}
}

type vanishingClaudeProvider struct {
	parser.Provider
	parser.ParseSourceSizer
	parser.ScopedStreamingDiscoverer
	parser.MultiFileStatHasher
	vanishing []string
}

func (p vanishingClaudeProvider) DiscoverEach(ctx context.Context, yield func(parser.SourceRef) error) error {
	return p.Provider.(parser.StreamingDiscoverer).DiscoverEach(ctx, yield)
}

func (p vanishingClaudeProvider) Fingerprint(ctx context.Context, source parser.SourceRef) (parser.SourceFingerprint, error) {
	if slices.Contains(p.vanishing, source.DisplayPath) {
		if err := os.Remove(source.DisplayPath); err != nil {
			return parser.SourceFingerprint{}, err
		}
	}
	return p.Provider.Fingerprint(ctx, source)
}

// A worker process has no watcher. When its rescan loses a copy of a session
// too, the daemon has to queue the full sync for it.
func TestWorkerLostRescanQueuesFullSync(t *testing.T) {
	for _, mode := range []string{"audit", "sync", "resync-build"} {
		for _, accept := range []bool{true, false} {
			t.Run(mode+map[bool]string{true: "/accepted", false: "/refused"}[accept], func(t *testing.T) {
				root := t.TempDir()
				var copies []string
				for i, name := range []string{"project-a/session", "project-b/session", "project-c/session", "project-d/other"} {
					path := filepath.Join(root, name+".jsonl")
					require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
					require.NoError(t, os.WriteFile(path, []byte(testjsonl.NewSessionBuilder().
						AddClaudeUser("2026-01-01T00:00:00Z", "hello").
						AddClaudeAssistant("2026-01-01T00:00:01Z", "hi").
						String()), 0o644))
					modified := time.Unix(int64(400-100*i), 0)
					require.NoError(t, os.Chtimes(path, modified, modified))
					copies = append(copies, path)
				}
				cfg := testConfigWithClaudeFixture(t)
				cfg.AgentDirs = map[parser.AgentType][]string{parser.AgentClaude: {root}}
				database, lock := openTestWriteDB(t, cfg)
				var batches []sync.WatchBatch
				daemonCfg := workerEngineConfig(cfg)
				daemonCfg.OnRebuildDeferred = func(batch sync.WatchBatch) bool {
					batches = append(batches, batch)
					return accept
				}
				engine := sync.NewEngine(t.Context(), database, daemonCfg)
				t.Cleanup(engine.Close)
				if mode == "audit" {
					engine.RecordStartupReconciled(sync.SyncStats{}, nil)
				}
				restore := stubLaunchSyncWorker(t, func(ctx context.Context, cfg config.Config, request syncWorkerRequest, _ func(workerLine)) (workerResult, error) {
					require.Equal(t, mode, request.Mode)
					workerCfg := workerEngineConfig(cfg)
					workerCfg.WorkerRetryHandoff = mode != "resync-build"
					factory, ok := parser.ProviderFactoryByType(parser.AgentClaude)
					require.True(t, ok)
					workerCfg.ProviderFactories = []parser.ProviderFactory{vanishingClaudeFactory{factory, copies[:2]}}
					var result workerResult
					if mode == "resync-build" {
						origRO, err := db.OpenReadOnly(ctx, cfg.DBPath)
						require.NoError(t, err)
						defer origRO.Close()
						worker := sync.NewEngine(ctx, origRO, workerCfg)
						defer worker.Close()
						_, stats, buildErr := worker.ResyncBuild(sync.WithStartupReconciliation(ctx), nil)
						result = resyncBuildResultFromStats(ctx, stats, buildErr)
					} else {
						workerDB, workerLock, err := openWorkerWriteDB(ctx, cfg, false, nil)
						require.NoError(t, err)
						defer closeWriteDB(workerDB, workerLock)
						worker := sync.NewEngine(ctx, workerDB, workerCfg)
						defer worker.Close()
						if mode == "audit" {
							stats, _, auditErr := worker.ReconcileWatchRootsWithStats(ctx, []string{root}, false, nil)
							result = workerResultFromStats(ctx, stats)
							applyAuditError(&result, auditErr)
						} else {
							result = workerResultFromStats(ctx, worker.SyncAll(sync.WithStartupReconciliation(ctx), nil))
						}
					}
					require.Equal(t, "ok", result.Status, result.Error)
					wire, err := json.Marshal(result)
					require.NoError(t, err)
					var received workerResult
					require.NoError(t, json.Unmarshal(wire, &received))
					return received, nil
				})
				defer restore()

				switch mode {
				case "audit":
					err := runArchiveAudit(t.Context(), cfg, engine, database, lock, nil, nil)
					assert.Equal(t, accept, err == nil, "audit error: %v", err)
				case "sync":
					_, ran, err := runWorkerSyncPass(t.Context(), t.Context(), cfg, engine, database, lock, false, nil)
					require.NoError(t, err)
					require.True(t, ran)
					assert.Equal(t, accept, engine.StartupReconciled())
				default:
					result, err, _ := runWorkerResyncBuild(t.Context(), t.Context(), cfg, engine, database, nil, true, nil)
					require.NoError(t, err)
					require.NotNil(t, result.Stats)
					assert.True(t, result.Stats.ArchiveRebuilt)
					assert.Equal(t, !accept, result.Stats.Aborted)
				}
				require.FileExists(t, copies[2])
				require.NoFileExists(t, copies[1])
				assert.Equal(t, []sync.WatchBatch{{FullSync: true}}, batches)
			})
		}
	}
}
