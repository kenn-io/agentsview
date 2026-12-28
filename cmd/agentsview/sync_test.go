package main

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	stdsync "sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/archivedb"
	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/dbtest"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/remotesync"
	"go.kenn.io/agentsview/internal/server"
	"go.kenn.io/agentsview/internal/sshremote"
	agentsync "go.kenn.io/agentsview/internal/sync"
	"go.kenn.io/agentsview/internal/testjsonl"
	"go.kenn.io/kit/daemon"
)

type fakeCLIPreparedHTTPRebuild struct {
	options       agentsync.RebuildOptions
	closed        int
	released      bool
	closeReleased bool
	committed     int
}

type cliLifecycleError struct{ err error }

func (e *cliLifecycleError) Error() string { return "lifecycle: " + e.err.Error() }
func (e *cliLifecycleError) Unwrap() error { return e.err }

func (p *fakeCLIPreparedHTTPRebuild) BorrowRebuildOptions(ctx context.Context) (
	agentsync.RebuildOptions, func(), error,
) {
	return p.options, func() { p.released = true }, nil
}

func (p *fakeCLIPreparedHTTPRebuild) Close() error {
	p.closed++
	p.closeReleased = p.released
	return nil
}

func (p *fakeCLIPreparedHTTPRebuild) Commit() error {
	p.committed++
	return nil
}

func TestPreparedHTTPRebuildLeaseCLIForwardsCommitOnce(t *testing.T) {
	t.Parallel()
	prepared := &fakeCLIPreparedHTTPRebuild{}
	lease := &preparedHTTPRebuildLeaseCLI{prepared: prepared, release: func() {}}
	require.NoError(t, lease.Commit())
	require.NoError(t, lease.Commit())
	assert.Equal(t, 1, prepared.committed)
	assert.Zero(t, prepared.closed, "commit must not infer cleanup")
}

func TestStartupWorkerDoesNotAddBlankLineForNonTerminalProgress(t *testing.T) {
	cfg := config.Config{DataDir: t.TempDir()}
	restore := stubLaunchSyncWorker(t, func(
		_ context.Context, _ config.Config, _ syncWorkerRequest, onLine func(workerLine),
	) (workerResult, error) {
		onLine(workerLine{Progress: &agentsync.Progress{
			Phase:         agentsync.PhaseSyncing,
			Detail:        "Syncing sessions",
			SessionsDone:  1,
			SessionsTotal: 1,
		}})
		return workerResult{}, errors.New("worker failed")
	})
	defer restore()

	var err error
	out := captureStdout(t, func() {
		_, err = runStartupSyncViaWorker(
			t.Context(), cfg, newStartupStateWriter(cfg.DataDir, time.Now),
		)
	})

	require.Error(t, err)
	assert.Equal(t, "Running initial sync...\n", out)
}

func newDirectSyncFixture(t *testing.T) (config.Config, *archivedb.DB) {
	t.Helper()

	dataDir := t.TempDir()
	localRoot := filepath.Join(dataDir, "local-claude")
	require.NoError(t, os.MkdirAll(filepath.Join(localRoot, "project"), 0o755))
	require.NoError(t, os.WriteFile(
		filepath.Join(localRoot, "project", "session.jsonl"),
		[]byte(testjsonl.NewSessionBuilder().
			AddClaudeUser("2026-07-12T00:00:00Z", "local direct sync").
			String()),
		0o600,
	))
	cfg := config.Config{
		DataDir:        dataDir,
		DBPath:         filepath.Join(dataDir, "sessions.db"),
		InstallationID: "collector-host",
		AgentDirs: map[parser.AgentType][]string{
			parser.AgentClaude: {localRoot},
		},
	}
	database, err := archivedb.Wrap(db.Open(t.Context(), cfg.DBPath))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, database.Close()) })
	return cfg, database
}

func isolateCLISources(t *testing.T, root string) {
	t.Helper()
	setTestHome(t, root)
	for _, def := range parser.Registry {
		if def.EnvVar != "" {
			t.Setenv(def.EnvVar, filepath.Join(root, "empty", string(def.Type)))
		}
		if def.DefaultRootEnvVar != "" {
			t.Setenv(def.DefaultRootEnvVar, filepath.Join(root, "empty-root", string(def.Type)))
		}
	}
	for _, envVar := range config.MetaHarnessEnvVars() {
		t.Setenv(envVar, "")
	}
}

func isolateDirectCLISources(t *testing.T) {
	t.Helper()
	isolateCLISources(t, t.TempDir())
}

func TestDoSyncConfiguredFullUsesUnifiedHTTPContributor(t *testing.T) {
	cfg, database := newDirectSyncFixture(t)
	httpHost := config.RemoteHost{
		Host: "http-box", Transport: config.RemoteTransportHTTP,
		URL: "http://127.0.0.1:1", Token: "token",
	}
	var order []string
	prepared := &fakeCLIPreparedHTTPRebuild{options: agentsync.RebuildOptions{
		Contributors: []agentsync.RebuildContributor{{
			Name: "http-box",
			AfterSync: func(*agentsync.Engine, *archivedb.DB) error {
				order = append(order, "http contributor")
				return nil
			},
		}},
	}}
	originalPrepare := prepareHTTPRebuildCLI
	prepareHTTPRebuildCLI = func(
		_ context.Context, syncs []remotesync.RemoteSync,
	) (preparedHTTPRebuildCLI, error) {
		require.Len(t, syncs, 1)
		assert.Equal(t, remotesync.FullImportExplicit, syncs[0].FullReason)
		order = append(order, "prepare")
		return prepared, nil
	}
	t.Cleanup(func() { prepareHTTPRebuildCLI = originalPrepare })

	didResync, failures, err := runConfiguredLocalAndRemotes(
		t.Context(), cfg, database,
		[]config.RemoteHost{httpHost}, true, nil,
	)

	require.NoError(t, err)
	assert.True(t, didResync)
	assert.Empty(t, failures)
	assert.Equal(t, []string{"prepare", "http contributor"}, order)
	assert.Equal(t, 1, prepared.closed)
	assert.True(t, prepared.closeReleased,
		"contributor borrow must release before prepared sources close")
}

func TestDoSyncConfiguredFullPreservesArchivedRemoteSessions(t *testing.T) {
	cfg, database := newDirectSyncFixture(t)
	for _, roots := range cfg.AgentDirs {
		for _, root := range roots {
			require.NoError(t, os.RemoveAll(root))
		}
	}
	missingPath := filepath.Join(t.TempDir(), "missing-ssh-session.jsonl")
	require.NoError(t, database.UpsertSession(t.Context(), db.Session{
		ID: "preserved-ssh-session", Project: "archive", Machine: "ssh-box",
		Agent: "claude", FilePath: &missingPath, MessageCount: 1,
	}))
	httpRoot := t.TempDir()
	prepared := &fakeCLIPreparedHTTPRebuild{options: agentsync.RebuildOptions{
		Contributors: []agentsync.RebuildContributor{{
			Name: "http-box",
			Config: agentsync.EngineConfig{
				AgentDirs: map[parser.AgentType][]string{parser.AgentClaude: {httpRoot}},
				Machine:   "http-box", IDPrefix: "http-box~", Ephemeral: true,
			},
		}},
	}}
	originalPrepare := prepareHTTPRebuildCLI
	prepareHTTPRebuildCLI = func(
		context.Context, []remotesync.RemoteSync,
	) (preparedHTTPRebuildCLI, error) {
		return prepared, nil
	}
	t.Cleanup(func() { prepareHTTPRebuildCLI = originalPrepare })

	didResync, failures, err := runConfiguredLocalAndRemotes(
		t.Context(), cfg, database,
		[]config.RemoteHost{
			{Host: "http-box", Transport: config.RemoteTransportHTTP, Token: "token"},
		}, true, nil,
	)

	require.NoError(t, err)
	assert.True(t, didResync)
	assert.Empty(t, failures)
	preserved, err := database.GetSession(t.Context(), "preserved-ssh-session")
	require.NoError(t, err)
	assert.NotNil(t, preserved, "the rebuild must preserve previously imported remote sessions")
}

func TestDoSyncAbortedRemoteRebuildNamesSourceAndReason(t *testing.T) {
	cfg, database := newDirectSyncFixture(t)
	missingPath := filepath.Join(t.TempDir(), "deleted-remote-session.jsonl")
	require.NoError(t, database.UpsertSession(t.Context(), db.Session{
		ID: "http-box~archived", Project: "archive", Machine: "http-box",
		Agent: "claude", FilePath: &missingPath, MessageCount: 1,
	}))
	emptyRoot := t.TempDir()
	prepared := &fakeCLIPreparedHTTPRebuild{options: agentsync.RebuildOptions{
		Contributors: []agentsync.RebuildContributor{{
			Name: "http-box",
			Config: agentsync.EngineConfig{
				AgentDirs: map[parser.AgentType][]string{parser.AgentClaude: {emptyRoot}},
				Machine:   "http-box", IDPrefix: "http-box~", Ephemeral: true,
			},
		}},
	}}
	originalPrepare := prepareHTTPRebuildCLI
	prepareHTTPRebuildCLI = func(
		context.Context, []remotesync.RemoteSync,
	) (preparedHTTPRebuildCLI, error) {
		return prepared, nil
	}
	t.Cleanup(func() { prepareHTTPRebuildCLI = originalPrepare })

	_, _, err := runConfiguredLocalAndRemotes(
		t.Context(), cfg, database,
		[]config.RemoteHost{
			{Host: "http-box", Transport: config.RemoteTransportHTTP, Token: "token"},
		}, true, nil,
	)

	require.ErrorIs(t, err, agentsync.ErrUnifiedRebuildAborted)
	require.ErrorContains(t, err, `sync source "http-box" did not finish`)
	assert.ErrorContains(t, err, "found no session files")
}

func TestDoSyncAutomaticResyncUsesUnifiedHTTPContributor(t *testing.T) {
	cfg, database := newDirectSyncFixture(t)
	require.NoError(t, database.Close())
	raw, err := sql.Open("sqlite3", cfg.DBPath)
	require.NoError(t, err)
	_, err = raw.ExecContext(t.Context(), "PRAGMA user_version = 0")
	require.NoError(t, err)
	require.NoError(t, raw.Close())
	database, err = archivedb.Wrap(db.Open(t.Context(), cfg.DBPath))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, database.Close()) })
	require.True(t, database.NeedsResync())

	prepared := &fakeCLIPreparedHTTPRebuild{}
	prepareCalls := 0
	originalPrepare := prepareHTTPRebuildCLI
	prepareHTTPRebuildCLI = func(
		_ context.Context, syncs []remotesync.RemoteSync,
	) (preparedHTTPRebuildCLI, error) {
		require.Len(t, syncs, 1)
		assert.Equal(t, remotesync.FullImportDataRebuild, syncs[0].FullReason)
		prepareCalls++
		return prepared, nil
	}
	t.Cleanup(func() { prepareHTTPRebuildCLI = originalPrepare })

	didResync, failures, err := runConfiguredLocalAndRemotes(
		t.Context(), cfg, database,
		[]config.RemoteHost{{
			Host: "http-box", Transport: config.RemoteTransportHTTP,
			URL: "http://127.0.0.1:1", Token: "token",
		}}, false, nil,
	)

	require.NoError(t, err)
	assert.True(t, didResync)
	assert.Empty(t, failures)
	assert.Equal(t, 1, prepareCalls)
	assert.False(t, database.NeedsResync())
}

func TestDoSyncPreparationFailureMapsRemote(t *testing.T) {
	cfg, database := newDirectSyncFixture(t)
	require.NoError(t, database.UpsertSession(t.Context(), db.Session{
		ID: "preserved", Project: "archive", Machine: "local", Agent: "codex",
	}))
	prepCause := errors.New("manifest unavailable")
	prepared := &fakeCLIPreparedHTTPRebuild{}
	originalPrepare := prepareHTTPRebuildCLI
	prepareHTTPRebuildCLI = func(
		context.Context, []remotesync.RemoteSync,
	) (preparedHTTPRebuildCLI, error) {
		return prepared, &remotesync.HostError{
			Host: "http-box", Operation: "prepare", Err: prepCause,
		}
	}
	t.Cleanup(func() { prepareHTTPRebuildCLI = originalPrepare })

	didResync, failures, err := runConfiguredLocalAndRemotes(
		t.Context(), cfg, database, []config.RemoteHost{
			{
				Host: "http-box", Transport: config.RemoteTransportHTTP,
				URL: "http://127.0.0.1:1", Token: "token",
			},
		}, true, nil,
	)

	require.NoError(t, err)
	assert.True(t, didResync)
	require.Len(t, failures, 1)
	assert.Equal(t, "http-box", failures[0].Host.Host)
	require.ErrorIs(t, failures[0].Err, prepCause)
	assert.Equal(t, 1, prepared.closed,
		"partial preparation ownership must be closed on failure")
	preserved, getErr := database.GetSession(t.Context(), "preserved")
	require.NoError(t, getErr)
	assert.NotNil(t, preserved, "failed preparation must not swap")
}

func TestDoSyncContributorFailureMapsRemotePreservesCause(t *testing.T) {
	cfg, database := newDirectSyncFixture(t)
	require.NoError(t, database.UpsertSession(t.Context(), db.Session{
		ID: "preserved", Project: "archive", Machine: "local", Agent: "codex",
	}))
	cause := errors.New("cache snapshot failed")
	prepared := &fakeCLIPreparedHTTPRebuild{options: agentsync.RebuildOptions{
		Contributors: []agentsync.RebuildContributor{{
			Name:      "http-box",
			AfterSync: func(*agentsync.Engine, *archivedb.DB) error { return cause },
		}},
	}}
	originalPrepare := prepareHTTPRebuildCLI
	prepareHTTPRebuildCLI = func(
		context.Context, []remotesync.RemoteSync,
	) (preparedHTTPRebuildCLI, error) {
		return prepared, nil
	}
	t.Cleanup(func() { prepareHTTPRebuildCLI = originalPrepare })

	didResync, failures, err := runConfiguredLocalAndRemotes(
		t.Context(), cfg, database, []config.RemoteHost{
			{
				Host: "http-box", Transport: config.RemoteTransportHTTP,
				URL: "http://127.0.0.1:1", Token: "token",
			},
		}, true, nil,
	)

	require.NoError(t, err)
	assert.True(t, didResync)
	require.Len(t, failures, 1)
	assert.Equal(t, "http-box", failures[0].Host.Host)
	require.ErrorIs(t, failures[0].Err, cause)
	preserved, getErr := database.GetSession(t.Context(), "preserved")
	require.NoError(t, getErr)
	assert.NotNil(t, preserved, "failed contributor must not swap")
}

func TestDoSyncUnknownCoordinatorFailureRemainsLocalError(t *testing.T) {
	cfg, database := newDirectSyncFixture(t)
	cause := errors.New("temporary database unavailable")
	originalPrepare := prepareHTTPRebuildCLI
	prepareHTTPRebuildCLI = func(
		context.Context, []remotesync.RemoteSync,
	) (preparedHTTPRebuildCLI, error) {
		return nil, cause
	}
	t.Cleanup(func() { prepareHTTPRebuildCLI = originalPrepare })

	_, failures, err := runConfiguredLocalAndRemotes(
		t.Context(), cfg, database, []config.RemoteHost{{
			Host: "http-box", Transport: config.RemoteTransportHTTP,
			URL: "http://127.0.0.1:1", Token: "token",
		}}, true, nil,
	)

	assert.Empty(t, failures)
	assert.ErrorIs(t, err, cause)
}

func TestConfiguredHTTPCoordinatorFailureUsesPrimaryOperationOnly(t *testing.T) {
	hosts := []config.RemoteHost{
		{Host: "alpha", Transport: config.RemoteTransportHTTP},
		{Host: "cleanup", Transport: config.RemoteTransportHTTP},
	}
	localCause := errors.New("local database failed")
	prepCause := errors.New("alpha manifest failed")
	contributorCause := errors.New("alpha contributor failed")
	cleanupCause := errors.New("cleanup failed")
	cleanupHost := &remotesync.HostError{
		Host: "cleanup", Operation: "cleanup", Err: cleanupCause,
	}
	tests := []struct {
		name     string
		err      error
		wantHost string
		wantIs   error
		wantMap  bool
	}{
		{
			name: "pending cleanup wrapping prior host stays coordinator error",
			err: &remotesync.PendingCleanupError{Err: &remotesync.HostError{
				Host: "alpha", Operation: "prepare", Err: prepCause,
			}},
			wantIs: prepCause,
		},
		{
			name:    "secondary cleanup host cannot steal local failure",
			err:     errors.Join(localCause, cleanupHost),
			wantIs:  localCause,
			wantMap: false,
		},
		{
			name: "primary preparation host wins over cleanup host",
			err: &cliLifecycleError{err: errors.Join(
				&remotesync.HostError{
					Host: "alpha", Operation: "prepare", Err: prepCause,
				},
				cleanupHost,
			)},
			wantHost: "alpha",
			wantIs:   prepCause,
			wantMap:  true,
		},
		{
			name: "primary contributor wins over cleanup host",
			err: errors.Join(&agentsync.RebuildContributorError{
				Contributor: "alpha", Err: contributorCause,
			}, cleanupHost),
			wantHost: "alpha",
			wantIs:   contributorCause,
			wantMap:  true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			failure, ok := configuredHTTPCoordinatorFailure(hosts, tt.err)
			assert.Equal(t, tt.wantMap, ok)
			require.ErrorIs(t, tt.err, tt.wantIs)
			if tt.wantMap {
				assert.Equal(t, tt.wantHost, failure.Host.Host)
				assert.ErrorIs(t, failure.Err, tt.wantIs)
			}
		})
	}
}

func TestRunConfiguredLocalAndRemotesKeepsPendingCleanupBlocked(t *testing.T) {
	cfg, database := newDirectSyncFixture(t)
	pendingCause := errors.New("prior alpha cleanup")
	pending := &remotesync.PendingCleanupError{Err: &remotesync.HostError{
		Host: "http-box", Operation: "cleanup", Err: pendingCause,
	}}
	originalRun := runLocalSyncWithRebuildCLI
	runLocalSyncWithRebuildCLI = func(
		context.Context, config.Config, *archivedb.DB, bool, agentsync.ProgressFunc,
		func() (agentsync.RebuildOptions, agentsync.RebuildCleanup, error),
		func(bool, bool) error,
	) (bool, error) {
		return true, pending
	}
	t.Cleanup(func() { runLocalSyncWithRebuildCLI = originalRun })

	_, failures, err := runConfiguredLocalAndRemotes(
		t.Context(), cfg, database, []config.RemoteHost{{
			Host: "http-box", Transport: config.RemoteTransportHTTP,
			URL: "http://127.0.0.1:1", Token: "token",
		}}, true, nil,
	)

	assert.Empty(t, failures)
	var gotPending *remotesync.PendingCleanupError
	require.ErrorAs(t, err, &gotPending)
	assert.ErrorIs(t, err, pendingCause)
}

func TestRunLocalSyncWithRebuildReturnsAbortedSentinelWithoutSummary(t *testing.T) {
	dataDir := t.TempDir()
	cfg := config.Config{DataDir: dataDir, DBPath: filepath.Join(dataDir, "sessions.db")}
	database, err := archivedb.Wrap(db.Open(t.Context(), cfg.DBPath))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, database.Close()) })
	missingPath := filepath.Join(dataDir, "missing.jsonl")
	require.NoError(t, database.UpsertSession(t.Context(), db.Session{
		ID: "old-file-session", Agent: "claude", Machine: "local",
		Project: "preserved", FilePath: &missingPath, MessageCount: 1,
	}))
	workCalls := 0
	var runErr error
	out := captureStdout(t, func() {
		_, runErr = runLocalSyncWithRebuild(
			t.Context(), cfg, database, true, nil,
			func() (agentsync.RebuildOptions, agentsync.RebuildCleanup, error) {
				return agentsync.RebuildOptions{Contributors: []agentsync.RebuildContributor{{
					Name: "http-box",
				}}}, nil, nil
			},
			func(bool, bool) error {
				workCalls++
				return nil
			},
		)
	})

	require.ErrorIs(t, runErr, errUnifiedRebuildAborted)
	assert.Equal(t, 0, workCalls)
	assert.NotContains(t, out, "Sync complete")
	preserved, getErr := database.GetSession(t.Context(), "old-file-session")
	require.NoError(t, getErr)
	assert.NotNil(t, preserved)
}

func TestRunLocalSyncWithRebuildCancellationPreservesContextError(t *testing.T) {
	cfg, database := newDirectSyncFixture(t)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	var runErr error
	out := captureStdout(t, func() {
		_, runErr = runLocalSyncWithRebuild(
			ctx, cfg, database, true, nil,
			func() (agentsync.RebuildOptions, agentsync.RebuildCleanup, error) {
				return agentsync.RebuildOptions{Contributors: []agentsync.RebuildContributor{{
					Name: "http-box",
				}}}, nil, nil
			},
			func(bool, bool) error { return nil },
		)
	})

	require.ErrorIs(t, runErr, context.Canceled)
	require.NotErrorIs(t, runErr, errUnifiedRebuildAborted)
	assert.NotContains(t, out, "Sync complete")
}

func TestRunLocalSyncZeroContributorRetainsAbortFallback(t *testing.T) {
	dataDir := t.TempDir()
	cfg := config.Config{DataDir: dataDir, DBPath: filepath.Join(dataDir, "sessions.db")}
	database, err := archivedb.Wrap(db.Open(t.Context(), cfg.DBPath))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, database.Close()) })
	missingPath := filepath.Join(dataDir, "missing.jsonl")
	require.NoError(t, database.UpsertSession(t.Context(), db.Session{
		ID: "old-file-session", Agent: "claude", Machine: "local",
		Project: "preserved", FilePath: &missingPath, MessageCount: 1,
	}))

	didResync, err := runLocalSync(t.Context(), cfg, database, true)

	require.ErrorContains(t, err, "full rebuild refused")
	assert.True(t, didResync)
	preserved, getErr := database.GetSession(t.Context(), "old-file-session")
	require.NoError(t, getErr)
	assert.NotNil(t, preserved,
		"legacy zero-contributor fallback must keep the active archive")
}

func TestDoSyncConfiguredFullUnifiedHTTPUsesManifestDeltaAndOrderedProgress(
	t *testing.T,
) {
	cfg, database := newDirectSyncFixture(t)
	remoteRoot := filepath.Join(t.TempDir(), "remote-claude")
	require.NoError(t, os.MkdirAll(filepath.Join(remoteRoot, "project"), 0o755))
	require.NoError(t, os.WriteFile(
		filepath.Join(remoteRoot, "project", "remote.jsonl"),
		[]byte(testjsonl.NewSessionBuilder().
			AddClaudeUser("2026-07-12T01:00:00Z", "remote direct sync").
			String()),
		0o600,
	))
	targets := remotesync.TargetSet{Dirs: map[parser.AgentType][]string{
		parser.AgentClaude: {remoteRoot},
	}}
	var archiveRequests atomic.Int32
	remote := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		remotesync.SetProtocolHeader(w.Header())
		switch r.URL.Path {
		case "/api/v1/remote-sync/targets":
			w.Header().Set("Content-Type", "application/json")
			if err := json.MarshalWrite(w, targets); err != nil {
				http.Error(w, "encode targets", http.StatusInternalServerError)
			}
		case "/api/v1/remote-sync/manifest":
			var requested remotesync.TargetSet
			if err := json.UnmarshalRead(r.Body, &requested); err != nil {
				http.Error(w, "decode manifest request", http.StatusBadRequest)
				return
			}
			manifest, err := remotesync.BuildManifest(r.Context(), requested)
			if err != nil {
				http.Error(w, "build manifest", http.StatusInternalServerError)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			if err := json.MarshalWrite(w, manifest); err != nil {
				http.Error(w, "encode manifest", http.StatusInternalServerError)
			}
		case "/api/v1/remote-sync/archive":
			archiveRequests.Add(1)
			var requested remotesync.ArchiveRequest
			if err := json.UnmarshalRead(r.Body, &requested); err != nil {
				http.Error(w, "decode archive request", http.StatusBadRequest)
				return
			}
			w.Header().Set("Content-Type", "application/x-tar")
			var err error
			if requested.DeltaFiles != nil {
				err = remotesync.WriteArchiveFiles(r.Context(),
					w, targets, requested.DeltaFiles,
				)
			} else {
				err = remotesync.WriteArchive(r.Context(), w, requested.TargetSet)
			}
			if err != nil {
				http.Error(w, "write archive", http.StatusInternalServerError)
			}
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(remote.Close)
	host := config.RemoteHost{
		Host: "http-box", Transport: config.RemoteTransportHTTP,
		URL: remote.URL, Token: "remote-token",
	}
	now := time.Date(2026, 7, 12, 1, 0, 0, 0, time.UTC)
	printer := newRemoteProgressPrinter(&bytes.Buffer{}, func() time.Time {
		now = now.Add(time.Millisecond)
		return now
	})
	var output bytes.Buffer
	printer.w = &output

	didResync, failures, err := runConfiguredLocalAndRemotes(
		t.Context(), cfg, database, []config.RemoteHost{host},
		true, printer.Print,
	)
	printer.Finish()
	require.NoError(t, err)
	assert.True(t, didResync)
	assert.Empty(t, failures)
	assert.Equal(t, int32(1), archiveRequests.Load())
	page, err := database.ListSessions(t.Context(), db.SessionFilter{Limit: 10})
	require.NoError(t, err)
	assert.Len(t, page.Sessions, 2)

	progressOutput := output.String()
	labels := []string{
		"Downloading session archive from http-box",
		"Extracting session archive from http-box",
		"Processing sessions from http-box",
		"Rebuilding search index",
		"Swapping rebuilt database into place",
	}
	previous := -1
	for _, label := range labels {
		position := strings.Index(progressOutput, label)
		require.Greater(t, position, previous, "progress output: %s", progressOutput)
		previous = position
	}
	assert.Contains(t, progressOutput,
		"Swapping rebuilt database into place: 1ms elapsed")

	_, failures, err = runConfiguredLocalAndRemotes(
		t.Context(), cfg, database, []config.RemoteHost{host},
		true, nil,
	)
	require.NoError(t, err)
	assert.Empty(t, failures)
	assert.Equal(t, int32(1), archiveRequests.Load(),
		"unchanged full rebuild must not request a second archive")
}

func TestDoSyncIncrementalKeepsOrdinaryRemotePath(t *testing.T) {
	cfg, database := newDirectSyncFixture(t)
	host := config.RemoteHost{
		Host: "http-box", Transport: config.RemoteTransportHTTP,
		URL: "http://127.0.0.1:1", Token: "token",
	}
	prepareCalls := 0
	originalPrepare := prepareHTTPRebuildCLI
	prepareHTTPRebuildCLI = func(
		context.Context, []remotesync.RemoteSync,
	) (preparedHTTPRebuildCLI, error) {
		prepareCalls++
		return &fakeCLIPreparedHTTPRebuild{}, nil
	}
	t.Cleanup(func() { prepareHTTPRebuildCLI = originalPrepare })
	activeCalls := 0
	restore := stubRemoteHostSyncForTest(t, func(
		_ context.Context, got config.RemoteHost, full bool,
	) (remotesync.SyncStats, error) {
		activeCalls++
		assert.Equal(t, host, got)
		assert.False(t, full)
		return remotesync.SyncStats{}, nil
	})
	t.Cleanup(restore)

	didResync, failures, err := runConfiguredLocalAndRemotes(
		t.Context(), cfg, database, []config.RemoteHost{host}, false, nil,
	)

	require.NoError(t, err)
	assert.False(t, didResync)
	assert.Empty(t, failures)
	assert.Equal(t, 0, prepareCalls)
	assert.Equal(t, 1, activeCalls)
}

func TestDoSyncIncrementalReportsSkippedOfflineHTTPHost(t *testing.T) {
	cfg, database := newDirectSyncFixture(t)
	host := config.RemoteHost{
		Host: "offline", Transport: config.RemoteTransportHTTP,
		URL: "http://offline.invalid", Token: "token",
	}
	restore := stubRemoteHostSyncForTest(t, func(
		context.Context, config.RemoteHost, bool,
	) (remotesync.SyncStats, error) {
		return remotesync.SyncStats{}, syscall.ETIMEDOUT
	})
	t.Cleanup(restore)
	var output bytes.Buffer
	printer := newRemoteProgressPrinter(&output, time.Now)

	didResync, failures, err := runConfiguredLocalAndRemotes(
		t.Context(), cfg, database, []config.RemoteHost{host}, false,
		printer.Print,
	)
	printer.Finish()

	require.NoError(t, err)
	assert.False(t, didResync)
	assert.Empty(t, failures)
	assert.Contains(t, output.String(), "Skipped offline remote host offline")
}

func TestDoSyncPreparationFailureReturnsRemoteFailureOutcome(t *testing.T) {
	env := newSyncCLIEnv(t)
	t.Setenv("AGENTSVIEW_NO_DAEMON", "1")
	require.NoError(t, os.WriteFile(
		filepath.Join(env.DataDir, "config.toml"),
		[]byte(`[[remote_hosts]]
host = "http-box"
transport = "http"
url = "http://127.0.0.1:1"
token = "remote-token"
`),
		0o600,
	))
	originalPrepare := prepareHTTPRebuildCLI
	prepareHTTPRebuildCLI = func(
		context.Context, []remotesync.RemoteSync,
	) (preparedHTTPRebuildCLI, error) {
		return nil, &remotesync.HostError{
			Host: "http-box", Operation: "prepare", Err: errors.New("offline"),
		}
	}
	t.Cleanup(func() { prepareHTTPRebuildCLI = originalPrepare })

	hadRemoteFailures := doSync(t.Context(), SyncConfig{Full: true})

	assert.True(t, hadRemoteFailures)
}

func TestDoSyncContributorFailureReturnsRemoteFailureOutcome(t *testing.T) {
	env := newSyncCLIEnv(t)
	t.Setenv("AGENTSVIEW_NO_DAEMON", "1")
	isolateDirectCLISources(t)
	require.NoError(t, os.WriteFile(
		filepath.Join(env.DataDir, "config.toml"),
		[]byte(`[[remote_hosts]]
host = "http-box"
transport = "http"
url = "http://127.0.0.1:1"
token = "remote-token"
`),
		0o600,
	))
	cause := errors.New("persist remote cache")
	prepared := &fakeCLIPreparedHTTPRebuild{options: agentsync.RebuildOptions{
		Contributors: []agentsync.RebuildContributor{{
			Name:      "http-box",
			AfterSync: func(*agentsync.Engine, *archivedb.DB) error { return cause },
		}},
	}}
	originalPrepare := prepareHTTPRebuildCLI
	prepareHTTPRebuildCLI = func(
		context.Context, []remotesync.RemoteSync,
	) (preparedHTTPRebuildCLI, error) {
		return prepared, nil
	}
	t.Cleanup(func() { prepareHTTPRebuildCLI = originalPrepare })
	originalRegistry := httpRemoteCleanupRegistry
	httpRemoteCleanupRegistry = new(remotesync.CleanupRegistry)
	t.Cleanup(func() { httpRemoteCleanupRegistry = originalRegistry })

	hadRemoteFailures := doSync(t.Context(), SyncConfig{Full: true})

	assert.True(t, hadRemoteFailures)
	assert.Equal(t, 1, prepared.closed)
	assert.True(t, prepared.closeReleased)
}

func TestDoSyncAbortedUnifiedRebuildExitsNonZeroWithoutSuccessSummary(
	t *testing.T,
) {
	dataDir := t.TempDir()
	cmd := exec.CommandContext(t.Context(),
		os.Args[0],
		"-test.run=^TestDoSyncAbortedUnifiedRebuildHelperProcess$",
	)
	cmd.Env = append(os.Environ(),
		"AGENTSVIEW_ABORTED_UNIFIED_HELPER=1",
		"AGENTSVIEW_NO_DAEMON=1",
		"AGENTSVIEW_DATA_DIR="+dataDir,
	)

	out, err := cmd.CombinedOutput()
	var exitErr *exec.ExitError
	require.ErrorAs(t, err, &exitErr)
	assert.Equal(t, 1, exitErr.ExitCode())
	assert.Contains(t, string(out), "fatal: local sync: "+errUnifiedRebuildAborted.Error())
	assert.NotContains(t, string(out), "Sync complete")
}

func TestDoSyncAbortedUnifiedRebuildHelperProcess(t *testing.T) {
	if os.Getenv("AGENTSVIEW_ABORTED_UNIFIED_HELPER") != "1" {
		return
	}
	dataDir := os.Getenv("AGENTSVIEW_DATA_DIR")
	require.NotEmpty(t, dataDir)
	require.NoError(t, os.WriteFile(
		filepath.Join(dataDir, "config.toml"),
		[]byte(`[[remote_hosts]]
host = "http-box"
transport = "http"
url = "http://127.0.0.1:1"
token = "remote-token"
`),
		0o600,
	))
	runConfiguredLocalAndRemotesCLI = func(
		context.Context, config.Config, *archivedb.DB, []config.RemoteHost,
		bool, agentsync.ProgressFunc,
	) (bool, []remoteHostFailure, error) {
		return true, nil, errUnifiedRebuildAborted
	}
	doSync(t.Context(), SyncConfig{Full: true})
	os.Exit(0)
}

func TestDoSyncUnknownHostFailsBeforeDaemonStartup(t *testing.T) {
	if os.Getenv("AGENTSVIEW_UNKNOWN_HOST_HELPER") == "1" {
		newSyncCLIEnv(t)
		t.Setenv("AGENTSVIEW_NO_DAEMON", "")
		stubStartBackgroundServeForTransport(t, func(
			context.Context, *config.Config, time.Duration, bool,
		) (*DaemonRuntime, error) {
			return nil, errors.New("unexpected daemon startup")
		})
		doSync(t.Context(), SyncConfig{Host: "missing"})
		return
	}
	cmd := exec.CommandContext(t.Context(), os.Args[0],
		"-test.run=^TestDoSyncUnknownHostFailsBeforeDaemonStartup$")
	// The helper exits through fatal, which skips its t.TempDir cleanup.
	temp := t.TempDir()
	cmd.Env = append(os.Environ(), "AGENTSVIEW_UNKNOWN_HOST_HELPER=1",
		"TMPDIR="+temp, "TMP="+temp, "TEMP="+temp, "SystemTemp="+temp)
	out, err := cmd.CombinedOutput()
	var exitErr *exec.ExitError
	require.ErrorAs(t, err, &exitErr)
	assert.Equal(t, 1, exitErr.ExitCode())
	assert.Contains(t, string(out), `unknown remote host "missing"`)
	assert.Contains(t, string(out), "add an entry in [[remote_hosts]]")
}

func TestDoSyncSingleHostFullStaysOnActiveArchivePath(t *testing.T) {
	env := newSyncCLIEnv(t)
	require.NoError(t, os.WriteFile(filepath.Join(env.DataDir, "config.toml"), []byte(`[[remote_hosts]]
host = "other-box"
url = "https://other.example.test"
token = "other-token"
[[remote_hosts]]
host = "one-box"
url = "https://one.example.test"
token = "remote-token"
`), 0o600))
	t.Setenv("AGENTSVIEW_NO_DAEMON", "1")
	prepareCalls := 0
	originalPrepare := prepareHTTPRebuildCLI
	prepareHTTPRebuildCLI = func(
		context.Context, []remotesync.RemoteSync,
	) (preparedHTTPRebuildCLI, error) {
		prepareCalls++
		return nil, nil
	}
	t.Cleanup(func() { prepareHTTPRebuildCLI = originalPrepare })
	httpCalls := 0
	originalHTTP := runRemoteHostSync
	runRemoteHostSync = func(
		_ context.Context, _ config.Config, _ *archivedb.DB,
		rh config.RemoteHost, full bool, _ agentsync.ProgressFunc,
	) (remotesync.SyncStats, error) {
		httpCalls++
		assert.Equal(t, config.RemoteHost{Host: "one-box", URL: "https://one.example.test", Token: "remote-token"}, rh)
		assert.True(t, full)
		return remotesync.SyncStats{}, nil
	}
	t.Cleanup(func() { runRemoteHostSync = originalHTTP })

	hadRemoteFailures := doSync(t.Context(), SyncConfig{Host: "one-box", Full: true})

	assert.False(t, hadRemoteFailures)
	assert.Equal(t, 0, prepareCalls)
	assert.Equal(t, 1, httpCalls)
}

func TestDoSyncSingleHTTPHostFailureReportsErrorAndReleasesArchive(t *testing.T) {
	env := newSyncCLIEnv(t)
	t.Setenv("AGENTSVIEW_NO_DAEMON", "1")
	requests := 0
	remote := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests++
		assert.Equal(t, "Bearer remote-token", r.Header.Get("Authorization"))
		remotesync.SetProtocolHeader(w.Header())
		http.Error(w, "remote-token rejected", http.StatusUnauthorized)
	}))
	t.Cleanup(remote.Close)
	require.NoError(t, os.WriteFile(filepath.Join(env.DataDir, "config.toml"), []byte(fmt.Sprintf(`[[remote_hosts]]
host = "devbox"
url = %q
token = "remote-token"
`, remote.URL)), 0o600))

	var failed bool
	stderr := captureStderr(t, func() {
		failed = doSync(t.Context(), SyncConfig{Host: "devbox"})
	})

	assert.True(t, failed)
	assert.Equal(t, 1, requests)
	assert.Contains(t, stderr, "devbox: HTTP remote sync failed: remote daemon rejected the sync token (401 Unauthorized)")
	assert.NotContains(t, stderr, "remote-token")
	requireWriteOwnerLockReleased(t, env.DataDir, "failed direct sync must release the archive")
}

func TestRunRemoteHosts_AttemptsAllAndCollectsFailures(t *testing.T) {
	t.Parallel()
	hosts := []config.RemoteHost{
		{Host: "alpha"},
		{Host: "beta", URL: "https://beta.example.test", Token: "token"},
		{Host: "gamma"},
	}
	failBeta := errors.New("remote import failed")

	var attempted []config.RemoteHost
	failures, blocked := runRemoteHosts(hosts, true, nil, func(rh config.RemoteHost, full bool) error {
		attempted = append(attempted, rh)
		assert.True(t, full, "full flag should propagate to syncFn")
		if rh.Host == "beta" {
			return failBeta
		}
		return nil
	})
	require.NoError(t, blocked)

	// Every host attempted, in declared order, even after a failure.
	require.Equal(t, hosts, attempted)
	// Only beta failed; its full remote configuration is preserved.
	require.Len(t, failures, 1)
	assert.Equal(t, hosts[1], failures[0].Host)
	assert.Equal(t, failBeta, failures[0].Err)
}

func TestRunRemoteHosts_AllSucceedReturnsEmpty(t *testing.T) {
	t.Parallel()
	hosts := []config.RemoteHost{{Host: "alpha"}, {Host: "beta"}}
	failures, blocked := runRemoteHosts(hosts, false, nil, func(config.RemoteHost, bool) error {
		return nil
	})
	require.NoError(t, blocked)
	assert.Empty(t, failures)
}

func TestRunRemoteHostsSkipsOfflineConfiguredHTTPHost(t *testing.T) {
	t.Parallel()
	hosts := []config.RemoteHost{
		{Host: "offline", Transport: config.RemoteTransportHTTP},
		{Host: "broken", Transport: config.RemoteTransportHTTP},
		{Host: "reachable", Transport: config.RemoteTransportHTTP},
	}
	broken := errors.New("remote import failed")
	var attempted []string

	var progress []agentsync.Progress
	failures, blocked := runRemoteHosts(hosts, false, func(p agentsync.Progress) {
		progress = append(progress, p)
	}, func(
		rh config.RemoteHost, _ bool,
	) error {
		attempted = append(attempted, rh.Host)
		switch rh.Host {
		case "offline":
			return syscall.ETIMEDOUT
		case "broken":
			return broken
		default:
			return nil
		}
	})

	require.NoError(t, blocked)
	assert.Equal(t, []string{"offline", "broken", "reachable"}, attempted)
	require.Len(t, failures, 1)
	assert.Equal(t, "broken", failures[0].Host.Host)
	require.ErrorIs(t, failures[0].Err, broken)
	assert.Contains(t, progress, agentsync.Progress{
		Detail: "Skipped offline remote host offline",
	})
}

func TestRunRemoteSyncOnceDispatchesHTTP(t *testing.T) {
	original := runRemoteHostSync
	t.Cleanup(func() { runRemoteHostSync = original })
	runRemoteHostSync = func(_ context.Context, _ config.Config, _ *archivedb.DB, rh config.RemoteHost, full bool, progress agentsync.ProgressFunc) (remotesync.SyncStats, error) {
		assert.Equal(t, "http://devbox:8080", rh.URL)
		assert.True(t, full)
		progress(agentsync.Progress{Detail: "Skipped Goose on devbox: not supported by remote sync"})
		return remotesync.SyncStats{SessionsSynced: 2}, nil
	}
	out := captureStdout(t, func() {
		require.NoError(t, runRemoteSyncOnce(t.Context(), config.Config{}, nil, config.RemoteHost{
			Host: "devbox", Transport: config.RemoteTransportHTTP,
			URL: "http://devbox:8080", Token: "remote-token",
		}, true))
	})
	assert.Equal(t, "  Skipped Goose on devbox: not supported by remote sync\n", out)
}

func TestDoSyncSingleSSHHostReachesRemoteHostSync(t *testing.T) {
	env := newSyncCLIEnv(t)
	require.NoError(t, os.WriteFile(filepath.Join(env.DataDir, "config.toml"), []byte(`[[remote_hosts]]
host = "ssh-box"
transport = "ssh"
destination = "user@ssh-box.example.test"
`), 0o600))
	t.Setenv("AGENTSVIEW_NO_DAEMON", "1")
	var got []config.RemoteHost
	restore := stubRemoteHostSyncForTest(t, func(
		_ context.Context, rh config.RemoteHost, _ bool,
	) (remotesync.SyncStats, error) {
		got = append(got, rh)
		return remotesync.SyncStats{}, nil
	})
	defer restore()

	hadRemoteFailures := doSync(t.Context(), SyncConfig{Host: "ssh-box"})

	assert.False(t, hadRemoteFailures)
	assert.Equal(t, []config.RemoteHost{{
		Host:        "ssh-box",
		Transport:   config.RemoteTransportSSH,
		Destination: "user@ssh-box.example.test",
	}}, got)
}

func TestRunRemoteSyncTransportRejectsUnknownTransportBeforeSync(t *testing.T) {
	t.Parallel()
	_, err := runRemoteSyncTransport(
		t.Context(), config.Config{DataDir: t.TempDir()}, nil,
		config.RemoteHost{Host: "devbox", Transport: "sftp"}, false, nil,
	)

	require.EqualError(t, err, `invalid remote transport "sftp"; use http or ssh`)
}

func TestPrepareConfiguredRemoteHostsBuildsSSHSourceWithoutToken(t *testing.T) {
	var prepared []remotesync.RemoteSync
	originalPrepare := prepareHTTPRebuildCLI
	prepareHTTPRebuildCLI = func(
		_ context.Context, syncs []remotesync.RemoteSync,
	) (preparedHTTPRebuildCLI, error) {
		prepared = syncs
		return nil, nil
	}
	t.Cleanup(func() { prepareHTTPRebuildCLI = originalPrepare })

	_, err := prepareConfiguredRemoteHosts(
		t.Context(), config.Config{DataDir: t.TempDir()}, nil,
		[]config.RemoteHost{{Host: "ssh-box", Transport: config.RemoteTransportSSH}},
		remotesync.FullImportExplicit, nil,
	)

	require.NoError(t, err)
	require.Len(t, prepared, 1)
	assert.Equal(t, "ssh-box", prepared[0].Host)
	assert.IsType(t, &sshremote.Source{}, prepared[0].Source)
}

func TestRunRemoteHostSyncHTTPRequiresExplicitHTTPToken(t *testing.T) {
	called := false
	ts := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		called = true
	}))
	t.Cleanup(ts.Close)

	_, err := runRemoteHostSync(
		t.Context(),
		config.Config{AuthToken: "collector-token"},
		nil,
		config.RemoteHost{
			Host:      "devbox",
			Transport: config.RemoteTransportHTTP,
			URL:       ts.URL,
		},
		false, nil,
	)

	require.Error(t, err)
	assert.Contains(t, err.Error(), "token is required")
	assert.False(t, called, "collector auth_token must not be sent to remote")
}

func stubRemoteHostSyncForTest(
	t *testing.T,
	fn func(context.Context, config.RemoteHost, bool) (remotesync.SyncStats, error),
) func() {
	t.Helper()
	orig := runRemoteHostSync
	runRemoteHostSync = func(
		ctx context.Context,
		_ config.Config,
		_ *archivedb.DB,
		rh config.RemoteHost,
		full bool, _ agentsync.ProgressFunc,
	) (remotesync.SyncStats, error) {
		return fn(ctx, rh, full)
	}
	return func() { runRemoteHostSync = orig }
}

func TestRunRemoteSyncTransportRetainsFailedHTTPCleanupUntilReleased(t *testing.T) {
	originalRegistry := httpRemoteCleanupRegistry
	httpRemoteCleanupRegistry = new(remotesync.CleanupRegistry)
	t.Cleanup(func() { httpRemoteCleanupRegistry = originalRegistry })

	owner := &syncTransportCleanupError{
		cause: errors.New("http sync failed"),
		results: []error{
			errors.New("cleanup still failed"),
			nil,
		},
	}
	runs := 0
	restore := stubRemoteHostSyncForTest(t, func(
		context.Context, config.RemoteHost, bool,
	) (remotesync.SyncStats, error) {
		runs++
		if runs == 1 {
			return remotesync.SyncStats{}, owner
		}
		return remotesync.SyncStats{SessionsSynced: 1}, nil
	})
	t.Cleanup(restore)
	rh := config.RemoteHost{Host: "alpha", Transport: config.RemoteTransportHTTP}

	_, err := runRemoteSyncTransport(
		t.Context(), config.Config{}, nil, rh, false, nil,
	)
	require.Same(t, owner, err)
	assert.Equal(t, 1, owner.retries,
		"cleanup must be retried before the transport returns the error")
	assert.Equal(t, 1, runs)

	stats, err := runRemoteSyncTransport(
		t.Context(), config.Config{}, nil, rh, false, nil,
	)
	require.NoError(t, err)
	assert.Equal(t, 1, stats.SessionsSynced)
	assert.Equal(t, 2, owner.retries)
	assert.Equal(t, 2, runs,
		"later HTTP work starts after retained cleanup releases")
}

func TestRunRemoteHostsStopsOnPendingHTTPCleanupWithoutMisattribution(t *testing.T) {
	originalRegistry := httpRemoteCleanupRegistry
	httpRemoteCleanupRegistry = new(remotesync.CleanupRegistry)
	t.Cleanup(func() { httpRemoteCleanupRegistry = originalRegistry })

	owner := &syncTransportCleanupError{
		cause: errors.New("alpha HTTP sync failed"),
		results: []error{
			errors.New("cleanup failed after alpha"),
			errors.New("cleanup still blocks beta"),
			errors.New("cleanup still blocks later call"),
			nil,
		},
	}
	var callbacks []string
	restore := stubRemoteHostSyncForTest(t, func(
		_ context.Context, rh config.RemoteHost, _ bool,
	) (remotesync.SyncStats, error) {
		callbacks = append(callbacks, rh.Host)
		if rh.Host == "alpha" {
			return remotesync.SyncStats{}, owner
		}
		return remotesync.SyncStats{SessionsSynced: 1}, nil
	})
	t.Cleanup(restore)
	run := func(rh config.RemoteHost, full bool) error {
		_, err := runRemoteSyncTransport(
			t.Context(), config.Config{}, nil, rh, full, nil,
		)
		return err
	}
	httpHost := func(host string) config.RemoteHost {
		return config.RemoteHost{Host: host, Transport: config.RemoteTransportHTTP}
	}

	failures, blocked := runRemoteHosts([]config.RemoteHost{
		httpHost("alpha"), httpHost("beta"), httpHost("gamma"),
	}, false, nil, run)
	require.Len(t, failures, 1)
	assert.Equal(t, "alpha", failures[0].Host.Host)
	assert.Same(t, owner, failures[0].Err)
	var pending *remotesync.PendingCleanupError
	require.ErrorAs(t, blocked, &pending)
	require.ErrorIs(t, blocked, owner)
	assert.Equal(t, []string{"alpha"}, callbacks,
		"beta's callback is blocked and iteration stops before gamma")
	assert.Equal(t, 2, owner.retries)

	failures, blocked = runRemoteHosts(
		[]config.RemoteHost{httpHost("delta")}, false, nil, run,
	)
	assert.Empty(t, failures)
	require.ErrorAs(t, blocked, &pending)
	assert.Equal(t, []string{"alpha"}, callbacks)
	assert.Equal(t, 3, owner.retries)

	failures, blocked = runRemoteHosts(
		[]config.RemoteHost{httpHost("epsilon")}, false, nil, run,
	)
	assert.Empty(t, failures)
	require.NoError(t, blocked)
	assert.Equal(t, []string{"alpha", "epsilon"}, callbacks)
	assert.Equal(t, 4, owner.retries)
}

type syncTransportCleanupError struct {
	cause   error
	results []error
	retries int
}

func (e *syncTransportCleanupError) Error() string { return e.cause.Error() }

func (e *syncTransportCleanupError) Unwrap() error { return e.cause }

func (e *syncTransportCleanupError) RetryCleanup() error {
	result := e.results[e.retries]
	e.retries++
	return result
}

func TestSyncLocalAndRemotes_ResyncForcesRemoteFull(t *testing.T) {
	tests := []struct {
		name      string
		cfgFull   bool
		didResync bool
		wantFull  bool
	}{
		{"no full, no resync", false, false, false},
		{"automatic resync forces remote full", false, true, true},
		{"cli --full", true, false, true},
		{"both", true, true, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			hosts := []config.RemoteHost{{Host: "alpha"}, {Host: "beta"}}
			localCalled := false
			var gotFull []bool
			failures, blocked := syncLocalAndRemotes(hosts, tt.cfgFull,
				func() bool { localCalled = true; return tt.didResync },
				func(_ config.RemoteHost, full bool) error {
					gotFull = append(gotFull, full)
					return nil
				})

			require.True(t, localCalled, "local sync must run")
			require.NoError(t, blocked)
			assert.Empty(t, failures)
			require.Len(t, gotFull, len(hosts))
			for _, full := range gotFull {
				assert.Equal(t, tt.wantFull, full)
			}
		})
	}
}

func TestUseDaemonForSync(t *testing.T) {
	tests := []struct {
		name     string
		readOnly bool
		want     bool
	}{
		{"skips read-only daemon", true, false},
		{"uses writable daemon", false, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			use := useDaemonForSync(transport{
				Mode:     transportHTTP,
				URL:      "http://127.0.0.1:8080",
				ReadOnly: tt.readOnly,
			})
			assert.Equal(t, tt.want, use)
		})
	}
}

func TestParseDaemonSyncSSEAllowsLargeDoneEvent(t *testing.T) {
	t.Parallel()
	largeWarning := strings.Repeat("x", 70*1024)
	want := agentsync.SyncStats{
		TotalSessions: 12,
		Synced:        3,
		Warnings:      []string{largeWarning},
	}

	got, err := consumeDaemonSyncEvents(daemonEventStream(doneSSE(t, want, true)))
	require.NoError(t, err)
	assert.Equal(t, want.TotalSessions, got.TotalSessions)
	assert.Equal(t, want.Synced, got.Synced)
	require.Len(t, got.Warnings, 1)
	assert.Equal(t, largeWarning, got.Warnings[0])
}

func TestParseDaemonSyncSSEFlushesUnterminatedDoneEvent(t *testing.T) {
	t.Parallel()
	want := agentsync.SyncStats{
		TotalSessions: 12,
		Synced:        3,
	}

	got, err := consumeDaemonSyncEvents(daemonEventStream(doneSSE(t, want, false)))
	require.NoError(t, err)
	assert.Equal(t, want.TotalSessions, got.TotalSessions)
	assert.Equal(t, want.Synced, got.Synced)
}

func TestParseDaemonSyncSSEReportsErrorEventPayload(t *testing.T) {
	_, err := consumeDaemonSyncEvents(daemonEventStream(strings.NewReader(
		"event: error\n" +
			"data: remote sync failed\n" +
			"data: permission denied\n\n",
	)))

	require.Error(t, err)
	assert.Contains(t, err.Error(), "daemon sync error")
	assert.Contains(t, err.Error(), "remote sync failed\npermission denied")
}

func TestParseDaemonSyncSSEReportsProgressEvents(t *testing.T) {
	t.Parallel()
	want := agentsync.SyncStats{
		TotalSessions: 12,
		Synced:        3,
	}
	var progress []agentsync.Progress

	got, err := consumeDaemonSyncEvents(daemonEventStream(strings.NewReader(
		"event: progress\n"+
			"data: {\"phase\":\"rebuilding_search\",\"detail\":\"Rebuilding search index\",\"resync\":true}\n\n"+
			sseString(t, doneSSE(t, want, true)),
	)), func(p agentsync.Progress) {
		progress = append(progress, p)
	})

	require.NoError(t, err)
	assert.Equal(t, want.Synced, got.Synced)
	require.Len(t, progress, 1)
	assert.Equal(t, agentsync.PhaseRebuildingSearch, progress[0].Phase)
	assert.Equal(t, "Rebuilding search index", progress[0].Detail)
	assert.True(t, progress[0].Resync)
}

func TestWriteSyncProgressClearsShorterOverwritesInTerminalStyle(t *testing.T) {
	t.Parallel()
	var out bytes.Buffer
	writeSyncProgress(&out, true, agentsync.Progress{
		Detail: "Rebuilding search index",
		Hint:   "Rebuilding the search index may take a while on large archives.",
	})
	writeSyncProgress(&out, true, agentsync.Progress{
		Detail: "Swapping rebuilt database into place",
	})

	outString := out.String()

	require.GreaterOrEqual(t, strings.Count(outString, "\x1b[K"), 2,
		"each carriage-return progress line must clear stale text")
	assert.Contains(t, outString, "\r  Swapping rebuilt database into place\x1b[K")
}

func TestPrintSyncProgressStaysCleanOnNonTerminalStdout(t *testing.T) {
	out := captureStdout(t, func() {
		printProgress := newSyncProgressPrinter(os.Stdout)
		for _, progress := range []agentsync.Progress{
			{Phase: agentsync.PhaseDiscovering, Detail: "Discovering sessions"},
			{Phase: agentsync.PhaseSyncing, Detail: "Syncing sessions", SessionsTotal: 3},
			{Phase: agentsync.PhaseSyncing, Detail: "Syncing sessions", SessionsTotal: 3, SessionsDone: 1},
			{Phase: agentsync.PhaseSyncing, Detail: "Syncing sessions", SessionsTotal: 3, SessionsDone: 2},
			{Phase: agentsync.PhaseSyncing, Detail: "Syncing sessions", SessionsTotal: 3, SessionsDone: 3},
			{Phase: agentsync.PhaseSyncing, Detail: "Syncing sessions", SessionsTotal: 3, SessionsDone: 3, MessagesIndexed: 6},
		} {
			printProgress(progress)
		}
		printSyncSummary(agentsync.SyncStats{Synced: 3}, time.Now())
	})

	assert.NotContains(t, out, "\r")
	assert.NotContains(t, out, "\x1b[K")
	assert.True(t, strings.HasPrefix(out, "Sync complete: 3 sessions synced"),
		"a redirected summary must not start with a blank line")
}

func TestResyncProgressPrinterStaysLineOrientedOnNonTerminalFile(t *testing.T) {
	file, err := os.CreateTemp(t.TempDir(), "resync-progress-*.txt")
	require.NoError(t, err)
	defer file.Close()

	now := time.Date(2026, 6, 24, 12, 0, 0, 0, time.UTC)
	printer := newResyncProgressPrinter(file, func() time.Time { return now })
	printer.Print(agentsync.Progress{
		Phase: agentsync.PhasePreparingResync, Detail: "Preparing full resync", Resync: true,
	})
	printer.Print(agentsync.Progress{
		Phase: agentsync.PhaseSyncing, Detail: "Syncing sessions", SessionsTotal: 3,
		SessionsDone: 1, Resync: true,
	})
	printer.Print(agentsync.Progress{
		Phase: agentsync.PhaseSyncing, Detail: "Syncing sessions", SessionsTotal: 3,
		SessionsDone: 3, Resync: true,
	})
	printer.Print(agentsync.Progress{Phase: agentsync.PhaseDone, SessionsTotal: 3, Resync: true})
	printer.Finish()
	printer.Finish()
	printer.Print(agentsync.Progress{Detail: "after finish"})
	require.NoError(t, file.Close())

	content, err := os.ReadFile(file.Name())
	require.NoError(t, err)
	out := string(content)
	assert.NotContains(t, out, "\r")
	assert.NotContains(t, out, "\x1b[K")
	assert.Contains(t, out, "Preparing full resync...")
	assert.Contains(t, out, "Syncing sessions...")
	assert.Contains(t, out, "Syncing sessions completed in")
	assert.NotContains(t, out, "after finish")
}

func TestRemoteProgressPrinterStaysLineOrientedOnNonTerminalFile(t *testing.T) {
	file, err := os.CreateTemp(t.TempDir(), "remote-progress-*.txt")
	require.NoError(t, err)
	defer file.Close()

	now := time.Date(2026, 6, 24, 12, 0, 0, 0, time.UTC)
	printer := newRemoteProgressPrinter(file, func() time.Time { return now })
	printer.Print(agentsync.Progress{
		Detail: "Downloading session archive", BytesDone: 1, BytesTotal: 2,
	})
	printer.Print(agentsync.Progress{
		Detail: "Downloading session archive", BytesDone: 2, BytesTotal: 2,
	})
	printer.Print(agentsync.Progress{
		Phase: agentsync.PhaseSyncing, Detail: "Processing sessions", SessionsTotal: 2,
		SessionsDone: 1,
	})
	printer.Print(agentsync.Progress{
		Phase: agentsync.PhaseSyncing, Detail: "Processing sessions", SessionsTotal: 2,
		SessionsDone: 2,
	})
	printer.Print(agentsync.Progress{Detail: "Synced 2 sessions"})
	printer.Print(agentsync.Progress{Detail: "Skipped offline host"})
	printer.Finish()
	printer.Finish()
	require.NoError(t, file.Close())

	content, err := os.ReadFile(file.Name())
	require.NoError(t, err)
	out := string(content)
	assert.NotContains(t, out, "\r")
	assert.NotContains(t, out, "\x1b[K")
	assert.Contains(t, out, "Downloading session archive...")
	assert.Contains(t, out, "Processing sessions...")
	assert.Contains(t, out, "Synced 2 sessions")
	assert.Contains(t, out, "Skipped offline host")
	assert.Contains(t, out, "Processing sessions:")
	assert.Contains(t, out, " elapsed\n")
}

func TestIsTerminalWriterClassifiesDestinations(t *testing.T) {
	assert.False(t, isTerminalWriter(&bytes.Buffer{}))

	reader, writer, err := os.Pipe()
	require.NoError(t, err)
	assert.False(t, isTerminalWriter(reader))
	assert.False(t, isTerminalWriter(writer))
	require.NoError(t, reader.Close())
	require.NoError(t, writer.Close())

	file, err := os.CreateTemp(t.TempDir(), "terminal-classification-*.txt")
	require.NoError(t, err)
	assert.False(t, isTerminalWriter(file))
	require.NoError(t, file.Close())
	assert.False(t, isTerminalWriter(file))

	null, err := os.OpenFile(os.DevNull, os.O_WRONLY, 0)
	require.NoError(t, err)
	assert.False(t, isTerminalWriter(null))
	require.NoError(t, null.Close())
}

func TestUsageResyncProgressStaysCleanOnNonTerminalStderr(t *testing.T) {
	stdout := captureStdout(t, func() {
		stderr := captureStderr(t, func() {
			printer := newResyncProgressPrinter(os.Stderr, time.Now)
			printer.Print(agentsync.Progress{
				Phase: agentsync.PhasePreparingResync, Detail: "Preparing full resync",
			})
			printer.Print(agentsync.Progress{
				Phase: agentsync.PhaseSyncing, Detail: "Syncing sessions", SessionsTotal: 1,
				SessionsDone: 1,
			})
			printer.Print(agentsync.Progress{Phase: agentsync.PhaseDone, SessionsTotal: 1})
			printer.Finish()
			printSyncSummaryStderr(agentsync.SyncStats{Synced: 1}, time.Now())
		})
		assert.NotContains(t, stderr, "\r")
		assert.NotContains(t, stderr, "\x1b[K")
		assert.NotContains(t, stderr, "\n\n",
			"a redirected summary must follow the completed phase without a blank line")
		assert.Contains(t, stderr, "Sync complete: 1 sessions synced")
	})

	assert.Empty(t, stdout)
}

func TestNonTerminalProgressOutputIsBounded(t *testing.T) {
	t.Parallel()
	var out bytes.Buffer
	now := time.Date(2026, 6, 24, 12, 0, 0, 0, time.UTC)
	printer := newRemoteProgressPrinter(&out, func() time.Time { return now })
	for i := range 100 {
		printer.Print(agentsync.Progress{
			Phase: agentsync.PhaseSyncing, Detail: "Processing sessions", SessionsTotal: 10,
			SessionsDone: i % 10,
		})
	}
	printer.Finish()
	printer.Finish()
	printer.Print(agentsync.Progress{Detail: "after finish"})

	assert.NotContains(t, out.String(), "\r")
	assert.NotContains(t, out.String(), "\x1b[K")
	assert.Equal(t, 1, strings.Count(out.String(), "Processing sessions..."))
	assert.Equal(t, 1, strings.Count(out.String(), "Processing sessions: 0s elapsed"))
	assert.NotContains(t, out.String(), "after finish")
}

func TestResyncProgressPrinterShowsRepairCounts(t *testing.T) {
	for _, terminal := range []bool{false, true} {
		t.Run(fmt.Sprintf("terminal=%t", terminal), func(t *testing.T) {
			var out bytes.Buffer
			now := time.Date(2026, 6, 24, 12, 0, 0, 0, time.UTC)
			printer := newResyncProgressPrinter(&out, func() time.Time { return now })
			printer.terminal = terminal
			p := agentsync.Progress{
				Phase: agentsync.PhaseFinalizing, Resync: true,
				Detail: "Finalizing sync: repairing subagent relationships",
			}
			printer.Print(p)
			p.SessionsTotal = 1000
			printer.Print(p)
			p.SessionsDone = 250
			printer.Print(p)
			now = now.Add(5 * time.Second)
			p.SessionsDone = 500
			printer.Print(p)
			assert.Equal(t, "Finalizing sync: repairing subagent relationships: 500/1000 sessions checked (50%)", startupProgressDetail(p))
			p.SessionsDone = 1000
			printer.Print(p)
			printer.Finish()
			assert.Contains(t, out.String(), "0/1000 sessions checked (0%)")
			assert.Contains(t, out.String(), "500/1000 sessions checked (50%)")
			assert.Contains(t, out.String(), "1000/1000 sessions checked (100%)")
			assert.NotContains(t, out.String(), "messages")
			assert.Equal(t, 1, strings.Count(out.String(), "completed in"))
			if !terminal {
				assert.NotContains(t, out.String(), "250/1000")
				assert.NotContains(t, out.String(), "\r")
			}
		})
	}
}

func TestResyncProgressPrinterWritesPhaseTimingsOnNewLines(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 6, 24, 12, 0, 0, 0, time.UTC)
	clock := func() time.Time { return now }
	var out bytes.Buffer
	printer := newResyncProgressPrinter(&out, clock)
	printer.terminal = true

	printer.Print(agentsync.Progress{
		Phase:  agentsync.PhasePreparingResync,
		Detail: "Preparing full resync",
		Resync: true,
	})
	now = now.Add(150 * time.Millisecond)
	printer.Print(agentsync.Progress{
		Phase:           agentsync.PhaseSyncing,
		Detail:          "Syncing sessions into rebuilt database",
		SessionsTotal:   10,
		SessionsDone:    4,
		MessagesIndexed: 40,
		Resync:          true,
	})
	now = now.Add(2 * time.Second)
	printer.Print(agentsync.Progress{
		Phase:           agentsync.PhaseSyncing,
		Detail:          "Syncing sessions into rebuilt database",
		SessionsTotal:   10,
		SessionsDone:    10,
		MessagesIndexed: 100,
		Resync:          true,
	})
	now = now.Add(350 * time.Millisecond)
	printer.Print(agentsync.Progress{
		Phase:  agentsync.PhaseFinalizing,
		Detail: "Finalizing sync: committing session writes",
		Resync: true,
	})
	now = now.Add(500 * time.Millisecond)
	printer.Print(agentsync.Progress{
		Phase:  agentsync.PhaseRebuildingSearch,
		Detail: "Rebuilding search index",
		Hint:   "Rebuilding the search index may take a while on large archives.",
		Resync: true,
	})
	now = now.Add(3 * time.Second)
	printer.Print(agentsync.Progress{
		Phase:  agentsync.PhaseSwappingDatabase,
		Detail: "Swapping rebuilt database into place",
		Resync: true,
	})

	got := out.String()
	assert.Contains(t, got, "  Preparing full resync...\n")
	assert.Contains(t, got, "  Preparing full resync completed in 150ms\n")
	assert.Contains(t, got, "\r  Syncing sessions into rebuilt database: 10/10 sessions (100%) · 100 messages\x1b[K")
	assert.Contains(t, got, "\n  Syncing sessions into rebuilt database completed in 2.35s\n")
	assert.Contains(t, got,
		"  Finalizing sync: committing session writes...\n")
	assert.Contains(t, got,
		"  Finalizing sync: committing session writes completed in 500ms\n")
	assert.NotContains(t, got,
		"\r  Finalizing sync: committing session writes")
	assert.Contains(t, got, "  Rebuilding search index - Rebuilding the search index may take a while on large archives...\n")
	assert.Contains(t, got, "  Rebuilding search index completed in 3s\n")
	assert.NotContains(t, got, "\r  Rebuilding search index",
		"non-session resync phases must not be overwritten in place")
}

func TestResyncProgressPrinterRendersDoneProgressBeforeCompletion(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 6, 24, 12, 0, 0, 0, time.UTC)
	clock := func() time.Time { return now }
	var out bytes.Buffer
	printer := newResyncProgressPrinter(&out, clock)
	printer.terminal = true

	printer.Print(agentsync.Progress{
		Phase:           agentsync.PhaseSyncing,
		Detail:          "Syncing sessions into rebuilt database",
		SessionsTotal:   1,
		SessionsDone:    1,
		MessagesIndexed: 0,
		Resync:          true,
	})
	now = now.Add(time.Second)
	printer.Print(agentsync.Progress{
		Phase:           agentsync.PhaseDone,
		SessionsTotal:   1,
		SessionsDone:    1,
		MessagesIndexed: 42,
		Resync:          true,
	})

	got := out.String()
	assert.Contains(t, got,
		"\r  Syncing sessions into rebuilt database: 1/1 sessions (100%) · 42 messages\x1b[K")
	assert.Contains(t, got,
		"\n  Syncing sessions into rebuilt database completed in 1s\n")
}

func TestRemoteProgressPrinterWritesTimedStepLines(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 6, 24, 12, 0, 0, 0, time.UTC)
	clock := func() time.Time { return now }
	var out bytes.Buffer
	printer := newRemoteProgressPrinter(&out, clock)
	printer.terminal = true

	printer.Print(agentsync.Progress{
		Detail: "Resolving agent directories on devbox",
	})
	now = now.Add(150 * time.Millisecond)
	printer.Print(agentsync.Progress{
		Detail: "Downloading session data from devbox (3 agents)",
	})
	now = now.Add(2 * time.Second)
	printer.Print(agentsync.Progress{
		Phase:           agentsync.PhaseSyncing,
		Detail:          "Processing sessions from devbox",
		SessionsTotal:   10,
		SessionsDone:    4,
		MessagesIndexed: 40,
	})
	now = now.Add(350 * time.Millisecond)
	printer.Print(agentsync.Progress{
		Phase:           agentsync.PhaseSyncing,
		Detail:          "Processing sessions from devbox",
		SessionsTotal:   10,
		SessionsDone:    10,
		MessagesIndexed: 100,
	})
	now = now.Add(3 * time.Second)
	printer.Print(agentsync.Progress{
		Detail: "Synced 10 sessions from devbox (1 unchanged)",
	})
	printer.Print(agentsync.Progress{
		Detail: "Skipped offline remote host laptop",
	})
	printer.Finish()

	got := out.String()
	assert.Contains(t, got, "  Resolving agent directories on devbox...\n")
	assert.Contains(t, got, "  Resolving agent directories on devbox: 150ms elapsed\n")
	assert.Contains(t, got, "  Downloading session data from devbox (3 agents)...\n")
	assert.Contains(t, got, "  Downloading session data from devbox (3 agents): 2s elapsed\n")
	assert.Contains(t, got, "\r  Processing sessions from devbox: 10/10 sessions (100%) · 100 messages\x1b[K")
	assert.Contains(t, got, "\n  Processing sessions from devbox: 3.35s elapsed\n")
	assert.Contains(t, got, "  Synced 10 sessions from devbox (1 unchanged)\n")
	assert.Contains(t, got, "  Skipped offline remote host laptop\n")
	assert.NotContains(t, got, "Skipped offline remote host laptop completed")
	assert.True(t, strings.HasSuffix(got, "\n"), "remote progress should finish on a newline")
}

func TestRemoteProgressPrinterRendersByteProgressInPlace(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 6, 24, 12, 0, 0, 0, time.UTC)
	clock := func() time.Time { return now }
	var out bytes.Buffer
	printer := newRemoteProgressPrinter(&out, clock)
	printer.terminal = true

	printer.Print(agentsync.Progress{
		Detail:     "Downloading session archive from devbox",
		BytesDone:  1 << 20,
		BytesTotal: 4 << 20,
	})
	now = now.Add(150 * time.Millisecond)
	printer.Print(agentsync.Progress{
		Detail:     "Downloading session archive from devbox",
		BytesDone:  4 << 20,
		BytesTotal: 4 << 20,
	})
	printer.Print(agentsync.Progress{
		Detail: "Extracting session archive from devbox",
	})
	now = now.Add(850 * time.Millisecond)
	printer.Finish()

	got := out.String()
	assert.Contains(t, got,
		"\r  Downloading session archive from devbox: 1.0 MB/4.0 MB (25%)\x1b[K")
	assert.Contains(t, got,
		"\r  Downloading session archive from devbox: 4.0 MB/4.0 MB (100%)\x1b[K")
	assert.Contains(t, got,
		"\n  Downloading session archive from devbox: 150ms elapsed\n")
	assert.Contains(t, got, "  Extracting session archive from devbox...\n")
	assert.Contains(t, got,
		"  Extracting session archive from devbox: 850ms elapsed\n")
}

func TestRemoteProgressPrinterRendersLocalSyncProgressWithoutDetail(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 6, 24, 12, 0, 0, 0, time.UTC)
	clock := func() time.Time { return now }
	var out bytes.Buffer
	printer := newRemoteProgressPrinter(&out, clock)
	printer.terminal = true

	printer.Print(agentsync.Progress{
		Phase:           agentsync.PhaseSyncing,
		SessionsTotal:   10,
		SessionsDone:    4,
		MessagesIndexed: 40,
	})
	now = now.Add(250 * time.Millisecond)
	printer.Print(agentsync.Progress{
		Phase:           agentsync.PhaseDone,
		SessionsTotal:   10,
		SessionsDone:    10,
		MessagesIndexed: 100,
	})
	printer.Print(agentsync.Progress{
		Detail: "Resolving agent directories on devbox",
	})

	got := out.String()
	assert.Contains(t, got, "\r  Syncing local sessions: 4/10 sessions (40%) · 40 messages\x1b[K")
	assert.Contains(t, got, "\r  Syncing local sessions: 10/10 sessions (100%) · 100 messages\x1b[K")
	assert.Contains(t, got, "\n  Syncing local sessions: 250ms elapsed\n")
	assert.Contains(t, got, "  Resolving agent directories on devbox...\n")
}

func TestRemoteProgressPrinterKeepsResyncLabelOnDoneProgress(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 6, 24, 12, 0, 0, 0, time.UTC)
	clock := func() time.Time { return now }
	var out bytes.Buffer
	printer := newRemoteProgressPrinter(&out, clock)
	printer.terminal = true

	printer.Print(agentsync.Progress{
		Phase:           agentsync.PhaseSyncing,
		Detail:          "Syncing sessions into rebuilt database",
		SessionsTotal:   10,
		SessionsDone:    4,
		MessagesIndexed: 40,
		Resync:          true,
	})
	now = now.Add(250 * time.Millisecond)
	printer.Print(agentsync.Progress{
		Phase:           agentsync.PhaseDone,
		SessionsTotal:   10,
		SessionsDone:    10,
		MessagesIndexed: 100,
		Resync:          true,
	})

	got := out.String()
	assert.Contains(t, got, "\r  Syncing sessions into rebuilt database: 10/10 sessions (100%) · 100 messages\x1b[K")
	assert.NotContains(t, got, "\r  Syncing local sessions: 10/10 sessions (100%) · 100 messages\x1b[K")
	assert.Contains(t, got, "\n  Syncing sessions into rebuilt database: 250ms elapsed\n")
}

func TestRunLocalSyncUsesCallerContextForResync(t *testing.T) {
	dataDir := t.TempDir()
	dbPath := filepath.Join(dataDir, "sessions.db")
	database, err := archivedb.Wrap(db.Open(t.Context(), dbPath))
	require.NoError(t, err)
	require.NoError(t, database.Close())

	raw, err := sql.Open("sqlite3", dbPath)
	require.NoError(t, err)
	_, err = raw.ExecContext(t.Context(), "PRAGMA user_version = 0")
	require.NoError(t, err)
	require.NoError(t, raw.Close())

	database, err = archivedb.Wrap(db.Open(t.Context(), dbPath))
	require.NoError(t, err)
	t.Cleanup(func() { database.Close() })
	require.True(t, database.NeedsResync())

	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	var didResync bool
	var syncErr error
	captureStdout(t, func() {
		didResync, syncErr = runLocalSync(ctx, config.Config{
			DataDir: dataDir,
			DBPath:  dbPath,
		}, database, false)
	})

	require.ErrorIs(t, syncErr, context.Canceled)
	assert.True(t, didResync)
	assert.True(t, database.NeedsResync())
}

func TestDoSyncUsesDaemonRouteWhenWritableDaemonRunning(t *testing.T) {
	env := newSyncCLIEnv(t)

	var syncCalled bool
	ts := syncRouteTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		if !assert.Equal(t, "/api/v1/sync", r.URL.Path) {
			return
		}
		if !assert.Equal(t, http.MethodPost, r.Method) {
			return
		}
		syncCalled = true
		writeDoneSSE(t, w, agentsync.SyncStats{Synced: 7})
	})

	registerSyncRouteTestRuntime(t, env.DataDir, ts.URL)

	hadFailures := doSync(t.Context(), SyncConfig{})
	require.False(t, hadFailures)
	assert.True(t, syncCalled)
	env.assertNoLocalDB(t)
}

func TestDoSyncFullUsesDaemonResyncRoute(t *testing.T) {
	env := newSyncCLIEnv(t)

	var resyncCalled bool
	ts := syncRouteTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		if !assert.Equal(t, "/api/v1/resync", r.URL.Path) {
			return
		}
		if !assert.Equal(t, http.MethodPost, r.Method) {
			return
		}
		resyncCalled = true
		w.Header().Set("Content-Type", "text/event-stream")
		_, err := io.WriteString(w,
			"event: progress\n"+
				"data: {\"phase\":\"rebuilding_search\",\"detail\":\"Rebuilding search index\",\"resync\":true}\n\n",
		)
		if !assert.NoError(t, err) {
			return
		}
		writeDoneSSE(t, w, agentsync.SyncStats{Synced: 9})
	})

	registerSyncRouteTestRuntime(t, env.DataDir, ts.URL)

	var hadFailures bool
	out := captureStdout(t, func() {
		hadFailures = doSync(t.Context(), SyncConfig{Full: true})
	})
	require.False(t, hadFailures)
	assert.True(t, resyncCalled)
	assert.Contains(t, out, "Rebuilding search index")
	env.assertNoLocalDB(t)
}

func TestDoSyncPrintsStatusBeforeWaitingForDaemonStartup(t *testing.T) {
	env := newSyncCLIEnv(t)
	ts := syncRouteTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		if !assert.Equal(t, "/api/v1/resync", r.URL.Path) {
			return
		}
		writeDoneSSE(t, w, agentsync.SyncStats{})
	})
	endpoint := serverEndpoint(t, ts)
	startupEntered := make(chan struct{})
	releaseStartup := make(chan struct{})
	t.Cleanup(func() {
		select {
		case <-releaseStartup:
		default:
			close(releaseStartup)
		}
	})
	stubStartBackgroundServeForTransport(t, func(
		context.Context, *config.Config, time.Duration, bool,
	) (*DaemonRuntime, error) {
		close(startupEntered)
		<-releaseStartup
		return &DaemonRuntime{Host: endpoint.Host, Port: endpoint.Port}, nil
	})

	stdout := filepath.Join(t.TempDir(), "stdout")
	outFile, err := os.Create(stdout)
	require.NoError(t, err)
	oldStdout := os.Stdout
	os.Stdout = outFile
	t.Cleanup(func() {
		os.Stdout = oldStdout
		_ = outFile.Close()
	})

	done := make(chan bool, 1)
	go func() {
		done <- doSync(t.Context(), SyncConfig{Full: true})
	}()
	<-startupEntered
	require.NoError(t, outFile.Sync())
	output, err := os.ReadFile(stdout)
	require.NoError(t, err)
	assert.Contains(t, string(output), "Preparing full sync...")

	close(releaseStartup)
	assert.False(t, <-done)
	require.NoError(t, outFile.Close())
	os.Stdout = oldStdout
	env.assertNoLocalDB(t)
}

func TestDoSyncSkipsRedundantDaemonInitialSync(t *testing.T) {
	tests := []struct {
		name     string
		cfg      SyncConfig
		wantPath string
	}{
		{name: "incremental", cfg: SyncConfig{}, wantPath: "/api/v1/sync"},
		{name: "full", cfg: SyncConfig{Full: true}, wantPath: "/api/v1/resync"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			env := newSyncCLIEnv(t)
			ts := syncRouteTestServer(t, func(w http.ResponseWriter, r *http.Request) {
				if !assert.Equal(t, tt.wantPath, r.URL.Path) {
					return
				}
				writeDoneSSE(t, w, agentsync.SyncStats{})
			})
			endpoint := serverEndpoint(t, ts)
			var skipInitialSync bool
			stubStartBackgroundServeForTransport(t, func(
				_ context.Context, cfg *config.Config, _ time.Duration, _ bool,
			) (*DaemonRuntime, error) {
				skipInitialSync = cfg.SkipInitialSync
				return &DaemonRuntime{Host: endpoint.Host, Port: endpoint.Port}, nil
			})

			hadFailures := doSync(t.Context(), tt.cfg)

			assert.False(t, hadFailures)
			assert.True(t, skipInitialSync)
			env.assertNoLocalDB(t)
		})
	}
}

func TestDoSyncRemoteHostKeepsDaemonInitialLocalSync(t *testing.T) {
	env := newSyncCLIEnv(t)
	require.NoError(t, os.WriteFile(filepath.Join(env.DataDir, "config.toml"), []byte(`[[remote_hosts]]
host = "other-box"
url = "https://other.example.test"
token = "other-token"
[[remote_hosts]]
host = "host-a.example"
url = "https://peer.example.test"
token = "remote-token"
`), 0o600))
	got, handler := captureRemoteSyncRequest(t)
	ts := remoteSyncRouteTestServer(t, handler)
	endpoint := serverEndpoint(t, ts)
	var skipInitialSync bool
	stubStartBackgroundServeForTransport(t, func(
		_ context.Context, cfg *config.Config, _ time.Duration, _ bool,
	) (*DaemonRuntime, error) {
		skipInitialSync = cfg.SkipInitialSync
		return &DaemonRuntime{Host: endpoint.Host, Port: endpoint.Port}, nil
	})

	hadFailures := doSync(t.Context(), SyncConfig{Host: "host-a.example"})

	assert.False(t, hadFailures)
	assert.False(t, skipInitialSync,
		"remote-only request needs the daemon startup local sync")
	assert.False(t, got.IncludeLocal,
		"the remote request must not duplicate the startup local sync")
	env.assertNoLocalDB(t)
}

func TestRunDaemonSyncTrimsBaseURLTrailingSlash(t *testing.T) {
	t.Parallel()
	var syncCalled bool
	ts := syncRouteTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		if !assert.Equal(t, "/api/v1/sync", r.URL.Path) {
			return
		}
		if !assert.Equal(t, strings.TrimSuffix(tsURL(t, r), "/"), r.Header.Get("Origin")) {
			return
		}
		syncCalled = true
		writeDoneSSE(t, w, agentsync.SyncStats{Synced: 7})
	})

	stats, err := runDaemonSync(
		t.Context(),
		transport{URL: ts.URL + "/"},
		"",
		false,
		false,
		nil,
	)
	require.NoError(t, err)
	assert.True(t, syncCalled)
	assert.Equal(t, 7, stats.Synced)
}

func TestRunDaemonSyncWaitsForBusyEngine(t *testing.T) {
	for _, cancelWait := range []bool{false, true} {
		t.Run(strconv.FormatBool(cancelWait), func(t *testing.T) {
			database := dbtest.OpenTestDB(t)
			engine := agentsync.NewEngine(t.Context(), database, agentsync.EngineConfig{})
			t.Cleanup(engine.Close)
			entered := make(chan struct{})
			release := make(chan struct{})
			done := make(chan error, 1)
			var releaseOnce stdsync.Once
			unblock := func() { releaseOnce.Do(func() { close(release) }) }
			go func() {
				done <- engine.RunExclusive(func() error {
					close(entered)
					<-release
					return nil
				})
			}()
			<-entered
			defer func() {
				unblock()
				require.NoError(t, <-done)
			}()

			var runs atomic.Int32
			ts := httptest.NewUnstartedServer(nil)
			defer ts.Close()
			cfg := config.Config{Host: "127.0.0.1", Port: ts.Listener.Addr().(*net.TCPAddr).Port}
			srv := server.New(cfg, database, engine,
				server.WithLocalSyncRunner(func(context.Context, func(agentsync.Progress)) (agentsync.SyncStats, error) {
					err := engine.TryRunExclusive(func() error {
						runs.Add(1)
						return nil
					})
					return agentsync.SyncStats{Synced: 7}, err
				}),
			)
			ts.Config.Handler = srv.Handler()
			ts.Start()
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			var waiting bool
			stats, err := runDaemonSync(ctx, transport{URL: ts.URL}, "", false, false,
				func(p agentsync.Progress) {
					waiting = true
					assert.Contains(t, p.Detail, "Waiting")
					assert.Zero(t, runs.Load(), "waiting must not run overlapping work")
					if cancelWait {
						cancel()
					} else {
						unblock()
					}
				},
			)
			assert.True(t, waiting, "the CLI must receive progress while the engine is busy")
			if cancelWait {
				require.ErrorIs(t, err, context.Canceled)
				assert.Zero(t, runs.Load())
			} else {
				require.NoError(t, err)
				assert.Equal(t, 7, stats.Synced)
				assert.EqualValues(t, 1, runs.Load())
			}
		})
	}
}

// TestRunDaemonSyncDetectsResyncRequired pins the stale-archive UX: only a
// /sync rejection carrying the resync-required header maps to
// errDaemonResyncRequired (so the CLI retries via /api/v1/resync); a plain
// non-200, or the same header on an already-full resync request, stays a
// generic error.
func TestRunDaemonSyncDetectsResyncRequired(t *testing.T) {
	tests := []struct {
		name       string
		withHeader bool
		full       bool
		wantResync bool
	}{
		{name: "409 with header on sync", withHeader: true, wantResync: true},
		{name: "409 without header", withHeader: false, wantResync: false},
		{name: "409 with header on resync", withHeader: true, full: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ts := syncRouteTestServer(t, func(w http.ResponseWriter, _ *http.Request) {
				if tt.withHeader {
					w.Header().Set(server.ResyncRequiredHeader, "true")
				}
				w.WriteHeader(http.StatusConflict)
			})

			_, err := runDaemonSync(
				t.Context(), transport{URL: ts.URL}, "", tt.full, false, nil,
			)
			require.Error(t, err)
			assert.Equal(t, tt.wantResync,
				errors.Is(err, errDaemonResyncRequired))
			assert.Contains(t, err.Error(), "HTTP 409")
		})
	}
}

func TestDoSyncRemoteHostUsesDaemonRouteWhenWritableDaemonRunning(t *testing.T) {
	env := newSyncCLIEnv(t)
	require.NoError(t, os.WriteFile(filepath.Join(env.DataDir, "config.toml"), []byte(`[[remote_hosts]]
host = "other-box"
url = "https://other.example.test"
token = "other-token"
[[remote_hosts]]
host = "devbox"
url = "https://peer.example.test"
token = "remote-token"
`), 0o600))

	got, handler := captureRemoteSyncRequest(t)
	ts := remoteSyncRouteTestServer(t, handler)
	registerSyncRouteTestRuntime(t, env.DataDir, ts.URL)

	hadFailures := doSync(t.Context(), SyncConfig{
		Host: "devbox",
		Full: true,
	})

	require.False(t, hadFailures)
	assert.False(t, got.IncludeLocal)
	assert.True(t, got.Full)
	require.Len(t, got.Hosts, 1)
	assert.Equal(t, config.RemoteHost{
		Host: "devbox",
		URL:  "https://peer.example.test",
	}, got.Hosts[0])
	env.assertNoLocalDB(t)
}

func TestDoSyncRemoteHostPrintsDaemonProgress(t *testing.T) {
	env := newSyncCLIEnv(t)
	require.NoError(t, os.WriteFile(filepath.Join(env.DataDir, "config.toml"), []byte(`[[remote_hosts]]
host = "other-box"
url = "https://other.example.test"
token = "other-token"
[[remote_hosts]]
host = "devbox"
url = "https://peer.example.test"
token = "remote-token"
`), 0o600))

	ts := remoteSyncRouteTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		if !assert.Equal(t, "/api/v1/sync/remotes", r.URL.Path) {
			return
		}
		if !assert.Equal(t, http.MethodPost, r.Method) {
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, err := io.WriteString(w,
			"event: progress\n"+
				"data: {\"detail\":\"Resolving agent directories on devbox\"}\n\n"+
				"event: done\n"+
				"data: {\"failures\":[]}\n\n",
		)
		if !assert.NoError(t, err) {
			return
		}
	})
	registerSyncRouteTestRuntime(t, env.DataDir, ts.URL)

	var hadFailures bool
	out := captureStdout(t, func() {
		hadFailures = doSync(t.Context(), SyncConfig{Host: "devbox"})
	})

	require.False(t, hadFailures)
	assert.Contains(t, out, "Running sync with remotes via daemon...")
	assert.Contains(t, out, "Resolving agent directories on devbox")
	assert.True(t, strings.HasSuffix(out, "\n"), "progress output should finish on a newline")
	env.assertNoLocalDB(t)
}

func TestDoSyncRemoteHostReportsDaemonFailure(t *testing.T) {
	for _, format := range []string{"json", "sse"} {
		t.Run(format, func(t *testing.T) {
			env := newSyncCLIEnv(t)
			require.NoError(t, os.WriteFile(filepath.Join(env.DataDir, "config.toml"), []byte(`[[remote_hosts]]
host = "devbox"
url = "https://peer.example.test"
token = "remote-token"
`), 0o600))
			const failure = `{"failures":[{"host":{"host":"devbox"},"error":"HTTP remote sync failed: cannot resolve the remote host name; check the url in this [[remote_hosts]] entry"}]}`
			ts := remoteSyncRouteTestServer(t, func(w http.ResponseWriter, r *http.Request) {
				assert.Equal(t, "/api/v1/sync/remotes", r.URL.Path)
				if format == "sse" {
					w.Header().Set("Content-Type", "text/event-stream")
					_, err := io.WriteString(w, "event: progress\ndata: {\"detail\":\"Resolving agent directories on devbox\"}\n\nevent: done\ndata: "+failure+"\n\n")
					assert.NoError(t, err)
					return
				}
				w.Header().Set("Content-Type", "application/json")
				_, err := io.WriteString(w, failure)
				assert.NoError(t, err)
			})
			registerSyncRouteTestRuntime(t, env.DataDir, ts.URL)

			var hadFailures bool
			var stdout string
			stderr := captureStderr(t, func() {
				stdout = captureStdout(t, func() {
					hadFailures = doSync(t.Context(), SyncConfig{Host: "devbox"})
				})
			})

			assert.True(t, hadFailures)
			assert.Contains(t, stderr, "devbox: HTTP remote sync failed: cannot resolve the remote host name; check the url in this [[remote_hosts]] entry")
			if format == "sse" {
				assert.Contains(t, stdout, "Resolving agent directories on devbox:")
				assert.Contains(t, stdout, " elapsed\n")
				assert.NotContains(t, stdout, "completed")
			}
			env.assertNoLocalDB(t)
		})
	}
}

func TestRunDaemonRemoteSyncTrimsBaseURLTrailingSlash(t *testing.T) {
	t.Parallel()
	ts := remoteSyncRouteTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		if !assert.Equal(t, "/api/v1/sync/remotes", r.URL.Path) {
			return
		}
		if !assert.Equal(t, strings.TrimSuffix(tsURL(t, r), "/"), r.Header.Get("Origin")) {
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"failures":[]}`)
	})

	failures, err := runDaemonRemoteSync(
		t.Context(),
		transport{URL: ts.URL + "/"},
		"",
		[]config.RemoteHost{{Host: "devbox"}},
		false,
		false,
		false,
		nil,
	)
	require.NoError(t, err)
	assert.Empty(t, failures)
}

func TestRunDaemonRemoteSyncReportsProgressEvents(t *testing.T) {
	t.Parallel()
	ts := remoteSyncRouteTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		if !assert.Equal(t, "/api/v1/sync/remotes", r.URL.Path) {
			return
		}
		assert.Contains(t, r.Header.Get("Accept"), "text/event-stream")
		w.Header().Set("Content-Type", "text/event-stream")
		_, err := io.WriteString(w,
			"event: progress\n"+
				"data: {\"phase\":\"rebuilding_search\",\"detail\":\"Rebuilding search index\",\"resync\":true}\n\n"+
				"event: done\n"+
				"data: {\"failures\":[]}\n\n",
		)
		if !assert.NoError(t, err) {
			return
		}
	})
	var progress []agentsync.Progress

	failures, err := runDaemonRemoteSync(
		t.Context(),
		transport{URL: ts.URL},
		"",
		[]config.RemoteHost{{Host: "devbox"}},
		false,
		true,
		false,
		func(p agentsync.Progress) {
			progress = append(progress, p)
		},
	)

	require.NoError(t, err)
	assert.Empty(t, failures)
	require.Len(t, progress, 1)
	assert.Equal(t, agentsync.PhaseRebuildingSearch, progress[0].Phase)
}

func TestRunDaemonRemoteSyncJSONReturnsTopLevelErrorWithEarlierFailures(t *testing.T) {
	t.Parallel()
	const blocked = "HTTP remote sync failed: pending cleanup still owns resources"
	ts := remoteSyncRouteTestServer(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, err := io.WriteString(w, `{
			"failures":[{"host":{"host":"alpha"},"error":"alpha failed"}],
			"error":"`+blocked+`"
		}`)
		if !assert.NoError(t, err) {
			return
		}
	})

	failures, err := runDaemonRemoteSync(
		t.Context(), transport{URL: ts.URL}, "",
		[]config.RemoteHost{{Host: "alpha"}, {Host: "beta"}},
		false, false, false, nil,
	)

	require.EqualError(t, err, blocked)
	require.Len(t, failures, 1)
	assert.Equal(t, "alpha", failures[0].Host.Host)
	assert.EqualError(t, failures[0].Err, "alpha failed")
}

func TestRunDaemonRemoteSyncJSONRejectsAbortedUnifiedRebuild(t *testing.T) {
	message := agentsync.ErrUnifiedRebuildAborted.Error() + ": list s3://archive/claude: ExpiredToken"
	ts := remoteSyncRouteTestServer(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, err := io.WriteString(w, `{
			"local_stats":{"aborted":true},
			"failures":[],
			"error":"`+message+`"
		}`)
		if !assert.NoError(t, err) {
			return
		}
	})

	failures, err := runDaemonRemoteSync(
		t.Context(), transport{URL: ts.URL}, "",
		[]config.RemoteHost{{Host: "alpha"}}, true, true, false, nil,
	)

	require.ErrorIs(t, err, agentsync.ErrUnifiedRebuildAborted)
	require.EqualError(t, err, message)
	assert.Empty(t, failures)
}

func TestRunDaemonRemoteSyncSSEReturnsTopLevelErrorWithEarlierFailures(t *testing.T) {
	t.Parallel()
	const blocked = "HTTP remote sync failed: pending cleanup still owns resources"
	ts := remoteSyncRouteTestServer(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, err := io.WriteString(w,
			"event: done\n"+
				`data: {"failures":[{"host":{"host":"alpha"},"error":"alpha failed"}],"error":"`+blocked+`"}`+
				"\n\n",
		)
		if !assert.NoError(t, err) {
			return
		}
	})

	failures, err := runDaemonRemoteSync(
		t.Context(), transport{URL: ts.URL}, "",
		[]config.RemoteHost{{Host: "alpha"}, {Host: "beta"}},
		false, false, false, nil,
	)

	require.EqualError(t, err, blocked)
	require.Len(t, failures, 1)
	assert.Equal(t, "alpha", failures[0].Host.Host)
	assert.EqualError(t, failures[0].Err, "alpha failed")
}

func TestRunDaemonRemoteSyncSSERejectsAbortedUnifiedRebuild(t *testing.T) {
	ts := remoteSyncRouteTestServer(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, err := io.WriteString(w,
			"event: done\n"+
				`data: {"local_stats":{"aborted":true},"failures":[],"error":"`+
				agentsync.ErrUnifiedRebuildAborted.Error()+`"}`+
				"\n\n",
		)
		if !assert.NoError(t, err) {
			return
		}
	})

	failures, err := runDaemonRemoteSync(
		t.Context(), transport{URL: ts.URL}, "",
		[]config.RemoteHost{{Host: "alpha"}}, true, true, false, nil,
	)

	require.ErrorIs(t, err, agentsync.ErrUnifiedRebuildAborted)
	assert.Empty(t, failures)
}

func TestRunDaemonRemoteSyncReportsWhyUnifiedRebuildAborted(t *testing.T) {
	t.Parallel()
	const reason = `sync source "alpha" did not finish: the rebuild found no session files`
	const s3Suffix = `; S3 listing failed: list s3://bucket/claude: 403`
	base := agentsync.ErrUnifiedRebuildAborted.Error()
	for _, tc := range []struct {
		name     string
		errText  string
		warnings []string
		want     string
	}{
		{"rebuild reason", base, []string{"an earlier warning", "resync aborted: " + reason}, base + ": " + reason},
		{"rebuild reason with s3 listing failure", base + s3Suffix, []string{"list s3://bucket/claude: 403", "resync aborted: " + reason}, base + ": " + reason + s3Suffix},
		{"unrelated warning", base, []string{"skipping claude: permission denied"}, base},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			body, err := json.Marshal(map[string]any{
				"local_stats": map[string]any{"aborted": true, "warnings": tc.warnings},
				"failures":    []any{},
				"error":       tc.errText,
				"error_code":  "unified_rebuild_aborted",
			})
			require.NoError(t, err)
			ts := remoteSyncRouteTestServer(t, func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "text/event-stream")
				_, err := io.WriteString(w, "event: done\ndata: "+string(body)+"\n\n")
				assert.NoError(t, err)
			})

			_, err = runDaemonRemoteSync(
				t.Context(), transport{URL: ts.URL}, "",
				[]config.RemoteHost{{Host: "alpha"}}, true, true, false, nil,
			)

			require.ErrorIs(t, err, agentsync.ErrUnifiedRebuildAborted)
			assert.EqualError(t, err, tc.want)
		})
	}
}

func TestDoSyncDaemonAbortedUnifiedRebuildExitsNonZero(t *testing.T) {
	dataDir := t.TempDir()
	cmd := exec.CommandContext(t.Context(),
		os.Args[0],
		"-test.run=^TestDoSyncDaemonAbortedUnifiedRebuildHelperProcess$",
	)
	cmd.Env = append(os.Environ(),
		"AGENTSVIEW_DAEMON_ABORTED_UNIFIED_HELPER=1",
		"AGENTSVIEW_DATA_DIR="+dataDir,
	)

	out, err := cmd.CombinedOutput()
	var exitErr *exec.ExitError
	require.ErrorAs(t, err, &exitErr)
	assert.Equal(t, 1, exitErr.ExitCode())
	assert.Contains(t, string(out),
		"fatal: daemon remote sync: "+agentsync.ErrUnifiedRebuildAborted.Error())
	assert.NotContains(t, string(out), "Sync complete")
}

func TestDoSyncDaemonAbortedUnifiedRebuildHelperProcess(t *testing.T) {
	if os.Getenv("AGENTSVIEW_DAEMON_ABORTED_UNIFIED_HELPER") != "1" {
		return
	}
	dataDir := os.Getenv("AGENTSVIEW_DATA_DIR")
	require.NotEmpty(t, dataDir)
	require.NoError(t, os.WriteFile(
		filepath.Join(dataDir, "config.toml"),
		[]byte(`[[remote_hosts]]
host = "alpha"
transport = "http"
url = "http://127.0.0.1:1"
token = "remote-token"
`),
		0o600,
	))
	ts := remoteSyncRouteTestServer(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, err := io.WriteString(w,
			"event: done\n"+
				`data: {"local_stats":{"aborted":true},"failures":[],"error":"`+
				agentsync.ErrUnifiedRebuildAborted.Error()+`"}`+
				"\n\n",
		)
		if !assert.NoError(t, err) {
			return
		}
	})
	registerSyncRouteTestRuntime(t, dataDir, ts.URL)

	doSync(t.Context(), SyncConfig{Full: true})
	os.Exit(0)
}

func TestDoSyncConfiguredRemoteHostsUsesDaemonRouteWithLocalSync(
	t *testing.T,
) {
	env := newSyncCLIEnv(t)
	require.NoError(t, os.WriteFile(
		filepath.Join(env.DataDir, "config.toml"),
		[]byte(`[[remote_hosts]]
host = "alpha"
url = "https://alpha.example.test"
token = "remote-token"
`),
		0o600,
	))

	got, handler := captureRemoteSyncRequest(t)
	ts := remoteSyncRouteTestServer(t, handler)
	registerSyncRouteTestRuntime(t, env.DataDir, ts.URL)

	hadFailures := doSync(t.Context(), SyncConfig{})

	require.False(t, hadFailures)
	assert.True(t, got.IncludeLocal)
	require.Len(t, got.Hosts, 1)
	assert.Equal(t, "alpha", got.Hosts[0].Host)
	assert.Equal(t, "https://alpha.example.test", got.Hosts[0].URL)
	env.assertNoLocalDB(t)
}

// syncCLIEnv is a daemon-backed CLI test environment: an isolated data dir
// exported via AGENTSVIEW_DATA_DIR with the global log writer restored on
// cleanup.
type syncCLIEnv struct {
	DataDir string
	DBPath  string
}

func newSyncCLIEnv(t *testing.T) syncCLIEnv {
	t.Helper()
	dataDir := testDataDir(t)
	restoreTestLogOutput(t)
	return syncCLIEnv{
		DataDir: dataDir,
		DBPath:  filepath.Join(dataDir, "sessions.db"),
	}
}

// assertNoLocalDB verifies the CLI deferred to the daemon instead of opening a
// local SQLite archive.
func (e syncCLIEnv) assertNoLocalDB(t *testing.T) {
	t.Helper()
	assert.NoFileExists(t, e.DBPath)
}

// remoteSyncRequest mirrors the JSON body the CLI POSTs to the daemon's
// /api/v1/sync/remotes route.
type remoteSyncRequest struct {
	Full         bool                `json:"full"`
	IncludeLocal bool                `json:"include_local"`
	Hosts        []config.RemoteHost `json:"hosts"`
}

// captureRemoteSyncRequest returns a handler that records the decoded remote
// sync request into the returned struct and replies with no failures.
func captureRemoteSyncRequest(t *testing.T) (*remoteSyncRequest, http.HandlerFunc) {
	t.Helper()
	got := &remoteSyncRequest{}
	return got, func(w http.ResponseWriter, r *http.Request) {
		if !assert.Equal(t, http.MethodPost, r.Method) {
			return
		}
		if !assert.NoError(t, json.UnmarshalRead(r.Body, got)) {
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"failures":[]}`)
	}
}

// doneSSE renders stats as a daemon sync "done" SSE event. When terminated is
// false the trailing blank line is omitted to exercise flush-on-EOF parsing.
func doneSSE(t *testing.T, stats agentsync.SyncStats, terminated bool) io.Reader {
	t.Helper()
	payload, err := json.Marshal(stats)
	require.NoError(t, err)
	suffix := "\n\n"
	if !terminated {
		suffix = "\n"
	}
	return strings.NewReader("event: done\ndata: " + string(payload) + suffix)
}

func sseString(t *testing.T, r io.Reader) string {
	t.Helper()
	data, err := io.ReadAll(r)
	require.NoError(t, err)
	return string(data)
}

// writeDoneSSE writes a terminated daemon sync "done" SSE event to w.
func writeDoneSSE(t *testing.T, w http.ResponseWriter, stats agentsync.SyncStats) {
	t.Helper()
	w.Header().Set("Content-Type", "text/event-stream")
	_, err := io.Copy(w, doneSSE(t, stats, true))
	require.NoError(t, err)
}

// daemonRouteTestServer starts an httptest server that answers daemon ping
// probes and dispatches the given routes by exact path.
func daemonRouteTestServer(
	t *testing.T,
	routes map[string]http.HandlerFunc,
) *httptest.Server {
	t.Helper()
	ping := daemon.NewPingHandler(daemon.PingHandlerOptions{
		Service: daemonService,
		Version: "test",
	})
	ts := httptest.NewServer(http.HandlerFunc(func(
		w http.ResponseWriter,
		r *http.Request,
	) {
		if r.URL.Path == "/api/ping" {
			ping.ServeHTTP(w, r)
			return
		}
		if h, ok := routes[r.URL.Path]; ok {
			h(w, r)
			return
		}
		http.NotFound(w, r)
	}))
	t.Cleanup(ts.Close)
	return ts
}

func syncRouteTestServer(
	t *testing.T,
	syncHandler http.HandlerFunc,
) *httptest.Server {
	t.Helper()
	return daemonRouteTestServer(t, map[string]http.HandlerFunc{
		"/api/v1/sync":   syncHandler,
		"/api/v1/resync": syncHandler,
	})
}

func remoteSyncRouteTestServer(
	t *testing.T,
	remoteHandler http.HandlerFunc,
) *httptest.Server {
	t.Helper()
	return daemonRouteTestServer(t, map[string]http.HandlerFunc{
		"/api/v1/sync/remotes": remoteHandler,
	})
}

func registerSyncRouteTestRuntime(
	t *testing.T,
	dataDir string,
	rawURL string,
) {
	t.Helper()
	registerTestRuntime(t, dataDir, rawURL, false)
}

func registerTestRuntime(
	t *testing.T,
	dataDir string,
	rawURL string,
	readOnly bool,
) {
	t.Helper()

	u, err := url.Parse(rawURL)
	require.NoError(t, err)
	host, portText, err := net.SplitHostPort(u.Host)
	require.NoError(t, err)
	port, err := strconv.Atoi(portText)
	require.NoError(t, err)
	_, err = WriteDaemonRuntime(dataDir, host, port, "test", readOnly)
	require.NoError(t, err)
}

func tsURL(t *testing.T, r *http.Request) string {
	t.Helper()
	return "http://" + r.Host
}

func TestRunRemoteSyncWithOmittedTransportReachesHTTPMirrorPath(t *testing.T) {
	manifestRequests := 0
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		remotesync.SetProtocolHeader(w.Header())
		switch r.URL.Path {
		case "/api/v1/remote-sync/targets":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{}`))
		case "/api/v1/remote-sync/manifest":
			manifestRequests++
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"files":[]}`))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(ts.Close)
	database := dbtest.OpenTestDB(t)

	_, err := runRemoteSyncTransport(
		t.Context(),
		config.Config{DataDir: t.TempDir()},
		database,
		config.RemoteHost{
			Host:  "devbox",
			URL:   ts.URL,
			Token: "remote-token",
		},
		false, nil,
	)
	require.NoError(t, err)
	assert.Equal(t, 1, manifestRequests,
		"configured DataDir must route HTTP sync through the manifest/mirror path")
}

func TestFullResyncNamesUnreadableFile(t *testing.T) {
	t.Parallel()
	cfg, database := newDirectSyncFixture(t)
	root := t.TempDir()
	cfg.AgentDirs[parser.AgentGemini] = []string{root}
	path := reloadGeminiSessionPath(root, "cut")
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
	require.NoError(t, os.WriteFile(path, []byte(`{"sessionId":"cut",`), 0o600))
	_, stats, err := runLocalSyncResult(t.Context(), cfg, database, true)
	require.ErrorContains(t, err, "the archive was rebuilt with 1 failure: ")
	require.ErrorContains(t, err, path)
	require.ErrorContains(t, err, "invalid Gemini session")
	require.True(t, stats.ArchiveRebuilt)
	session, lookupErr := database.GetSession(t.Context(), "session")
	require.NoError(t, lookupErr)
	require.NotNil(t, session)
}

func TestDaemonResyncReportsInstalledFileFailure(t *testing.T) {
	t.Parallel()
	cfg, database := newDirectSyncFixture(t)
	cfg.Host = "127.0.0.1"
	engine := agentsync.NewEngine(t.Context(), database, workerEngineConfig(cfg))
	t.Cleanup(engine.Close)
	const detail = "session-cut.json: unexpected end of JSON input"
	result := resyncBuildResultFromStats(t.Context(), agentsync.SyncStats{Synced: 1, Failed: 3, FileFailure: detail}, nil)
	data, err := json.Marshal(result)
	require.NoError(t, err)
	var received workerResult
	require.NoError(t, json.Unmarshal(data, &received))
	stats := statsFromWorkerResult(received)
	assert.NotContains(t, stats.ProcessingError().Error(), "rebuilt")
	stats.ArchiveRebuilt = true
	ts := serveIngestionArchive(t, cfg, database, engine, nil, server.WithLocalResyncRunner(func(context.Context, func(agentsync.Progress)) (agentsync.SyncStats, error) {
		return stats, nil
	}))
	_, err = runDaemonSync(t.Context(), transport{URL: ts.URL}, "", true, false, nil)
	require.ErrorContains(t, err, detail)
	require.ErrorContains(t, err, "the archive was rebuilt with 3 failures, including "+detail)
	cmd, _, findErr := newRootCommand().Find([]string{"source", "sync"})
	require.NoError(t, findErr)
	var diagnostic *cliDiagnosticError
	require.ErrorAs(t, contextualizeCLIError(cmd, err, false), &diagnostic)
	assert.Equal(t, "run `agentsview source sync --help` for flags and examples", diagnostic.hint)
}

func TestRunLocalSyncReportsDiscardedFullResync(t *testing.T) {
	cfg, database := newDirectSyncFixture(t)
	restore := db.SetCloseDrainTimeoutForTest(100 * time.Millisecond)
	defer restore()
	// A reader that stays open keeps the swap from closing the archive, so
	// the rebuilt replacement is discarded.
	pinned, err := database.Reader().Query(t.Context(), "SELECT 1")
	require.NoError(t, err)
	pinnedOpen := true
	defer func() {
		if pinnedOpen {
			require.NoError(t, pinned.Err())
			require.NoError(t, pinned.Close())
		}
	}()

	var syncErr error
	out := captureStdout(t, func() {
		_, syncErr = runLocalSync(t.Context(), cfg, database, true)
	})
	require.NoError(t, pinned.Err())
	require.NoError(t, pinned.Close())
	pinnedOpen = false

	require.Error(t, syncErr)
	assert.Contains(t, syncErr.Error(), "full resync not installed, archive unchanged")
	assert.NotContains(t, out, "Sync complete")
	assert.Contains(t, out, "Closing current database before swap stopped after")
	session, err := database.GetSession(t.Context(), "session")
	require.NoError(t, err)
	assert.Nil(t, session, "the discarded rebuild must not be replaced by an incremental pass")
}

func TestResyncProgressPrinterFailDoesNotReportCompletion(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 6, 24, 12, 0, 0, 0, time.UTC)
	var out bytes.Buffer
	printer := newResyncProgressPrinter(&out, func() time.Time { return now })
	printer.Print(agentsync.Progress{
		Phase:  agentsync.PhaseCopyingMetadata,
		Detail: "Closing current database before swap",
		Resync: true,
	})
	now = now.Add(5 * time.Second)
	printer.Fail()
	printer.Finish()

	assert.Equal(t,
		"  Closing current database before swap...\n"+
			"  Closing current database before swap stopped after 5s\n",
		out.String())
}

func TestRefusedRebuildExchangesLocalTarget(t *testing.T) {
	cfg, database := newDirectSyncFixture(t)
	_, err := runLocalSync(t.Context(), cfg, database, false)
	require.NoError(t, err)
	require.NoError(t, os.Remove(filepath.Join(cfg.DataDir, "local-claude", "project", "session.jsonl")))
	target := t.TempDir()
	out := captureStdout(t, func() {
		_, err = runLocalAndArtifactFolderSync(t.Context(), cfg, database, SyncConfig{Full: true, Target: target})
	})
	require.ErrorContains(t, err, "full rebuild refused: kept the existing archive")
	assert.Contains(t, out, "Full rebuild refused; ran an incremental sync instead")
	assert.NotContains(t, out, "Sync complete")
	assert.Contains(t, out, "published 1 object")
}

func TestDaemonRebuildTarget(t *testing.T) {
	if mode := os.Getenv("AGENTSVIEW_TEST_REBUILD"); mode != "" {
		target := os.Getenv("AGENTSVIEW_TEST_TARGET")
		doSync(t.Context(), SyncConfig{Full: true, Target: target})
		return
	}
	for _, mode := range []string{"no target", "exchange", "exchange failure"} {
		t.Run(mode, func(t *testing.T) {
			env := newSyncCLIEnv(t)
			var exchanged atomic.Bool
			ts := daemonRouteTestServer(t, map[string]http.HandlerFunc{
				"/api/v1/resync": func(w http.ResponseWriter, _ *http.Request) {
					w.Header().Set("Content-Type", "text/event-stream")
					fmt.Fprint(w, "event: done\ndata: {\"rebuild_refused\":\"kept the existing archive\"}\n\n")
				},
				"/api/v1/artifacts/exchange": func(w http.ResponseWriter, _ *http.Request) {
					exchanged.Store(true)
					if mode == "exchange failure" {
						w.WriteHeader(http.StatusInternalServerError)
						return
					}
					w.Header().Set("Content-Type", "application/json")
					fmt.Fprint(w, `{"origin":"node-a1b2c3","exported_sessions":1}`)
				},
			})
			registerSyncRouteTestRuntime(t, env.DataDir, ts.URL)
			cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestDaemonRebuildTarget$")
			cmd.Env = append(os.Environ(), "AGENTSVIEW_TEST_REBUILD="+mode)
			if mode != "no target" {
				cmd.Env = append(cmd.Env, "AGENTSVIEW_TEST_TARGET="+t.TempDir())
			}
			out, err := cmd.CombinedOutput()
			var exitErr *exec.ExitError
			require.ErrorAs(t, err, &exitErr)
			assert.Equal(t, 1, exitErr.ExitCode())
			assert.NotContains(t, string(out), "Sync complete")
			assert.Equal(t, mode == "exchange" || mode == "exchange failure", exchanged.Load())
			assert.Contains(t, string(out), "full rebuild refused: kept the existing archive")
			switch mode {
			case "exchange":
				assert.Contains(t, string(out), "Artifacts: exported 1 session")
			case "exchange failure":
				assert.Contains(t, string(out), "daemon artifact exchange failed")
			}
		})
	}
}

func TestDoSyncBuildsFirstImportIndexes(t *testing.T) {
	isolateDirectCLISources(t)
	env := newSyncCLIEnv(t)
	t.Setenv("AGENTSVIEW_NO_DAEMON", "1")
	root := t.TempDir()
	t.Setenv("CLAUDE_PROJECTS_DIR", root)
	writeStartupTestSession(t, filepath.Join(root, "project", "session.jsonl"))

	// Progress only prints to a terminal. Observe it before the CLI filters it.
	original := coordinateLocalSyncRunner
	t.Cleanup(func() { coordinateLocalSyncRunner = original })
	var available, rebuilding bool
	coordinateLocalSyncRunner = func(
		ctx context.Context, cfg config.Config, database *archivedb.DB, full bool, progress agentsync.ProgressFunc, fallback bool,
		prepare func() (agentsync.RebuildOptions, agentsync.RebuildCleanup, error), work func(bool, bool) error,
	) (bool, agentsync.SyncStats, error) {
		available = syncTestHasFTS5(t, database)
		observe := func(p agentsync.Progress) {
			if p.Phase == agentsync.PhaseRebuildingSearch {
				rebuilding = true
				assertSyncIndexes(t, env.DBPath, 1, false, false)
			}
			progress(p)
		}
		return original(ctx, cfg, database, full, observe, fallback, prepare, work)
	}
	require.False(t, doSync(t.Context(), SyncConfig{}))
	assertSyncIndexes(t, env.DBPath, 1, true, true)
	assert.Equal(t, available, rebuilding)
}
