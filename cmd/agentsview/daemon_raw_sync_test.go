package main

import (
	"context"
	"encoding/json/v2"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/dbtest"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/rawcheckpoint"
	"go.kenn.io/agentsview/internal/rawsync"
	"go.kenn.io/agentsview/internal/rawwatch"
	"go.kenn.io/agentsview/internal/server"
	syncpkg "go.kenn.io/agentsview/internal/sync"
	"go.kenn.io/agentsview/internal/testutil"
	"go.kenn.io/kit/safefileio"
)

type stubRawSyncUpload struct {
	object rawsync.ObjectRef
	data   []byte
}

type stubRawSyncHub struct {
	mu          sync.Mutex
	objects     map[string][]byte
	uploads     map[string]*stubRawSyncUpload
	manifests   []rawsync.Manifest
	genBySource map[string]int64
	committed   chan rawsync.Manifest
	failUploads atomic.Bool
}

func newStubRawSyncHub(t *testing.T, expectedDevice, expectedCred string) (*httptest.Server, *stubRawSyncHub) {
	t.Helper()
	hub := &stubRawSyncHub{
		objects:     make(map[string][]byte),
		uploads:     make(map[string]*stubRawSyncUpload),
		genBySource: make(map[string]int64),
		committed:   make(chan rawsync.Manifest, 16),
	}
	var uploadSeq atomic.Int64
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/raw-sync/tokens":
			if r.Header.Get("X-AgentsView-Device-ID") != expectedDevice ||
				r.Header.Get("Authorization") != "Bearer "+expectedCred {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusUnauthorized)
				_, _ = io.WriteString(w, `{"code":"unauthorized","error":"bad credential"}`)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprintf(w, `{"token":"avdt_test","device_id":%q,"scopes":["raw_sync:upload","raw_sync:commit"],"expires_at":%q}`,
				expectedDevice, time.Now().UTC().Add(time.Hour).Format(time.RFC3339))

		case hub.failUploads.Load():
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = io.WriteString(w, `{"code":"internal_error","error":"temporary outage"}`)

		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/raw-sync/objects/missing":
			var req struct {
				Objects []rawsync.ObjectRef `json:"objects"`
			}
			body, _ := io.ReadAll(r.Body)
			_ = json.Unmarshal(body, &req)
			hub.mu.Lock()
			missing := make([]rawsync.ObjectRef, 0)
			for _, obj := range req.Objects {
				if _, ok := hub.objects[obj.SHA256]; !ok {
					missing = append(missing, obj)
				}
			}
			hub.mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			testutil.RespondJSON(t, w, map[string]any{"missing": missing})

		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/raw-sync/uploads":
			var req struct {
				Object rawsync.ObjectRef `json:"object"`
			}
			body, _ := io.ReadAll(r.Body)
			_ = json.Unmarshal(body, &req)
			id := fmt.Sprintf("upl_%d", uploadSeq.Add(1))
			hub.mu.Lock()
			hub.uploads[id] = &stubRawSyncUpload{object: req.Object}
			hub.mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("Location", "/api/v1/raw-sync/uploads/"+id)
			w.Header().Set("Upload-Offset", "0")
			_, _ = fmt.Fprintf(w, `{"upload_id":%q,"object":{"sha256":%q,"length":%d},"offset":0,"chunk_bytes":4194304,"complete":false}`,
				id, req.Object.SHA256, req.Object.Length)

		case r.Method == http.MethodPatch && len(r.URL.Path) > len("/api/v1/raw-sync/uploads/"):
			id := r.URL.Path[len("/api/v1/raw-sync/uploads/"):]
			chunk, _ := io.ReadAll(r.Body)
			hub.mu.Lock()
			up := hub.uploads[id]
			var obj rawsync.ObjectRef
			n := 0
			if up != nil {
				obj = up.object
				up.data = append(up.data, chunk...)
				n = len(up.data)
				hub.objects[obj.SHA256] = append([]byte(nil), up.data...)
			}
			hub.mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("Upload-Offset", strconv.Itoa(n))
			w.Header().Set("Upload-Complete", "true")
			_, _ = fmt.Fprintf(w, `{"upload_id":%q,"object":{"sha256":%q,"length":%d},"offset":%d,"chunk_bytes":4194304,"complete":true}`,
				id, obj.SHA256, obj.Length, n)

		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/raw-sync/manifests":
			var manifest rawsync.Manifest
			body, _ := io.ReadAll(r.Body)
			_ = json.Unmarshal(body, &manifest)
			hub.mu.Lock()
			// A capture sent again gets its first answer, as from a real server.
			known := slices.IndexFunc(hub.manifests, func(m rawsync.Manifest) bool { return m.CaptureID == manifest.CaptureID })
			seq := int64(known + 1)
			if known < 0 {
				hub.manifests = append(hub.manifests, manifest)
				seq = int64(len(hub.manifests))
				hub.genBySource[manifest.SourceKey]++
			}
			gen := hub.genBySource[manifest.SourceKey]
			hub.mu.Unlock()
			manifestID := fmt.Sprintf("%064x", seq*2)
			receipt := fmt.Sprintf("%064x", seq*2+1)
			select {
			case hub.committed <- manifest:
			default:
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprintf(w, `{"manifest_id":%q,"receipt":%q,"generation":%d,"created":%t}`, manifestID, receipt, gen, known < 0)

		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(ts.Close)
	return ts, hub
}

func clearRawSyncEnv(t *testing.T) {
	t.Helper()
	t.Setenv("AGENTSVIEW_RAW_SYNC_URL", "")
	t.Setenv("AGENTSVIEW_RAW_SYNC_DEVICE_ID", "")
	t.Setenv("AGENTSVIEW_RAW_SYNC_CREDENTIAL", "")
	t.Setenv("AGENTSVIEW_RAW_SYNC_HOSTED", "")
}

func writePrivateRawSyncCredential(t *testing.T, dir, secret string) string {
	t.Helper()
	require.NoError(t, os.Chmod(dir, 0o700))
	credPath := filepath.Join(dir, "raw-sync.credential")
	if runtime.GOOS == "windows" {
		f, err := safefileio.CreatePrivateFile(credPath)
		require.NoError(t, err)
		_, err = f.WriteString(secret + "\n")
		require.NoError(t, err)
		require.NoError(t, f.Close())
		return credPath
	}
	require.NoError(t, os.WriteFile(credPath, []byte(secret+"\n"), 0o600))
	return credPath
}

func TestDaemonRawSyncBackoffRecoversFromLockContentionAndCredentialFileFix(t *testing.T) {
	t.Run("recovers after competing checkpoint lock closes", func(t *testing.T) {
		clearRawSyncEnv(t)
		dataDir := t.TempDir()
		credPath := writePrivateRawSyncCredential(t, dataDir, "avdc_lock_secret")
		claudeDir := filepath.Join(t.TempDir(), "claude-projects")
		require.NoError(t, os.MkdirAll(claudeDir, 0o700))

		competing, err := rawcheckpoint.Open(t.Context(), rawSyncCheckpointPath(dataDir))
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
		runner := newDaemonRawSync(cfg, board, nil)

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
		clearRawSyncEnv(t)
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
		runner := newDaemonRawSync(cfg, board, nil)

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
		clearRawSyncEnv(t)
		dataDir := t.TempDir()
		credPath := writePrivateRawSyncCredential(t, dataDir, "avdc_conflict_secret")
		claudeDir := filepath.Join(t.TempDir(), "claude-projects")
		require.NoError(t, os.MkdirAll(claudeDir, 0o700))

		store, err := rawcheckpoint.Open(t.Context(), rawSyncCheckpointPath(dataDir))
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
		runner := newDaemonRawSync(cfg, board, nil)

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
		clearRawSyncEnv(t)
		cfg := config.Config{
			DataDir: t.TempDir(),
			RawSync: config.RawSyncConfig{Upload: true},
		}
		board := rawwatch.NewStatusBoard(true)
		runner := newDaemonRawSync(cfg, board, nil)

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
	clearRawSyncEnv(t)
	dataDir := t.TempDir()
	credPath := writePrivateRawSyncCredential(t, dataDir, "avdc_retry_secret")
	claudeDir := filepath.Join(t.TempDir(), "claude-projects")
	projDir := filepath.Join(claudeDir, "-tmp-retry")
	require.NoError(t, os.MkdirAll(projDir, 0o700))
	require.NoError(t, os.WriteFile(
		filepath.Join(projDir, "sess-retry.jsonl"),
		[]byte(`{"type":"user","uuid":"u1","timestamp":"2026-12-06T10:00:00Z","message":{"role":"user","content":"retry me"}}`+"\n"),
		0o600,
	))

	hubServer, hub := newStubRawSyncHub(t, "dev-retry", "avdc_retry_secret")
	hub.failUploads.Store(true)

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
	runner := newDaemonRawSync(cfg, board, nil)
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
	hub.failUploads.Store(false)
	require.NoError(t, os.WriteFile(
		filepath.Join(projDir, "sess-retry-2.jsonl"),
		[]byte(`{"type":"user","uuid":"u2","timestamp":"2026-12-06T10:01:00Z","message":{"role":"user","content":"recovered"}}`+"\n"),
		0o600,
	))
	require.NoError(t, worker.AuditAll(t.Context()))

	manifest := <-hub.committed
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
		<-hub.committed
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
		drainingRunner := newDaemonRawSync(cfg, board, tracker)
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

func TestDaemonHostedRawCaptureEndToEndAndCleanShutdown(t *testing.T) {
	isolateServeTestHome(t)
	clearRawSyncEnv(t)

	dataDir := t.TempDir()
	t.Setenv("AGENTSVIEW_DATA_DIR", dataDir)
	credPath := writePrivateRawSyncCredential(t, dataDir, "avdc_e2e_secret")

	claudeDir := filepath.Join(t.TempDir(), "claude-projects")
	projDir := filepath.Join(claudeDir, "-tmp-demo")
	require.NoError(t, os.MkdirAll(projDir, 0o700))
	require.NoError(t, os.WriteFile(
		filepath.Join(projDir, "sess-1.jsonl"),
		[]byte(`{"type":"user","uuid":"u1","timestamp":"2026-12-06T10:00:00Z","message":{"role":"user","content":"hello hosted raw"}}`+"\n"),
		0o600,
	))

	hubServer, hub := newStubRawSyncHub(t, "laptop-e2e", "avdc_e2e_secret")
	cfg := config.Config{
		DataDir:                dataDir,
		DBPath:                 filepath.Join(dataDir, "sessions.db"),
		Host:                   "127.0.0.1",
		ArchiveContent:         config.ArchiveContentFull,
		EventsCoalesceInterval: 0,
		AgentDirs:              map[parser.AgentType][]string{parser.AgentClaude: {claudeDir}},
		RawSync: config.RawSyncConfig{
			Hosted:            true,
			Upload:            true,
			Server:            hubServer.URL,
			DeviceID:          "laptop-e2e",
			CredentialFile:    credPath,
			AllowInsecureHTTP: true,
		},
	}

	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- runServe(ctx, cfg, serveOptions{}, 0) }()
	base := "http://127.0.0.1:" + strconv.Itoa(waitForRestartRuntime(t, dataDir).Port)

	manifest := <-hub.committed
	assert.Equal(t, parser.AgentClaude, manifest.Provider)

	var status rawwatch.UploadStatus
	require.Eventually(t, func() bool {
		body := restartGet(t, base+"/api/v1/daemon/raw-sync")
		return json.Unmarshal([]byte(body), &status) == nil &&
			status.Enabled && status.LastAcceptedAt != nil && status.PendingGenerations == 0
	}, 5*time.Second, 20*time.Millisecond)
	assert.Equal(t, rawwatch.StateRunning, status.State)
	assert.Equal(t, "laptop-e2e", status.DeviceID)
	assert.NotNil(t, status.LastCaptureAt)
	assert.False(t, status.Stalled)
	assert.Empty(t, status.LastError)

	lines := rawSyncStatusLines(t.Context(), base, "", true)
	require.NotEmpty(t, lines)
	assert.Contains(t, lines[0], "raw-sync: no queued uploads")

	closedSrv := httptest.NewServer(http.NotFoundHandler())
	closedSrv.Close()
	assert.Empty(t, rawSyncStatusLines(t.Context(), closedSrv.URL, "", false))
	assert.NotEmpty(t, rawSyncStatusLines(t.Context(), closedSrv.URL, "", true))

	_, err := os.Stat(cfg.DBPath)
	require.ErrorIs(t, err, os.ErrNotExist)

	cancel()
	require.NoError(t, <-done)

	reopened, err := rawcheckpoint.Open(t.Context(), rawSyncCheckpointPath(dataDir))
	require.NoError(t, err, "daemon shutdown must release the rawcheckpoint lock")
	require.NoError(t, reopened.Close())
}

func TestDaemonRawSyncFollowsSavedSessionFolders(t *testing.T) {
	const line = `{"type":"user","uuid":"u1","timestamp":"2026-12-06T10:00:00Z","message":{"role":"user","content":"hello"}}` + "\n"
	isolateServeTestHome(t)
	clearRawSyncEnv(t)
	dataDir := t.TempDir()
	t.Setenv("AGENTSVIEW_DATA_DIR", dataDir)
	credPath := writePrivateRawSyncCredential(t, dataDir, "avdc_folders_secret")
	write := func(root, id string) {
		path := filepath.Join(root, "-tmp-project", id+".jsonl")
		require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o700))
		require.NoError(t, os.WriteFile(path, []byte(line), 0o600))
	}
	removed, kept := filepath.Join(t.TempDir(), "projects"), filepath.Join(t.TempDir(), "projects")
	write(removed, "removed-1")
	hubServer, hub := newStubRawSyncHub(t, "laptop-folders", "avdc_folders_secret")
	startup := config.Config{
		DataDir: dataDir, DBPath: filepath.Join(dataDir, "sessions.db"), Host: "127.0.0.1",
		ArchiveContent: config.ArchiveContentFull,
		AgentDirs:      map[parser.AgentType][]string{parser.AgentClaude: {removed}},
		RawSync: config.RawSyncConfig{
			Upload: true, Server: hubServer.URL, DeviceID: "laptop-folders",
			CredentialFile: credPath, AllowInsecureHTTP: true,
		},
	}
	saved := startup
	saved.AgentDirs = map[parser.AgentType][]string{parser.AgentClaude: {kept}}
	base := startRestartServe(t, startup, serveOptions{ReloadConfig: func() (config.Config, error) { return saved, nil }})
	first := <-hub.committed

	write(kept, "kept-1")
	body, err := json.Marshal(map[string]any{"scan_dirs": map[string][]string{"claude": {kept}}})
	require.NoError(t, err)
	restartTestSend(t, http.MethodPut, base+"/api/v1/settings", string(body), "", http.StatusOK)

	// Only a capture that watches the saved folder uploads from a new root.
	for {
		manifest := <-hub.committed
		if manifest.ConfiguredRootID != first.ConfiguredRootID {
			return
		}
	}
}

func TestDaemonRawSyncReloadDropsFoldersAndProviders(t *testing.T) {
	const line = `{"type":"user","uuid":"u1","timestamp":"2026-12-06T10:00:00Z","message":{"role":"user","content":"hello"}}` + "\n"
	clearRawSyncEnv(t)
	dataDir := t.TempDir()
	credPath := writePrivateRawSyncCredential(t, dataDir, "avdc_reload_secret")
	removed, kept := filepath.Join(t.TempDir(), "projects"), filepath.Join(t.TempDir(), "projects")
	write := func(root, id string) {
		dbtest.WriteTestFile(t, filepath.Join(root, "-tmp-project", id+".jsonl"), []byte(line))
	}
	write(removed, "removed-1")
	hubServer, hub := newStubRawSyncHub(t, "laptop-reload", "avdc_reload_secret")
	cfg := config.Config{
		DataDir:   dataDir,
		AgentDirs: map[parser.AgentType][]string{parser.AgentClaude: {removed}},
		RawSync: config.RawSyncConfig{
			Upload: true, Server: hubServer.URL, DeviceID: "laptop-reload",
			CredentialFile: credPath, AllowInsecureHTTP: true,
		},
	}
	board := rawwatch.NewStatusBoard(true)
	runner := newDaemonRawSync(cfg, board, nil)
	runner.Start(t.Context())
	t.Cleanup(runner.Stop)
	first := <-hub.committed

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
	for (<-hub.committed).ConfiguredRootID == first.ConfiguredRootID {
	}

	// A check captures from every folder before it uploads, so the store now
	// knows all sessions that the last one found.
	runner.Stop()
	store, err := rawcheckpoint.Open(t.Context(), rawSyncCheckpointPath(dataDir))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, store.Close()) })
	sources, err := store.ConfiguredRootSources(t.Context(), parser.AgentClaude, first.ConfiguredRootID)
	require.NoError(t, err)
	require.Len(t, sources, 1)
	assert.Equal(t, first.SourceKey, sources[0].SourceKey)
}

func TestDaemonRawSyncNoSyncAndDualMode(t *testing.T) {
	t.Run("no-sync keeps raw capture off and reports state", func(t *testing.T) {
		isolateServeTestHome(t)
		clearRawSyncEnv(t)

		dataDir := t.TempDir()
		t.Setenv("AGENTSVIEW_DATA_DIR", dataDir)
		cfg := config.Config{
			DataDir:                dataDir,
			DBPath:                 filepath.Join(dataDir, "sessions.db"),
			Host:                   "127.0.0.1",
			NoSync:                 true,
			ArchiveContent:         config.ArchiveContentFull,
			EventsCoalesceInterval: 0,
			RawSync: config.RawSyncConfig{
				Upload:   true,
				Server:   "https://hub.example.test",
				DeviceID: "dev-nosync",
			},
		}
		base := startRestartServe(t, cfg, serveOptions{})
		var status rawwatch.UploadStatus
		require.NoError(t, json.Unmarshal([]byte(restartGet(t, base+"/api/v1/daemon/raw-sync")), &status))
		assert.True(t, status.Enabled)
		assert.Equal(t, rawwatch.StateOffNoSync, status.State)
		assert.Contains(t, status.Message, "--no-sync")

		lines := rawSyncStatusLines(t.Context(), base, "", true)
		require.NotEmpty(t, lines)
		assert.Contains(t, lines[0], "raw-sync: off (--no-sync)")
	})

	t.Run("dual mode runs local archive sync and raw capture together", func(t *testing.T) {
		isolateServeTestHome(t)
		clearRawSyncEnv(t)

		dataDir := t.TempDir()
		t.Setenv("AGENTSVIEW_DATA_DIR", dataDir)
		credPath := writePrivateRawSyncCredential(t, dataDir, "avdc_dual_secret")

		claudeDir := filepath.Join(t.TempDir(), "claude-projects")
		projDir := filepath.Join(claudeDir, "-tmp-dual")
		require.NoError(t, os.MkdirAll(projDir, 0o700))
		require.NoError(t, os.WriteFile(
			filepath.Join(projDir, "11111111-1111-1111-1111-111111111111.jsonl"),
			[]byte(`{"type":"user","uuid":"u1","sessionId":"11111111-1111-1111-1111-111111111111","timestamp":"2026-12-06T10:00:00Z","message":{"role":"user","content":"hello dual mode"},"cwd":"/work/dual"}`+"\n"+
				`{"type":"assistant","uuid":"a1","parentUuid":"u1","sessionId":"11111111-1111-1111-1111-111111111111","timestamp":"2026-12-06T10:00:01Z","message":{"role":"assistant","content":"reply dual one"}}`+"\n"),
			0o600,
		))

		hubServer, hub := newStubRawSyncHub(t, "laptop-dual", "avdc_dual_secret")
		cfg := config.Config{
			DataDir:                dataDir,
			DBPath:                 filepath.Join(dataDir, "sessions.db"),
			Host:                   "127.0.0.1",
			ArchiveContent:         config.ArchiveContentFull,
			EventsCoalesceInterval: 0,
			AgentDirs:              map[parser.AgentType][]string{parser.AgentClaude: {claudeDir}},
			RawSync: config.RawSyncConfig{
				Hosted:            false,
				Upload:            true,
				Server:            hubServer.URL,
				DeviceID:          "laptop-dual",
				CredentialFile:    credPath,
				AllowInsecureHTTP: true,
			},
		}

		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan error, 1)
		go func() { done <- runServe(ctx, cfg, serveOptions{}, 0) }()
		stopped := false
		stopServe := func() {
			if stopped {
				return
			}
			stopped = true
			cancel()
			require.NoError(t, <-done)
		}
		t.Cleanup(stopServe)
		base := "http://127.0.0.1:" + strconv.Itoa(waitForRestartRuntime(t, dataDir).Port)

		manifest := <-hub.committed
		assert.Equal(t, parser.AgentClaude, manifest.Provider)

		syncResp, err := restartTestRequest(t, http.MethodPost, base+"/api/v1/sync", "", "")
		require.NoError(t, err)
		require.Equal(t, http.StatusOK, syncResp.StatusCode)
		_, err = io.ReadAll(syncResp.Body)
		require.NoError(t, syncResp.Body.Close())
		require.NoError(t, err)

		require.FileExists(t, cfg.DBPath)
		type sessionListResp struct {
			Sessions []struct {
				ID           string `json:"id"`
				FirstMessage string `json:"first_message"`
			} `json:"sessions"`
		}
		var resp sessionListResp
		require.NoError(t, json.Unmarshal([]byte(restartGet(t, base+"/api/v1/sessions?include_one_shot=true")), &resp))
		require.Len(t, resp.Sessions, 1)
		assert.Equal(t, "hello dual mode", resp.Sessions[0].FirstMessage)
		assert.Contains(t, restartGet(t, base+"/api/v1/sessions/"+resp.Sessions[0].ID+"/messages"), "reply dual one")

		stopServe()
	})
}
