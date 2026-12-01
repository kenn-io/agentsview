package main

import (
	"context"
	"errors"
	"net"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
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
)

type collectionTestPusher struct{ push func(context.Context) }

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
		{Host: "manual"}, {Host: "offline", Transport: config.RemoteTransportSSH, Interval: time.Hour}, {Host: "scheduled", Transport: config.RemoteTransportSSH, Interval: time.Hour},
	}}
	path := filepath.Join(t.TempDir(), "missing.jsonl")
	for _, host := range []string{"manual", "offline", "scheduled"} {
		require.NoError(t, database.UpsertSession(t.Context(), db.Session{ID: host + "~fixture", Project: "fixture", Agent: "claude", Machine: host, FilePath: &path, MessageCount: 1}))
	}
	old := runRemoteHostSync
	t.Cleanup(func() { runRemoteHostSync = old })
	runRemoteHostSync = func(_ context.Context, _ config.Config, _ *db.DB, host config.RemoteHost, _ bool) (remotesync.SyncStats, error) {
		if host.Host == "offline" {
			return remotesync.SyncStats{}, &net.DNSError{Err: "unreachable", Name: "offline"}
		}
		return remotesync.SyncStats{}, nil
	}
	engine := syncpkg.NewEngine(t.Context(), database, localSyncEngineConfig(cfg))
	defer engine.Close()
	rebuilt, err := pgWatchStartupSync(cfg, database, cfg.RemoteHosts[1:])(t.Context(), engine, true)
	require.NoError(t, err)
	assert.True(t, rebuilt)
	for _, host := range []string{"manual", "offline", "scheduled"} {
		preserved, err := database.GetSession(t.Context(), host+"~fixture")
		require.NoError(t, err)
		assert.NotNil(t, preserved)
	}
}

func TestWatchStartupIncrementalFailureDoesNotBlockOtherHosts(t *testing.T) {
	database := dbtest.OpenTestDB(t)
	cfg := config.Config{DataDir: t.TempDir(), DBPath: database.Path(), AgentDirs: map[parser.AgentType][]string{}}
	hosts := []config.RemoteHost{{Host: "bad", Transport: config.RemoteTransportSSH}, {Host: "healthy", Transport: config.RemoteTransportSSH}}
	old := runRemoteHostSync
	t.Cleanup(func() { runRemoteHostSync = old })
	runRemoteHostSync = func(ctx context.Context, _ config.Config, database *db.DB, host config.RemoteHost, _ bool) (remotesync.SyncStats, error) {
		if host.Host == "bad" {
			return remotesync.SyncStats{}, errors.New("fixture failure")
		}
		err := database.UpsertSession(ctx, db.Session{ID: "healthy~fixture", Project: "fixture", Agent: "claude", Machine: host.Host, MessageCount: 1})
		return remotesync.SyncStats{SessionsSynced: 1, ArchiveChanged: true}, err
	}
	engine := syncpkg.NewEngine(t.Context(), database, localSyncEngineConfig(cfg))
	defer engine.Close()
	_, err := pgWatchStartupSync(cfg, database, hosts)(t.Context(), engine, false)
	require.NoError(t, err)
	session, err := database.GetSession(t.Context(), "healthy~fixture")
	require.NoError(t, err)
	assert.NotNil(t, session)
}

func TestReplicaWatchJoinsRemoteWorkerOnShutdown(t *testing.T) {
	database := dbtest.OpenTestDB(t)
	cfg := config.Config{DataDir: t.TempDir(), DBPath: database.Path(), AgentDirs: map[parser.AgentType][]string{}, RemoteHosts: []config.RemoteHost{
		{Host: "scheduled", Transport: config.RemoteTransportSSH, Interval: 10 * time.Millisecond},
	}}
	old := runRemoteHostSync
	t.Cleanup(func() { runRemoteHostSync = old })
	started := make(chan struct{})
	release := make(chan struct{})
	var calls atomic.Int32
	runRemoteHostSync = func(ctx context.Context, _ config.Config, _ *db.DB, _ config.RemoteHost, _ bool) (remotesync.SyncStats, error) {
		if calls.Add(1) == 1 {
			return remotesync.SyncStats{}, nil
		}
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
	select {
	case <-started:
	case <-time.After(10 * time.Second):
		cancel()
		close(release)
		require.FailNow(t, "remote worker did not start")
	}
	cancel()
	select {
	case <-done:
		assert.Fail(t, "watch returned before its worker exited")
	case <-time.After(100 * time.Millisecond):
	}
	close(release)
	select {
	case err := <-done:
		require.NoError(t, err)
	case <-time.After(10 * time.Second):
		require.FailNow(t, "watch did not stop")
	}
}

func TestScheduledHostBudgetStartsAfterLockAdmission(t *testing.T) {
	database := dbtest.OpenTestDB(t)
	cfg := config.Config{DataDir: t.TempDir()}
	host := config.RemoteHost{Host: "fixture", FullSyncTimeout: 40 * time.Millisecond}
	engine := syncpkg.NewEngine(t.Context(), database, localSyncEngineConfig(cfg))
	defer engine.Close()
	locked := make(chan struct{})
	release := make(chan struct{})
	lockDone := make(chan struct{})
	go func() {
		defer close(lockDone)
		_, _ = httpRemoteCleanupRegistry.Run(func() (remotesync.SyncStats, error) {
			close(locked)
			<-release
			return remotesync.SyncStats{}, nil
		})
	}()
	<-locked
	called := make(chan error, 1)
	attempt := remoteHostSyncFunc(t.Context(), cfg, database, engine, host, boundedRemoteRun(func(ctx context.Context, _ config.Config, _ *db.DB, _ config.RemoteHost, _ bool) (remotesync.SyncStats, error) {
		called <- ctx.Err()
		return remotesync.SyncStats{}, ctx.Err()
	}))
	done := make(chan error, 1)
	go func() { _, err := attempt(); done <- err }()
	time.Sleep(100 * time.Millisecond)
	close(release)
	<-lockDone
	require.NoError(t, <-done)
	require.NoError(t, <-called)
}

func TestScheduledHostBudgetExcludesEngineWait(t *testing.T) {
	database := dbtest.OpenTestDB(t)
	cfg := config.Config{DataDir: t.TempDir()}
	host := config.RemoteHost{Host: "fixture", FullSyncTimeout: 40 * time.Millisecond}
	engine := syncpkg.NewEngine(t.Context(), database, localSyncEngineConfig(cfg))
	defer engine.Close()
	locked := make(chan struct{})
	release := make(chan struct{})
	lockDone := make(chan error, 1)
	go func() {
		lockDone <- engine.RunExclusiveCtx(t.Context(), func() error { close(locked); <-release; return nil })
	}()
	<-locked
	called := make(chan error, 1)
	attempt := remoteHostSyncFunc(t.Context(), cfg, database, engine, host, boundedRemoteRun(func(ctx context.Context, _ config.Config, _ *db.DB, _ config.RemoteHost, _ bool) (remotesync.SyncStats, error) {
		called <- ctx.Err()
		return remotesync.SyncStats{}, ctx.Err()
	}))
	done := make(chan error, 1)
	go func() { _, err := attempt(); done <- err }()
	time.Sleep(100 * time.Millisecond)
	close(release)
	require.NoError(t, <-lockDone)
	require.NoError(t, <-done)
	require.NoError(t, <-called)
}

func TestWatchStartupStalledFirstHostDoesNotBlockHealthyHost(t *testing.T) {
	database := dbtest.OpenTestDB(t)
	cfg := config.Config{DataDir: t.TempDir(), DBPath: database.Path(), AgentDirs: map[parser.AgentType][]string{}}
	hosts := []config.RemoteHost{{Host: "stalled", Transport: config.RemoteTransportSSH, FullSyncTimeout: 30 * time.Millisecond}, {Host: "healthy", Transport: config.RemoteTransportSSH}}
	old := runRemoteHostSync
	t.Cleanup(func() { runRemoteHostSync = old })
	runRemoteHostSync = func(ctx context.Context, _ config.Config, database *db.DB, host config.RemoteHost, _ bool) (remotesync.SyncStats, error) {
		if host.Host == "stalled" {
			<-ctx.Done()
			return remotesync.SyncStats{}, ctx.Err()
		}
		err := database.UpsertSession(ctx, db.Session{ID: "healthy~fixture", Project: "fixture", Agent: "claude", Machine: host.Host, MessageCount: 1})
		return remotesync.SyncStats{SessionsSynced: 1, ArchiveChanged: true}, err
	}
	engine := syncpkg.NewEngine(t.Context(), database, localSyncEngineConfig(cfg))
	defer engine.Close()
	_, err := pgWatchStartupSync(cfg, database, hosts)(t.Context(), engine, false)
	require.NoError(t, err)
	session, err := database.GetSession(t.Context(), "healthy~fixture")
	require.NoError(t, err)
	assert.NotNil(t, session)
}

func TestWatchStartupRetainedCleanupBlocksFollowingHost(t *testing.T) {
	database := dbtest.OpenTestDB(t)
	cfg := config.Config{DataDir: t.TempDir(), DBPath: database.Path(), AgentDirs: map[parser.AgentType][]string{}}
	hosts := []config.RemoteHost{{Host: "first"}, {Host: "second"}}
	owner := &syncTransportCleanupError{cause: errors.New("cleanup pending"), results: []error{errors.New("still pending"), errors.New("still pending"), nil}}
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
	startup := pgWatchStartupSync(cfg, database, hosts)
	_, err := startup(t.Context(), engine, false)
	require.Error(t, err)
	assert.Equal(t, []string{"first"}, calls)
	_, err = startup(t.Context(), engine, false)
	require.Error(t, err)
	assert.Equal(t, []string{"first"}, calls)
	_, err = startup(t.Context(), engine, false)
	require.NoError(t, err)
	assert.Equal(t, []string{"first", "first", "second"}, calls)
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
	_, err := pgWatchStartupSync(cfg, database, []config.RemoteHost{{Host: "scheduled"}})(t.Context(), engine, true)
	require.ErrorIs(t, err, syncpkg.ErrUnifiedRebuildAborted)
	assert.Zero(t, calls)
	row, err := database.GetSession(t.Context(), "existing")
	require.NoError(t, err)
	assert.NotNil(t, row)
}

func TestRemoteAttemptSelectsFullBudget(t *testing.T) {
	database := dbtest.OpenTestDB(t)
	cfg := config.Config{DataDir: t.TempDir()}
	host := config.RemoteHost{Host: "fixture", SyncTimeout: 50 * time.Millisecond, FullSyncTimeout: time.Hour}
	var remaining time.Duration
	reportIncremental := false
	run := boundedRemoteRun(func(ctx context.Context, _ config.Config, _ *db.DB, _ config.RemoteHost, _ bool) (remotesync.SyncStats, error) {
		deadline, ok := ctx.Deadline()
		require.True(t, ok)
		remaining = time.Until(deadline)
		if reportIncremental {
			reportRemoteImportScope(ctx)(false)
			select {
			case <-ctx.Done():
				remaining = 0
			case <-time.After(5 * time.Second):
			}
		}
		return remotesync.SyncStats{}, nil
	})
	_, err := run(t.Context(), cfg, database, host, false)
	require.NoError(t, err)
	assert.Greater(t, remaining, 59*time.Minute, "empty mirror gets the full budget")
	require.NoError(t, os.MkdirAll(remotesync.MirrorDir(cfg.DataDir, host.Host), 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(remotesync.MirrorDir(cfg.DataDir, host.Host), "fixture"), []byte("synthetic"), 0o600))
	require.NoError(t, database.SetRemoteImportDataVersion(t.Context(), host.Host, db.CurrentDataVersion()))
	_, err = run(t.Context(), cfg, database, host, false)
	require.NoError(t, err)
	assert.Greater(t, remaining, 59*time.Minute, "an unreported scope is held to the larger budget")
	reportIncremental = true
	_, err = run(t.Context(), cfg, database, host, false)
	var deadlineErr *remotesync.AttemptDeadlineError
	require.ErrorAs(t, err, &deadlineErr)
	assert.Zero(t, remaining, "an incremental scope expires at sync_timeout")
	reportIncremental = false
	require.NoError(t, database.SetRemoteImportDataVersion(t.Context(), host.Host, db.CurrentDataVersion()-1))
	_, err = run(t.Context(), cfg, database, host, false)
	require.NoError(t, err)
	assert.Greater(t, remaining, 59*time.Minute, "a version change gets the full budget")
	require.NoError(t, database.SetRemoteImportDataVersion(t.Context(), host.Host, db.CurrentDataVersion()))
	_, err = run(t.Context(), cfg, database, host, true)
	require.NoError(t, err)
	assert.Greater(t, remaining, 59*time.Minute, "explicit full gets the full budget")
}

func TestRemoteAttemptDeadlineSummaryIsTransportNeutral(t *testing.T) {
	database := dbtest.OpenTestDB(t)
	cfg := config.Config{DataDir: t.TempDir()}
	host := config.RemoteHost{Host: "fixture", Transport: config.RemoteTransportSSH, FullSyncTimeout: time.Millisecond}
	run := boundedRemoteRun(func(ctx context.Context, _ config.Config, _ *db.DB, _ config.RemoteHost, _ bool) (remotesync.SyncStats, error) {
		<-ctx.Done()
		return remotesync.SyncStats{}, ctx.Err()
	})
	_, err := run(t.Context(), cfg, database, host, false)
	require.ErrorIs(t, err, context.DeadlineExceeded)
	assert.False(t, remotesync.IsHostUnavailable(err))
	assert.Equal(t, "exceeded its time limit; raise sync_timeout or full_sync_timeout for this host", remotesync.FailureSummary(err))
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
	n, err := notifyPartialRemote(attempt, emitter)()
	require.ErrorContains(t, err, "partial import")
	assert.Equal(t, 1, n)
	select {
	case scope := <-emitter.scopes:
		assert.Equal(t, "sessions", scope)
	default:
		require.FailNow(t, "partial change did not notify")
	}
}

func TestRemoteAttemptFullScopeKeepsSmallerFullBudget(t *testing.T) {
	database := dbtest.OpenTestDB(t)
	cfg := config.Config{DataDir: t.TempDir()}
	host := config.RemoteHost{Host: "fixture", SyncTimeout: time.Hour, FullSyncTimeout: 50 * time.Millisecond}
	require.NoError(t, os.MkdirAll(remotesync.MirrorDir(cfg.DataDir, host.Host), 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(remotesync.MirrorDir(cfg.DataDir, host.Host), "fixture"), []byte("synthetic"), 0o600))
	require.NoError(t, database.SetRemoteImportDataVersion(t.Context(), host.Host, db.CurrentDataVersion()))
	run := boundedRemoteRun(func(ctx context.Context, _ config.Config, _ *db.DB, _ config.RemoteHost, _ bool) (remotesync.SyncStats, error) {
		deadline, ok := ctx.Deadline()
		require.True(t, ok)
		assert.Greater(t, time.Until(deadline), 59*time.Minute, "an unreported scope is held to the larger budget")
		reportRemoteImportScope(ctx)(true)
		select {
		case <-ctx.Done():
			return remotesync.SyncStats{}, ctx.Err()
		case <-time.After(5 * time.Second):
			return remotesync.SyncStats{}, nil
		}
	})
	_, err := run(t.Context(), cfg, database, host, false)
	var deadlineErr *remotesync.AttemptDeadlineError
	require.ErrorAs(t, err, &deadlineErr)
	assert.Equal(t, "exceeded its time limit; raise sync_timeout or full_sync_timeout for this host", remotesync.FailureSummary(err))
}
