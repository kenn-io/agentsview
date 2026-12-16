package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log"
	"net"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/archivepush"
	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/dbtest"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/remotesync"
	"go.kenn.io/agentsview/internal/storage"
	syncpkg "go.kenn.io/agentsview/internal/sync"
	"go.kenn.io/agentsview/internal/testjsonl"
)

type collectionTestPusher struct{ push func(context.Context) }

func TestScheduledRemoteReportsSkippedFiles(t *testing.T) {
	var output bytes.Buffer
	previous := log.Writer()
	log.SetOutput(&output)
	t.Cleanup(func() { log.SetOutput(previous) })
	database := dbtest.OpenTestDB(t)
	engine := syncpkg.NewEngine(t.Context(), database, syncpkg.EngineConfig{Machine: "local"})
	t.Cleanup(engine.Close)
	failure := errors.New("incomplete import")
	for _, tc := range []struct {
		name    string
		stats   remotesync.SyncStats
		err     error
		changed bool
	}{
		{name: "partial success", stats: remotesync.SyncStats{SessionsSynced: 1, ArchiveChanged: true, Failed: 2}, changed: true},
		{name: "zero imports", stats: remotesync.SyncStats{Failed: 3}, err: failure},
	} {
		t.Run(tc.name, func(t *testing.T) {
			output.Reset()
			attempt := remoteHostSyncFunc(t.Context(), config.Config{}, database, engine, config.RemoteHost{Host: "fixture"},
				func(context.Context, config.Config, *db.DB, config.RemoteHost, bool) (remotesync.SyncStats, error) {
					return tc.stats, tc.err
				})
			changed, err := attempt()
			assert.Equal(t, tc.changed, changed)
			assert.ErrorIs(t, err, tc.err)
			assert.Contains(t, output.String(), fmt.Sprintf("scheduled remote sync fixture: %d files skipped", tc.stats.Failed))
		})
	}
}

func TestWatchStartupReportsSkippedFiles(t *testing.T) {
	var output bytes.Buffer
	previousLog := log.Writer()
	log.SetOutput(&output)
	previousSync := runRemoteHostSync
	t.Cleanup(func() { log.SetOutput(previousLog); runRemoteHostSync = previousSync })
	runRemoteHostSync = func(context.Context, config.Config, *db.DB, config.RemoteHost, bool) (remotesync.SyncStats, error) {
		return remotesync.SyncStats{SessionsSynced: 1, Failed: 2}, nil
	}
	database := dbtest.OpenTestDB(t)
	cfg := config.Config{DataDir: t.TempDir(), DBPath: database.Path(), AgentDirs: map[parser.AgentType][]string{}}
	engine := syncpkg.NewEngine(t.Context(), database, localSyncEngineConfig(cfg))
	t.Cleanup(engine.Close)
	_, err := pgWatchStartupSync(cfg, database, []config.RemoteHost{{Host: "fixture"}}, new(remoteFullPulls))(t.Context(), engine, false)
	require.NoError(t, err)
	assert.Contains(t, output.String(), "scheduled remote sync fixture: 2 files skipped")
}

func (collectionTestPusher) EnsureSchema(context.Context) error { return nil }
func (p collectionTestPusher) PushWithOptions(ctx context.Context, _ storage.PushOptions, _ func(storage.PushProgress)) (storage.PushResult, error) {
	p.push(ctx)
	return storage.PushResult{}, nil
}
func (collectionTestPusher) Close() error { return nil }

func TestReplicaWatchCollectsScheduledHostsBeforePush(t *testing.T) {
	database := dbtest.OpenTestDB(t)
	cfg := config.Config{DataDir: t.TempDir(), DBPath: database.Path(), AgentDirs: map[parser.AgentType][]string{}, RemoteHosts: []config.RemoteHost{
		{Host: "scheduled", Transport: config.RemoteTransportSSH, Interval: time.Hour},
		{Host: "manual"},
	}}
	old := runRemoteHostSync
	t.Cleanup(func() { runRemoteHostSync = old })
	calls := make(chan string, 2)
	runRemoteHostSync = func(ctx context.Context, _ config.Config, database *db.DB, host config.RemoteHost, _ bool) (remotesync.SyncStats, error) {
		calls <- host.Host
		err := database.UpsertSession(ctx, db.Session{ID: "scheduled~fixture", Project: "fixture", Agent: "claude", Machine: host.Host, MessageCount: 1})
		return remotesync.SyncStats{SessionsSynced: 1, ArchiveChanged: true}, err
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	pushed := make(chan bool, 1)
	backend := &localArchiveWriteBackend{appCfg: cfg, database: database, watchHooks: &archivePushWatchHooks{
		startWatcher: func(config.Config, *syncpkg.Engine, syncpkg.WatchCallback, syncpkg.WatcherOptions) (func(), func(), []string) {
			return func() {}, func() {}, nil
		},
		newReplicaPusher: func(*syncpkg.Engine) *replicaPusher {
			return &replicaPusher{session: archivepush.ReplicaSession{Connect: func(context.Context) (storage.Pusher, error) {
				return collectionTestPusher{push: func(ctx context.Context) {
					session, err := database.GetSession(ctx, "scheduled~fixture")
					pushed <- err == nil && session != nil
					cancel()
				}}, nil
			}}}
		},
	}}
	require.NoError(t, backend.ReplicaPushWatch(ctx, pgReplica{}, embedTarget(), ReplicaPushConfig{}, nil, nil, time.Millisecond, time.Hour))
	assert.True(t, <-pushed, "first push must see the collected session")
	assert.Equal(t, "scheduled", <-calls)
	assert.Empty(t, calls, "manual host must not be fetched")
}

func TestWatchStartupFullPreservesManualHost(t *testing.T) {
	database := dbtest.OpenTestDB(t)
	cfg := config.Config{DataDir: t.TempDir(), DBPath: database.Path(), AgentDirs: map[parser.AgentType][]string{}, RemoteHosts: []config.RemoteHost{
		{Host: "manual"}, {Host: "offline", Transport: config.RemoteTransportSSH, Interval: time.Hour},
	}}
	path := filepath.Join(t.TempDir(), "missing.jsonl")
	for _, host := range []string{"manual", "offline"} {
		require.NoError(t, database.UpsertSession(t.Context(), db.Session{ID: host + "~fixture", Project: "fixture", Agent: "claude", Machine: host, FilePath: &path, MessageCount: 1}))
	}
	old := runRemoteHostSync
	t.Cleanup(func() { runRemoteHostSync = old })
	runRemoteHostSync = func(_ context.Context, _ config.Config, _ *db.DB, host config.RemoteHost, _ bool) (remotesync.SyncStats, error) {
		return remotesync.SyncStats{}, &net.DNSError{Err: "unreachable", Name: host.Host}
	}
	engine := syncpkg.NewEngine(t.Context(), database, localSyncEngineConfig(cfg))
	defer engine.Close()
	rebuilt, err := pgWatchStartupSync(cfg, database, cfg.RemoteHosts[1:], new(remoteFullPulls))(t.Context(), engine, true)
	require.NoError(t, err)
	assert.True(t, rebuilt)
	for _, host := range []string{"manual", "offline"} {
		preserved, err := database.GetSession(t.Context(), host+"~fixture")
		require.NoError(t, err)
		assert.NotNil(t, preserved)
	}
}

func TestReplicaWatchJoinsRemoteWorkerOnShutdown(t *testing.T) {
	database := dbtest.OpenTestDB(t)
	cfg := config.Config{DataDir: t.TempDir(), DBPath: database.Path(), AgentDirs: map[parser.AgentType][]string{}, RemoteHosts: []config.RemoteHost{
		{Host: "scheduled", Transport: config.RemoteTransportSSH, Interval: time.Second},
	}}
	old := runRemoteHostSync
	t.Cleanup(func() { runRemoteHostSync = old })
	synctest.Test(t, func(t *testing.T) {
		started := make(chan struct{})
		release := make(chan struct{})
		var calls atomic.Int32
		runRemoteHostSync = func(ctx context.Context, _ config.Config, _ *db.DB, _ config.RemoteHost, _ bool) (remotesync.SyncStats, error) {
			if calls.Add(1) == 1 {
				return remotesync.SyncStats{}, nil
			}
			drop, err := syncpkg.HoldWriteTurn(ctx)
			if err != nil {
				return remotesync.SyncStats{}, err
			}
			drop()
			close(started)
			<-ctx.Done()
			<-release
			return remotesync.SyncStats{}, ctx.Err()
		}
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		backend := &localArchiveWriteBackend{appCfg: cfg, database: database, watchHooks: &archivePushWatchHooks{
			startWatcher: func(config.Config, *syncpkg.Engine, syncpkg.WatchCallback, syncpkg.WatcherOptions) (func(), func(), []string) {
				return func() {}, func() {}, nil
			},
			newReplicaPusher: func(*syncpkg.Engine) *replicaPusher {
				return &replicaPusher{session: archivepush.ReplicaSession{Connect: func(context.Context) (storage.Pusher, error) {
					return collectionTestPusher{push: func(context.Context) {}}, nil
				}}}
			},
		}}
		done := make(chan error, 1)
		go func() {
			done <- backend.ReplicaPushWatch(ctx, pgReplica{}, embedTarget(), ReplicaPushConfig{}, nil, nil, time.Millisecond, time.Hour)
		}()
		<-started
		cancel()
		synctest.Wait()
		select {
		case <-done:
			assert.Fail(t, "watch returned before its worker exited")
		default:
		}
		close(release)
		require.NoError(t, <-done)
	})
}

func TestWatchStartupStalledFirstHostDoesNotBlockHealthyHost(t *testing.T) {
	database := dbtest.OpenTestDB(t)
	cfg := config.Config{DataDir: t.TempDir(), DBPath: database.Path(), AgentDirs: map[parser.AgentType][]string{}}
	hosts := []config.RemoteHost{
		{Host: "stalled", Transport: config.RemoteTransportSSH},
		{Host: "healthy", Transport: config.RemoteTransportSSH},
	}
	old := runRemoteHostSync
	t.Cleanup(func() { runRemoteHostSync = old })
	engine := syncpkg.NewEngine(t.Context(), database, localSyncEngineConfig(cfg))
	defer engine.Close()
	synctest.Test(t, func(t *testing.T) {
		runRemoteHostSync = func(ctx context.Context, _ config.Config, database *db.DB, host config.RemoteHost, _ bool) (remotesync.SyncStats, error) {
			if host.Host == "stalled" {
				<-ctx.Done()
				return remotesync.SyncStats{}, ctx.Err()
			}
			err := database.UpsertSession(ctx, db.Session{ID: "healthy~fixture", Project: "fixture", Agent: "claude", Machine: host.Host, MessageCount: 1})
			return remotesync.SyncStats{SessionsSynced: 1, ArchiveChanged: true}, err
		}
		_, err := pgWatchStartupSync(cfg, database, hosts, new(remoteFullPulls))(t.Context(), engine, false)
		require.NoError(t, err)
	})
	session, err := database.GetSession(t.Context(), "healthy~fixture")
	require.NoError(t, err)
	assert.NotNil(t, session)
}

func TestWatchStartupRetainedCleanupBlocksFollowingHost(t *testing.T) {
	database := dbtest.OpenTestDB(t)
	cfg := config.Config{DataDir: t.TempDir(), DBPath: database.Path(), AgentDirs: map[parser.AgentType][]string{}}
	hosts := []config.RemoteHost{{Host: "first"}, {Host: "second"}}
	owner := &syncTransportCleanupError{cause: errors.New("cleanup pending"), results: []error{errors.New("still pending"), errors.New("still pending")}}
	old := runRemoteHostSync
	oldRegistry := httpRemoteCleanupRegistry
	httpRemoteCleanupRegistry = new(remotesync.CleanupRegistry)
	t.Cleanup(func() { runRemoteHostSync = old; httpRemoteCleanupRegistry = oldRegistry })
	var calls []string
	runRemoteHostSync = func(_ context.Context, _ config.Config, _ *db.DB, host config.RemoteHost, _ bool) (remotesync.SyncStats, error) {
		calls = append(calls, host.Host)
		if host.Host == "first" && len(calls) == 1 {
			return remotesync.SyncStats{}, owner
		}
		return remotesync.SyncStats{}, nil
	}
	engine := syncpkg.NewEngine(t.Context(), database, localSyncEngineConfig(cfg))
	defer engine.Close()
	startup := pgWatchStartupSync(cfg, database, hosts, new(remoteFullPulls))
	_, err := startup(t.Context(), engine, false)
	require.Error(t, err)
	assert.Equal(t, []string{"first"}, calls)
	_, err = startup(t.Context(), engine, false)
	require.Error(t, err)
	assert.Equal(t, []string{"first"}, calls, "a retry must wait for the registry to release cleanup")
}

func TestWatchStartupAbortedRebuildHoldsCollection(t *testing.T) {
	database := dbtest.OpenTestDB(t)
	missing := filepath.Join(t.TempDir(), "missing.jsonl")
	dbtest.SeedSession(t, database, "existing", "project", func(s *db.Session) { s.FilePath = &missing })
	cfg := config.Config{DataDir: t.TempDir(), DBPath: database.Path(), AgentDirs: map[parser.AgentType][]string{}}
	old := runRemoteHostSync
	t.Cleanup(func() { runRemoteHostSync = old })
	calls := 0
	runRemoteHostSync = func(context.Context, config.Config, *db.DB, config.RemoteHost, bool) (remotesync.SyncStats, error) {
		calls++
		return remotesync.SyncStats{}, nil
	}
	engine := syncpkg.NewEngine(t.Context(), database, localSyncEngineConfig(cfg))
	defer engine.Close()
	_, err := pgWatchStartupSync(cfg, database, []config.RemoteHost{{Host: "scheduled"}}, new(remoteFullPulls))(t.Context(), engine, true)
	require.ErrorIs(t, err, syncpkg.ErrUnifiedRebuildAborted)
	assert.Zero(t, calls)
	row, err := database.GetSession(t.Context(), "existing")
	require.NoError(t, err)
	assert.NotNil(t, row)
}

func TestRemotePartialChangeNotifiesOnError(t *testing.T) {
	database := dbtest.OpenTestDB(t)
	cfg := config.Config{DataDir: t.TempDir()}
	engine := syncpkg.NewEngine(t.Context(), database, localSyncEngineConfig(cfg))
	defer engine.Close()
	emitter := &scopedEmitter{scopes: make(chan string, 1)}
	attempt := remoteHostSyncFunc(t.Context(), cfg, database, engine, config.RemoteHost{Host: "fixture"}, func(context.Context, config.Config, *db.DB, config.RemoteHost, bool) (remotesync.SyncStats, error) {
		return remotesync.SyncStats{ArchiveChanged: true}, errors.New("partial import")
	})
	changed, err := notifyPartialRemote(attempt, emitter)()
	require.ErrorContains(t, err, "partial import")
	assert.True(t, changed)
	select {
	case scope := <-emitter.scopes:
		assert.Equal(t, "sessions", scope)
	default:
		require.FailNow(t, "partial change did not notify")
	}
}

func TestScheduledRemotePullHasAttemptTimeout(t *testing.T) {
	database := dbtest.OpenTestDB(t)
	cfg := config.Config{DataDir: t.TempDir()}
	engine := syncpkg.NewEngine(t.Context(), database, localSyncEngineConfig(cfg))
	defer engine.Close()
	synctest.Test(t, func(t *testing.T) {
		attempt := remoteHostSyncFunc(t.Context(), cfg, database, engine, config.RemoteHost{Host: "fixture"}, func(ctx context.Context, _ config.Config, _ *db.DB, _ config.RemoteHost, _ bool) (remotesync.SyncStats, error) {
			deadline, ok := ctx.Deadline()
			require.True(t, ok, "scheduled pulls must carry a timeout")
			assert.Equal(t, scheduledRemoteSyncTimeout, time.Until(deadline))
			<-ctx.Done()
			return remotesync.SyncStats{}, ctx.Err()
		})
		_, err := attempt()
		require.ErrorIs(t, err, context.DeadlineExceeded)
	})
}

func TestWatchStartupFullPullSurvivesRetryAndDeferredRebuild(t *testing.T) {
	t.Run("startup failure carried by scheduled pull", func(t *testing.T) {
		database := dbtest.OpenTestDB(t)
		cfg := config.Config{DataDir: t.TempDir(), DBPath: database.Path(), AgentDirs: map[parser.AgentType][]string{}}
		host := config.RemoteHost{Host: "fixture", Transport: config.RemoteTransportSSH, Interval: time.Hour}
		old := runRemoteHostSync
		t.Cleanup(func() { runRemoteHostSync = old })
		var calls []string
		runRemoteHostSync = func(_ context.Context, _ config.Config, _ *db.DB, _ config.RemoteHost, full bool) (remotesync.SyncStats, error) {
			calls = append(calls, fmt.Sprintf("full=%t", full))
			if len(calls) == 1 {
				return remotesync.SyncStats{}, errors.New("remote listing failed")
			}
			return remotesync.SyncStats{}, nil
		}
		engine := syncpkg.NewEngine(t.Context(), database, localSyncEngineConfig(cfg))
		defer engine.Close()
		fullPulls := new(remoteFullPulls)
		_, err := pgWatchStartupSync(cfg, database, []config.RemoteHost{host}, fullPulls)(t.Context(), engine, true)
		require.NoError(t, err)
		attempt := scheduledRemoteAttempt(t.Context(), cfg, database, engine, host, fullPulls)
		_, err = attempt()
		require.NoError(t, err)
		_, err = attempt()
		require.NoError(t, err)
		assert.Equal(t, []string{"full=true", "full=true", "full=false"}, calls)
	})

	t.Run("deferred rebuild keeps full pull request", func(t *testing.T) {
		const parent = "11111111-1111-4111-8111-111111111111"
		const child = "22222222-2222-4222-8222-222222222222"
		const ts = "2026-09-01T10:00:00Z"
		root := t.TempDir()
		require.NoError(t, os.WriteFile(filepath.Join(root, "rollout-2026-09-01T11-00-00-"+child+".jsonl"), []byte(testjsonl.JoinJSONL(
			testjsonl.CodexForkedSessionMetaJSON(child, parent, "/work/project", "user", ts),
			testjsonl.CodexTurnContextWithIDJSON("gpt-5", "parent-turn", ts),
			testjsonl.CodexMsgJSON("assistant", "parent answer", ts),
			testjsonl.CodexTurnContextWithIDJSON("gpt-5", "child-turn", ts),
			testjsonl.CodexMsgJSON("assistant", "child answer", ts),
		)), 0o600))
		database := dbtest.OpenTestDB(t)
		cfg := config.Config{DataDir: t.TempDir(), DBPath: database.Path(), AgentDirs: map[parser.AgentType][]string{}}
		host := config.RemoteHost{Host: "fixture", Transport: config.RemoteTransportSSH, Interval: time.Hour}
		old := runRemoteHostSync
		t.Cleanup(func() { runRemoteHostSync = old })
		var calls []string
		runRemoteHostSync = func(_ context.Context, _ config.Config, _ *db.DB, _ config.RemoteHost, full bool) (remotesync.SyncStats, error) {
			calls = append(calls, fmt.Sprintf("full=%t", full))
			return remotesync.SyncStats{}, nil
		}
		engine := syncpkg.NewEngine(t.Context(), database, syncpkg.EngineConfig{
			AgentDirs: map[parser.AgentType][]string{parser.AgentCodex: {root}}, Machine: "local", DisableFilesystemProjectDiscovery: true,
		})
		defer engine.Close()
		fullPulls := new(remoteFullPulls)
		_, err := pgWatchStartupSync(cfg, database, []config.RemoteHost{host}, fullPulls)(t.Context(), engine, true)
		require.ErrorContains(t, err, "processing incomplete")
		require.Empty(t, calls)
		attempt := scheduledRemoteAttempt(t.Context(), cfg, database, engine, host, fullPulls)
		_, err = attempt()
		require.NoError(t, err)
		_, err = attempt()
		require.NoError(t, err)
		assert.Equal(t, []string{"full=true", "full=false"}, calls)
	})
}
