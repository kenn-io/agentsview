package rawsynccmd

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/cli/clitest"
	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/dbtest"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/rawcheckpoint"
	"go.kenn.io/agentsview/internal/rawwatch"
	"go.kenn.io/agentsview/internal/server"
	syncpkg "go.kenn.io/agentsview/internal/sync"
	"go.kenn.io/kit/safefileio"
)

func TestDaemonRawSyncBackoffRecoversFromLockContentionAndCredentialFileFix(t *testing.T) {
	t.Run("recovers after competing checkpoint lock closes", func(t *testing.T) {
		clitest.ClearRawSyncEnv(t)
		dataDir := t.TempDir()
		credPath := clitest.WritePrivateRawSyncCredential(t, dataDir, "avdc_lock_secret")
		claudeDir := filepath.Join(t.TempDir(), "claude-projects")
		require.NoError(t, os.MkdirAll(claudeDir, 0o700))

		competing, err := rawcheckpoint.Open(t.Context(), RawSyncCheckpointPath(dataDir))
		require.NoError(t, err)
		defer func() { _ = competing.Close() }()

		cfg := config.Config{
			DataDir:   dataDir,
			AgentDirs: map[parser.AgentType][]string{parser.AgentClaude: {claudeDir}},
			RawSync: config.RawSyncConfig{
				Upload:            true,
				Server:            "http://127.0.0.1:18080",
				DeviceID:          "dev-lock",
				CredentialFile:    credPath,
				AllowInsecureHTTP: true,
			},
		}
		board := rawwatch.NewStatusBoard(true)
		runner := NewDaemonRawSync(cfg, board, nil)

		synctest.Test(t, func(t *testing.T) {
			type openResult struct {
				rt  *rawSyncRuntime
				err error
			}
			resCh := make(chan openResult, 1)
			go func() {
				rt, _, openErr := runner.openWithBackoff(t.Context())
				resCh <- openResult{rt: rt, err: openErr}
			}()

			synctest.Wait()
			snap := board.Snapshot()
			assert.Equal(t, rawwatch.StateError, snap.State)
			assert.Equal(t, "checkpoint or spool is already in use", snap.LastError)

			require.NoError(t, competing.Close())
			time.Sleep(defaultDaemonRawSyncSetupInitialBackoff * 2)
			synctest.Wait()

			res := <-resCh
			require.NoError(t, res.err)
			require.NotNil(t, res.rt)
			require.NoError(t, res.rt.Close())
		})
	})

	t.Run("bad credential file hides path and recovers once created", func(t *testing.T) {
		clitest.ClearRawSyncEnv(t)
		dataDir := t.TempDir()
		require.NoError(t, os.Chmod(dataDir, 0o700))
		credPath := filepath.Join(dataDir, "missing-secret-path.credential")
		claudeDir := filepath.Join(t.TempDir(), "claude-projects")
		require.NoError(t, os.MkdirAll(claudeDir, 0o700))

		cfg := config.Config{
			DataDir:   dataDir,
			AgentDirs: map[parser.AgentType][]string{parser.AgentClaude: {claudeDir}},
			RawSync: config.RawSyncConfig{
				Upload:            true,
				Server:            "http://127.0.0.1:18080",
				DeviceID:          "dev-cred",
				CredentialFile:    credPath,
				AllowInsecureHTTP: true,
			},
		}
		board := rawwatch.NewStatusBoard(true)
		runner := NewDaemonRawSync(cfg, board, nil)

		synctest.Test(t, func(t *testing.T) {
			type openResult struct {
				rt  *rawSyncRuntime
				err error
			}
			resCh := make(chan openResult, 1)
			go func() {
				rt, _, openErr := runner.openWithBackoff(t.Context())
				resCh <- openResult{rt: rt, err: openErr}
			}()

			synctest.Wait()
			snap := board.Snapshot()
			assert.Equal(t, rawwatch.StateRetrying, snap.State)
			assert.Equal(t, "credential_file is unreadable or not owner-only (0600)", snap.LastError)
			assert.NotContains(t, snap.LastError, "missing-secret-path")
			assert.NotContains(t, snap.Message, dataDir)
			lines := rawwatch.StatusLines(snap)
			require.NotEmpty(t, lines)
			assert.Contains(t, lines[0], "retrying setup:")
			assert.NotContains(t, lines[0], "restart daemon")

			if runtime.GOOS == "windows" {
				f, err := safefileio.CreatePrivateFile(credPath)
				require.NoError(t, err)
				_, err = f.WriteString("avdc_recovered_secret\n")
				require.NoError(t, err)
				require.NoError(t, f.Close())
			} else {
				require.NoError(t, os.WriteFile(credPath, []byte("avdc_recovered_secret\n"), 0o600))
			}

			time.Sleep(defaultDaemonRawSyncSetupInitialBackoff * 2)
			synctest.Wait()

			res := <-resCh
			require.NoError(t, res.err)
			require.NotNil(t, res.rt)
			require.NoError(t, res.rt.Close())
		})
	})
}

func TestDaemonRawSyncPermanentConflictsStopImmediately(t *testing.T) {
	t.Run("checkpoint destination mismatch", func(t *testing.T) {
		clitest.ClearRawSyncEnv(t)
		dataDir := t.TempDir()
		credPath := clitest.WritePrivateRawSyncCredential(t, dataDir, "avdc_conflict_secret")
		claudeDir := filepath.Join(t.TempDir(), "claude-projects")
		require.NoError(t, os.MkdirAll(claudeDir, 0o700))

		store, err := rawcheckpoint.Open(t.Context(), RawSyncCheckpointPath(dataDir))
		require.NoError(t, err)
		require.NoError(t, store.EnsureDevice(t.Context(), "dev-1"))
		require.NoError(t, store.EnsureDestination(t.Context(), "https://other.example.test"))
		require.NoError(t, store.Close())

		cfg := config.Config{
			DataDir:   dataDir,
			AgentDirs: map[parser.AgentType][]string{parser.AgentClaude: {claudeDir}},
			RawSync: config.RawSyncConfig{
				Upload:         true,
				Server:         "https://hub.example.test",
				DeviceID:       "dev-1",
				CredentialFile: credPath,
			},
		}
		board := rawwatch.NewStatusBoard(true)
		runner := NewDaemonRawSync(cfg, board, nil)

		_, _, err = runner.openWithBackoff(t.Context())
		require.ErrorIs(t, err, rawcheckpoint.ErrDestinationMismatch)
		snap := board.Snapshot()
		assert.Equal(t, rawwatch.StateConfigError, snap.State)
		assert.Equal(t, "server URL does not match checkpoint destination", snap.LastError)
		lines := rawwatch.StatusLines(snap)
		require.NotEmpty(t, lines)
		assert.Contains(t, lines[0], "uploads disabled; fix config and restart daemon")
	})

	t.Run("missing server config", func(t *testing.T) {
		clitest.ClearRawSyncEnv(t)
		cfg := config.Config{
			DataDir: t.TempDir(),
			RawSync: config.RawSyncConfig{Upload: true},
		}
		board := rawwatch.NewStatusBoard(true)
		runner := NewDaemonRawSync(cfg, board, nil)

		_, _, err := runner.openWithBackoff(t.Context())
		require.Error(t, err)
		snap := board.Snapshot()
		assert.Equal(t, rawwatch.StateConfigError, snap.State)
		assert.Contains(t, snap.LastError, "[raw_sync] server")
		lines := rawwatch.StatusLines(snap)
		require.NotEmpty(t, lines)
		assert.Contains(t, lines[0], "uploads disabled; fix config and restart daemon")
	})
}

func TestDaemonRawSyncStepSurfacesFailureAndClearsOnRecovery(t *testing.T) {
	clitest.ClearRawSyncEnv(t)
	dataDir := t.TempDir()
	credPath := clitest.WritePrivateRawSyncCredential(t, dataDir, "avdc_retry_secret")
	claudeDir := filepath.Join(t.TempDir(), "claude-projects")
	projDir := filepath.Join(claudeDir, "-tmp-retry")
	require.NoError(t, os.MkdirAll(projDir, 0o700))
	require.NoError(t, os.WriteFile(
		filepath.Join(projDir, "sess-retry.jsonl"),
		[]byte(`{"type":"user","uuid":"u1","timestamp":"2026-12-06T10:00:00Z","message":{"role":"user","content":"retry me"}}`+"\n"),
		0o600,
	))

	hubServer, hub := clitest.NewStubRawSyncHub(t, "dev-retry", "avdc_retry_secret")
	hub.FailUploads.Store(true)

	cfg := config.Config{
		DataDir: dataDir,
		AgentDirs: map[parser.AgentType][]string{
			parser.AgentClaude:   {claudeDir},
			parser.AgentHermes:   {filepath.Join(dataDir, "missing-hermes")},
			parser.AgentOpenCode: {filepath.Join(dataDir, "missing-opencode")},
		},
		RawSync: config.RawSyncConfig{
			Upload:            true,
			Server:            hubServer.URL,
			DeviceID:          "dev-retry",
			CredentialFile:    credPath,
			AllowInsecureHTTP: true,
		},
	}
	conn, err := resolveRawSyncConnection(cfg, "", "", false)
	require.NoError(t, err)
	rt, err := openRawSyncRuntime(t.Context(), cfg, conn, defaultRawSyncAuditLimit)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, rt.Close()) })

	board := rawwatch.NewStatusBoard(true)
	board.SetDeviceID(conn.DeviceID)
	board.SetState(rawwatch.StateRunning, "")
	runner := NewDaemonRawSync(cfg, board, nil)
	worker := &daemonRawSyncWorker{d: runner, rt: rt}

	// Upload failure surfaces classified HTTP error and pending state.
	err = worker.AuditAll(t.Context())
	require.Error(t, err)
	snap := board.Snapshot()
	assert.Equal(t, rawwatch.StateRetrying, snap.State)
	assert.Equal(t, "HTTP 503 (internal_error)", snap.LastError)
	assert.Equal(t, 1, snap.PendingGenerations)
	assert.NotNil(t, snap.LastCaptureAt)
	assert.Nil(t, snap.LastAcceptedAt)

	// Once the hub recovers, writing a fresh session uploads cleanly and
	// clears the operational error on the board.
	hub.FailUploads.Store(false)
	require.NoError(t, os.WriteFile(
		filepath.Join(projDir, "sess-retry-2.jsonl"),
		[]byte(`{"type":"user","uuid":"u2","timestamp":"2026-12-06T10:01:00Z","message":{"role":"user","content":"recovered"}}`+"\n"),
		0o600,
	))
	require.NoError(t, worker.AuditAll(t.Context()))

	manifest := <-hub.Committed
	assert.Equal(t, parser.AgentClaude, manifest.Provider)
	snap = board.Snapshot()
	assert.Empty(t, snap.LastError)
	assert.NotNil(t, snap.LastAcceptedAt)

	// A file that cannot be read does not fail the audit, but its warning
	// persists across empty upload retries and unrelated watch batches until a
	// completed audit pass can read it, while missing default roots (codex here)
	// produce no warning.
	if runtime.GOOS != "windows" && os.Geteuid() != 0 {
		blocked := filepath.Join(projDir, "sess-blocked.jsonl")
		require.NoError(t, os.WriteFile(
			blocked,
			[]byte(`{"type":"user","uuid":"u3","timestamp":"2026-12-06T10:02:00Z","message":{"role":"user","content":"blocked"}}`+"\n"),
			0o000,
		))
		t.Cleanup(func() { _ = os.Chmod(blocked, 0o600) })

		require.NoError(t, worker.AuditAll(t.Context()))
		assert.Equal(t, "capture skipped rejected sources", board.Snapshot().LastError)

		// Empty upload retry and an unrelated healthy watcher batch must not
		// clear the active capture warning.
		require.NoError(t, worker.Drain(t.Context()))
		assert.Equal(t, "capture skipped rejected sources", board.Snapshot().LastError)

		healthy := filepath.Join(projDir, "sess-retry-2.jsonl")
		require.NoError(t, worker.runStep(t.Context(), "watch batch", func(workCtx context.Context) error {
			return rt.worker.HandleBatch(workCtx, syncpkg.WatchBatch{Paths: []string{healthy}})
		}))
		assert.Equal(t, "capture skipped rejected sources", board.Snapshot().LastError)

		// Restoring permissions lets the next audit capture, upload, and clear.
		require.NoError(t, os.Chmod(blocked, 0o600))
		require.NoError(t, worker.AuditAll(t.Context()))
		<-hub.Committed
		assert.Empty(t, board.Snapshot().LastError)
	}

	// Draining idle tracker skips step work without clearing a recorded error.
	synctest.Test(t, func(t *testing.T) {
		tracker := server.NewIdleTracker(time.Second, func() {})
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		go tracker.Run(ctx)
		time.Sleep(2 * time.Second)
		synctest.Wait()

		board.RecordError("HTTP 503 (internal_error)")
		drainingRunner := NewDaemonRawSync(cfg, board, tracker)
		drainingWorker := &daemonRawSyncWorker{d: drainingRunner, rt: rt}
		called := false
		_ = drainingWorker.runStep(t.Context(), "audit", func(context.Context) error {
			called = true
			return nil
		})
		assert.False(t, called)
		assert.Equal(t, "HTTP 503 (internal_error)", board.Snapshot().LastError)
	})
}

func TestDaemonRawSyncReloadDropsFoldersAndProviders(t *testing.T) {
	const line = `{"type":"user","uuid":"u1","timestamp":"2026-12-06T10:00:00Z","message":{"role":"user","content":"hello"}}` + "\n"
	clitest.ClearRawSyncEnv(t)
	dataDir := t.TempDir()
	credPath := clitest.WritePrivateRawSyncCredential(t, dataDir, "avdc_reload_secret")
	removed, kept := filepath.Join(t.TempDir(), "projects"), filepath.Join(t.TempDir(), "projects")
	write := func(root, id string) {
		dbtest.WriteTestFile(t, filepath.Join(root, "-tmp-project", id+".jsonl"), []byte(line))
	}
	write(removed, "removed-1")
	hubServer, hub := clitest.NewStubRawSyncHub(t, "laptop-reload", "avdc_reload_secret")
	cfg := config.Config{
		DataDir:   dataDir,
		AgentDirs: map[parser.AgentType][]string{parser.AgentClaude: {removed}},
		RawSync: config.RawSyncConfig{
			Upload: true, Server: hubServer.URL, DeviceID: "laptop-reload",
			CredentialFile: credPath, AllowInsecureHTTP: true,
		},
	}
	board := rawwatch.NewStatusBoard(true)
	runner := NewDaemonRawSync(cfg, board, nil)
	runner.Start(t.Context())
	t.Cleanup(runner.Stop)
	first := <-hub.Committed

	cfg.DisabledAgents = []parser.AgentType{parser.AgentClaude}
	runner.Reload(cfg)
	<-runner.done
	assert.Equal(t, rawwatch.StateConfigError, board.Snapshot().State)

	write(removed, "removed-2")
	write(kept, "kept-1")
	cfg.DisabledAgents = nil
	cfg.AgentDirs = map[parser.AgentType][]string{parser.AgentClaude: {kept}}
	runner.Reload(cfg)
	// A reload can interrupt the first upload, which is then sent again.
	for (<-hub.Committed).ConfiguredRootID == first.ConfiguredRootID {
	}

	// A check captures from every folder before it uploads, so the store now
	// knows all sessions that the last one found.
	runner.Stop()
	store, err := rawcheckpoint.Open(t.Context(), RawSyncCheckpointPath(dataDir))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, store.Close()) })
	sources, err := store.ConfiguredRootSources(t.Context(), parser.AgentClaude, first.ConfiguredRootID)
	require.NoError(t, err)
	require.Len(t, sources, 1)
	assert.Equal(t, first.SourceKey, sources[0].SourceKey)
}
