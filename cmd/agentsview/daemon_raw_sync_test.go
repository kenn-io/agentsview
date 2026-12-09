package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json/v2"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/rawcheckpoint"
	"go.kenn.io/agentsview/internal/rawsync"
	"go.kenn.io/agentsview/internal/rawwatch"
	"go.kenn.io/kit/safefileio"
)

func writePrivateRawSyncCredential(t *testing.T, dir, secret string) string {
	t.Helper()
	require.NoError(t, os.Chmod(dir, 0o700))
	path := filepath.Join(dir, "raw-sync.credential")
	f, err := safefileio.CreatePrivateFile(path)
	require.NoError(t, err)
	_, err = f.WriteString(secret + "\n")
	require.NoError(t, err)
	require.NoError(t, f.Close())
	return path
}

type stubRawSyncUpload struct {
	object rawsync.ObjectRef
	buf    bytes.Buffer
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
			resp, _ := json.Marshal(map[string]any{"missing": missing})
			_, _ = w.Write(resp)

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
				_, _ = up.buf.Write(chunk)
				n = up.buf.Len()
				sum := sha256.Sum256(up.buf.Bytes())
				hub.objects[hex.EncodeToString(sum[:])] = append([]byte(nil), up.buf.Bytes()...)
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
			hub.manifests = append(hub.manifests, manifest)
			seq := int64(len(hub.manifests))
			hub.genBySource[manifest.SourceKey]++
			gen := hub.genBySource[manifest.SourceKey]
			hub.mu.Unlock()
			manifestID := fmt.Sprintf("%064x", seq*2)
			receipt := fmt.Sprintf("%064x", seq*2+1)
			select {
			case hub.committed <- manifest:
			default:
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprintf(w, `{"manifest_id":%q,"receipt":%q,"generation":%d,"created":true}`, manifestID, receipt, gen)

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

func TestDaemonRawSyncBackoffRecoversFromLockContentionAndCredentialFileFix(t *testing.T) {
	t.Run("recovers after competing checkpoint lock closes", func(t *testing.T) {
		clearRawSyncEnv(t)
		dataDir := t.TempDir()
		credPath := writePrivateRawSyncCredential(t, dataDir, "avdc_lock_test")
		claudeDir := filepath.Join(t.TempDir(), "claude-projects")
		projDir := filepath.Join(claudeDir, "-tmp-lock")
		require.NoError(t, os.MkdirAll(projDir, 0o700))
		require.NoError(t, os.WriteFile(
			filepath.Join(projDir, "sess-lock.jsonl"),
			[]byte(`{"type":"user","uuid":"u1","timestamp":"2026-12-06T10:00:00Z","message":{"role":"user","content":"lock test"}}`+"\n"),
			0o600,
		))

		hubServer, hub := newStubRawSyncHub(t, "dev-lock", "avdc_lock_test")
		holder, err := rawcheckpoint.Open(t.Context(), rawSyncCheckpointPath(dataDir))
		require.NoError(t, err)
		holderClosed := false
		t.Cleanup(func() {
			if !holderClosed {
				_ = holder.Close()
			}
		})

		cfg := config.Config{
			DataDir:   dataDir,
			AgentDirs: map[parser.AgentType][]string{parser.AgentClaude: {claudeDir}},
			RawSync: config.RawSyncConfig{
				Upload:            true,
				Server:            hubServer.URL,
				DeviceID:          "dev-lock",
				CredentialFile:    credPath,
				AllowInsecureHTTP: true,
			},
		}
		board := rawwatch.NewStatusBoard(true)
		runner := newDaemonRawSync(cfg, board, daemonRawSyncOptions{
			Debounce:            time.Second,
			AuditInterval:       15 * time.Minute,
			RetryInterval:       time.Second,
			SetupInitialBackoff: time.Second,
			SetupMaxBackoff:     time.Second,
		})
		runner.Start(t.Context())
		t.Cleanup(runner.Stop)

		require.Eventually(t, func() bool {
			snap := board.Snapshot()
			return snap.State == rawwatch.StateError &&
				snap.LastError == "checkpoint or spool is already in use"
		}, 10*time.Second, 20*time.Millisecond)

		require.NoError(t, holder.Close())
		holderClosed = true

		select {
		case manifest := <-hub.committed:
			assert.Equal(t, "claude", string(manifest.Provider))
		case <-time.After(15 * time.Second):
			require.FailNowf(t, "daemon did not recover after lock release", "status=%+v", board.Snapshot())
		}

		require.Eventually(t, func() bool {
			snap := board.Snapshot()
			return snap.State == rawwatch.StateRunning && snap.LastError == "" && snap.LastAcceptedAt != nil
		}, 10*time.Second, 20*time.Millisecond)

		runner.Stop()
		reopened, err := rawcheckpoint.Open(t.Context(), rawSyncCheckpointPath(dataDir))
		require.NoError(t, err, "stopping daemonRawSync must release checkpoint lock")
		require.NoError(t, reopened.Close())
	})

	t.Run("bad credential file hides path and recovers once created", func(t *testing.T) {
		clearRawSyncEnv(t)
		dataDir := t.TempDir()
		require.NoError(t, os.Chmod(dataDir, 0o700))
		credPath := filepath.Join(dataDir, "missing-secret-path.credential")
		claudeDir := filepath.Join(t.TempDir(), "claude-projects")
		require.NoError(t, os.MkdirAll(claudeDir, 0o700))

		hubServer, _ := newStubRawSyncHub(t, "dev-cred", "avdc_recovered_secret")
		cfg := config.Config{
			DataDir:   dataDir,
			AgentDirs: map[parser.AgentType][]string{parser.AgentClaude: {claudeDir}},
			RawSync: config.RawSyncConfig{
				Upload:            true,
				Server:            hubServer.URL,
				DeviceID:          "dev-cred",
				CredentialFile:    credPath,
				AllowInsecureHTTP: true,
			},
		}
		board := rawwatch.NewStatusBoard(true)
		runner := newDaemonRawSync(cfg, board, daemonRawSyncOptions{
			SetupInitialBackoff: time.Second,
			SetupMaxBackoff:     time.Second,
		})
		runner.Start(t.Context())
		t.Cleanup(runner.Stop)

		require.Eventually(t, func() bool {
			return board.Snapshot().State == rawwatch.StateRetrying
		}, 10*time.Second, 20*time.Millisecond)

		snap := board.Snapshot()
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

		require.Eventually(t, func() bool {
			snap := board.Snapshot()
			return snap.State == rawwatch.StateRunning && snap.LastError == ""
		}, 10*time.Second, 20*time.Millisecond)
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
		runner := newDaemonRawSync(cfg, board, daemonRawSyncOptions{})
		runner.Start(t.Context())
		t.Cleanup(runner.Stop)

		select {
		case <-runner.done:
		case <-time.After(10 * time.Second):
			require.FailNow(t, "permanent destination mismatch must exit supervisor without spinning")
		}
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
		runner := newDaemonRawSync(cfg, board, daemonRawSyncOptions{})
		runner.Start(t.Context())
		t.Cleanup(runner.Stop)

		select {
		case <-runner.done:
		case <-time.After(10 * time.Second):
			require.FailNow(t, "static config error must exit supervisor without spinning")
		}
		snap := board.Snapshot()
		assert.Equal(t, rawwatch.StateConfigError, snap.State)
		assert.Equal(t, "[raw_sync] server is required", snap.LastError)
		lines := rawwatch.StatusLines(snap)
		require.NotEmpty(t, lines)
		assert.Contains(t, lines[0], "uploads disabled; fix config and restart daemon")
	})
}

func TestDaemonRawSyncUploadFailureSurfacesReasonAndClearsOnRecovery(t *testing.T) {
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
		DataDir:   dataDir,
		AgentDirs: map[parser.AgentType][]string{parser.AgentClaude: {claudeDir}},
		RawSync: config.RawSyncConfig{
			Upload:            true,
			Server:            hubServer.URL,
			DeviceID:          "dev-retry",
			CredentialFile:    credPath,
			AllowInsecureHTTP: true,
		},
	}
	board := rawwatch.NewStatusBoard(true)
	runner := newDaemonRawSync(cfg, board, daemonRawSyncOptions{
		Debounce:      time.Second,
		AuditInterval: 15 * time.Minute,
		RetryInterval: time.Second,
	})
	runner.Start(t.Context())
	t.Cleanup(runner.Stop)

	require.Eventually(t, func() bool {
		snap := board.Snapshot()
		return snap.State == rawwatch.StateRetrying &&
			snap.LastError == "HTTP 503 (internal_error)" &&
			snap.PendingGenerations == 1
	}, 10*time.Second, 20*time.Millisecond)

	hub.failUploads.Store(false)
	// Write a second session file so the watcher uploads an unblocked
	// generation immediately while the first generation waits on its durable
	// retry fence; the accepted upload must clear LastError.
	require.NoError(t, os.WriteFile(
		filepath.Join(projDir, "sess-retry-2.jsonl"),
		[]byte(`{"type":"user","uuid":"u2","timestamp":"2026-12-06T10:01:00Z","message":{"role":"user","content":"recover now"}}`+"\n"),
		0o600,
	))
	select {
	case manifest := <-hub.committed:
		assert.Equal(t, "claude", string(manifest.Provider))
	case <-time.After(15 * time.Second):
		require.FailNowf(t, "upload did not recover after hub returned healthy", "status=%+v", board.Snapshot())
	}

	require.Eventually(t, func() bool {
		snap := board.Snapshot()
		return snap.LastError == "" && snap.LastAcceptedAt != nil
	}, 10*time.Second, 20*time.Millisecond)
}

func TestDaemonRawSyncCaptureErrorPersistsAcrossEmptyUploadRetryUntilAuditRecovers(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("chmod 0000 does not block owner reads on Windows")
	}
	if os.Geteuid() == 0 {
		t.Skip("root bypasses file permission restrictions")
	}

	clearRawSyncEnv(t)
	dataDir := t.TempDir()
	credPath := writePrivateRawSyncCredential(t, dataDir, "avdc_cap_err_secret")
	claudeDir := filepath.Join(t.TempDir(), "claude-projects")
	projDir := filepath.Join(claudeDir, "-tmp-cap-err")
	require.NoError(t, os.MkdirAll(projDir, 0o700))

	unreadable := filepath.Join(projDir, "sess-unreadable.jsonl")
	require.NoError(t, os.WriteFile(
		unreadable,
		[]byte(`{"type":"user","uuid":"u1","timestamp":"2026-12-06T10:00:00Z","message":{"role":"user","content":"blocked"}}`+"\n"),
		0o000,
	))
	t.Cleanup(func() { _ = os.Chmod(unreadable, 0o600) })

	hubServer, hub := newStubRawSyncHub(t, "dev-cap-err", "avdc_cap_err_secret")
	cfg := config.Config{
		DataDir:   dataDir,
		AgentDirs: map[parser.AgentType][]string{parser.AgentClaude: {claudeDir}},
		RawSync: config.RawSyncConfig{
			Upload:            true,
			Server:            hubServer.URL,
			DeviceID:          "dev-cap-err",
			CredentialFile:    credPath,
			AllowInsecureHTTP: true,
		},
	}
	board := rawwatch.NewStatusBoard(true)
	runner := newDaemonRawSync(cfg, board, daemonRawSyncOptions{
		Debounce:      time.Second,
		AuditInterval: 2 * time.Second,
		RetryInterval: time.Second,
	})
	runner.Start(t.Context())
	t.Cleanup(runner.Stop)

	require.Eventually(t, func() bool {
		snap := board.Snapshot()
		return snap.State == rawwatch.StateError && snap.LastError == "permission denied"
	}, 10*time.Second, 20*time.Millisecond)

	// Wait through a full retry tick (>1s) so an empty upload retry runs and
	// verify it does not clear the capture error.
	assert.Never(t, func() bool {
		snap := board.Snapshot()
		return snap.State != rawwatch.StateError || snap.LastError != "permission denied"
	}, 1200*time.Millisecond, 50*time.Millisecond)

	// Restore permissions; the next periodic audit captures, uploads, and clears the error.
	require.NoError(t, os.Chmod(unreadable, 0o600))
	select {
	case manifest := <-hub.committed:
		assert.Equal(t, "claude", string(manifest.Provider))
	case <-time.After(15 * time.Second):
		require.FailNowf(t, "audit did not recover after permissions restored", "status=%+v", board.Snapshot())
	}

	require.Eventually(t, func() bool {
		snap := board.Snapshot()
		return snap.State == rawwatch.StateRunning && snap.LastError == "" && snap.LastAcceptedAt != nil
	}, 10*time.Second, 20*time.Millisecond)
}

func TestDaemonRawSyncCaptureErrorPersistsAcrossBoundedPartialAuditPasses(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("chmod 0000 does not block owner reads on Windows")
	}
	if os.Geteuid() == 0 {
		t.Skip("root bypasses file permission restrictions")
	}

	clearRawSyncEnv(t)
	dataDir := t.TempDir()
	credPath := writePrivateRawSyncCredential(t, dataDir, "avdc_partial_audit_secret")
	claudeDir := filepath.Join(t.TempDir(), "claude-projects")
	projDir := filepath.Join(claudeDir, "-tmp-partial-audit")
	require.NoError(t, os.MkdirAll(projDir, 0o700))

	for i, name := range []string{"01-ok.jsonl", "02-ok.jsonl", "03-ok.jsonl"} {
		require.NoError(t, os.WriteFile(
			filepath.Join(projDir, name),
			[]byte(fmt.Sprintf(`{"type":"user","uuid":"u%d","timestamp":"2026-12-06T10:00:0%dZ","message":{"role":"user","content":"ok"}}`+"\n", i+1, i)),
			0o600,
		))
	}
	unreadable := filepath.Join(projDir, "04-unreadable.jsonl")
	require.NoError(t, os.WriteFile(
		unreadable,
		[]byte(`{"type":"user","uuid":"u4","timestamp":"2026-12-06T10:00:04Z","message":{"role":"user","content":"blocked"}}`+"\n"),
		0o000,
	))
	t.Cleanup(func() { _ = os.Chmod(unreadable, 0o600) })

	hubServer, hub := newStubRawSyncHub(t, "dev-partial-audit", "avdc_partial_audit_secret")
	cfg := config.Config{
		DataDir:   dataDir,
		AgentDirs: map[parser.AgentType][]string{parser.AgentClaude: {claudeDir}},
		RawSync: config.RawSyncConfig{
			Upload:            true,
			Server:            hubServer.URL,
			DeviceID:          "dev-partial-audit",
			CredentialFile:    credPath,
			AllowInsecureHTTP: true,
		},
	}
	board := rawwatch.NewStatusBoard(true)
	runner := newDaemonRawSync(cfg, board, daemonRawSyncOptions{
		Debounce:      time.Second,
		AuditInterval: 100 * time.Millisecond,
		RetryInterval: 100 * time.Millisecond,
		AuditLimit:    1,
	})
	runner.Start(t.Context())
	t.Cleanup(runner.Stop)

	require.Eventually(t, func() bool {
		snap := board.Snapshot()
		return snap.State == rawwatch.StateError && snap.LastError == "permission denied"
	}, 10*time.Second, 20*time.Millisecond)

	// Multiple subsequent bounded audit ticks restart at 01-ok.jsonl and
	// succeed partially without reaching 04-unreadable.jsonl; none of them
	// may clear the capture error.
	assert.Never(t, func() bool {
		snap := board.Snapshot()
		return snap.State != rawwatch.StateError || snap.LastError != "permission denied"
	}, 600*time.Millisecond, 20*time.Millisecond)

	// Restore permissions; once a full bounded audit pass finishes cleanly,
	// all 4 sources are uploaded and the error clears.
	require.NoError(t, os.Chmod(unreadable, 0o600))
	require.Eventually(t, func() bool {
		snap := board.Snapshot()
		return snap.State == rawwatch.StateRunning && snap.LastError == "" && snap.LastAcceptedAt != nil
	}, 15*time.Second, 20*time.Millisecond)
	hub.mu.Lock()
	committedCount := len(hub.manifests)
	hub.mu.Unlock()
	assert.Equal(t, 4, committedCount)
}

func TestDaemonRawSyncWatcherCaptureErrorPersistsAcrossUnrelatedHealthyBatch(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("chmod 0000 does not block owner reads on Windows")
	}
	if os.Geteuid() == 0 {
		t.Skip("root bypasses file permission restrictions")
	}

	clearRawSyncEnv(t)
	dataDir := t.TempDir()
	credPath := writePrivateRawSyncCredential(t, dataDir, "avdc_watch_cap_err_secret")
	claudeDir := filepath.Join(t.TempDir(), "claude-projects")
	projDir := filepath.Join(claudeDir, "-tmp-watch-cap-err")
	require.NoError(t, os.MkdirAll(projDir, 0o700))

	healthy := filepath.Join(projDir, "01-ok.jsonl")
	require.NoError(t, os.WriteFile(
		healthy,
		[]byte(`{"type":"user","uuid":"u1","timestamp":"2026-12-06T10:00:00Z","message":{"role":"user","content":"initial"}}`+"\n"),
		0o600,
	))

	hubServer, hub := newStubRawSyncHub(t, "dev-watch-cap-err", "avdc_watch_cap_err_secret")
	cfg := config.Config{
		DataDir:   dataDir,
		AgentDirs: map[parser.AgentType][]string{parser.AgentClaude: {claudeDir}},
		RawSync: config.RawSyncConfig{
			Upload:            true,
			Server:            hubServer.URL,
			DeviceID:          "dev-watch-cap-err",
			CredentialFile:    credPath,
			AllowInsecureHTTP: true,
		},
	}
	board := rawwatch.NewStatusBoard(true)
	runner := newDaemonRawSync(cfg, board, daemonRawSyncOptions{
		Debounce:      50 * time.Millisecond,
		AuditInterval: time.Hour,
		RetryInterval: 100 * time.Millisecond,
		AuditLimit:    16,
	})
	runner.Start(t.Context())
	t.Cleanup(runner.Stop)

	select {
	case <-hub.committed:
	case <-time.After(10 * time.Second):
		require.FailNowf(t, "initial healthy transcript did not upload", "status=%+v", board.Snapshot())
	}
	require.Eventually(t, func() bool {
		snap := board.Snapshot()
		return snap.State == rawwatch.StateRunning && snap.LastError == "" && snap.PendingGenerations == 0
	}, 10*time.Second, 20*time.Millisecond)

	// Create an unreadable transcript after startup while periodic audits are
	// paused so only watcher dispatch can surface the capture error.
	unreadable := filepath.Join(projDir, "02-unreadable.jsonl")
	require.NoError(t, os.WriteFile(
		unreadable,
		[]byte(`{"type":"user","uuid":"u2","timestamp":"2026-12-06T10:00:01Z","message":{"role":"user","content":"blocked"}}`+"\n"),
		0o000,
	))
	t.Cleanup(func() { _ = os.Chmod(unreadable, 0o600) })

	require.Eventually(t, func() bool {
		snap := board.Snapshot()
		return snap.State == rawwatch.StateError && snap.LastError == "permission denied"
	}, 10*time.Second, 20*time.Millisecond)

	// Appending to the unrelated healthy transcript uploads generation 2 via
	// the watcher/drain path with no periodic audit running; it must NOT clear
	// the capture error.
	f, err := os.OpenFile(healthy, os.O_APPEND|os.O_WRONLY, 0o600)
	require.NoError(t, err)
	_, err = f.WriteString(`{"type":"user","uuid":"u3","timestamp":"2026-12-06T10:00:02Z","message":{"role":"user","content":"unrelated update"}}` + "\n")
	require.NoError(t, err)
	require.NoError(t, f.Close())

	select {
	case manifest := <-hub.committed:
		assert.Contains(t, manifest.SourceKey, "01-ok.jsonl")
		hub.mu.Lock()
		gen := hub.genBySource[manifest.SourceKey]
		hub.mu.Unlock()
		assert.Equal(t, int64(2), gen)
	case <-time.After(10 * time.Second):
		require.FailNowf(t, "unrelated healthy update did not upload", "status=%+v", board.Snapshot())
	}
	require.Eventually(t, func() bool {
		snap := board.Snapshot()
		return snap.PendingGenerations == 0 && snap.State == rawwatch.StateError && snap.LastError == "permission denied"
	}, 5*time.Second, 20*time.Millisecond)
	assert.Never(t, func() bool {
		snap := board.Snapshot()
		return snap.State == rawwatch.StateRunning || snap.LastError != "permission denied"
	}, 400*time.Millisecond, 20*time.Millisecond)
}

func TestDaemonRawSyncIncompleteScanSurfacesWarningWhileOtherProvidersUpload(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("chmod 0000 does not block owner directory reads on Windows")
	}
	if os.Geteuid() == 0 {
		t.Skip("root bypasses directory permission restrictions")
	}

	clearRawSyncEnv(t)
	dataDir := t.TempDir()
	credPath := writePrivateRawSyncCredential(t, dataDir, "avdc_incomplete_scan_secret")

	claudeDir := filepath.Join(t.TempDir(), "claude-projects")
	okProj := filepath.Join(claudeDir, "-tmp-ok")
	blockedProj := filepath.Join(claudeDir, "-tmp-blocked-dir")
	require.NoError(t, os.MkdirAll(okProj, 0o700))
	require.NoError(t, os.MkdirAll(blockedProj, 0o700))
	require.NoError(t, os.WriteFile(
		filepath.Join(okProj, "sess-ok.jsonl"),
		[]byte(`{"type":"user","uuid":"u1","timestamp":"2026-12-06T10:00:00Z","message":{"role":"user","content":"sibling ok"}}`+"\n"),
		0o600,
	))
	require.NoError(t, os.Chmod(blockedProj, 0o000))
	t.Cleanup(func() { _ = os.Chmod(blockedProj, 0o700) })

	codexDir := filepath.Join(t.TempDir(), "codex-sessions")
	codexDay := filepath.Join(codexDir, "2026", "12", "06")
	require.NoError(t, os.MkdirAll(codexDay, 0o700))
	codexFile := filepath.Join(codexDay, "rollout-2026-12-06T10-00-00-01950000-0000-7000-8000-000000000001.jsonl")
	require.NoError(t, os.WriteFile(
		codexFile,
		[]byte(`{"timestamp":"2026-12-06T10:00:00Z","type":"session_meta","payload":{"id":"01950000-0000-7000-8000-000000000001"}}`+"\n"),
		0o600,
	))

	hubServer, hub := newStubRawSyncHub(t, "dev-incomplete", "avdc_incomplete_scan_secret")
	cfg := config.Config{
		DataDir: dataDir,
		AgentDirs: map[parser.AgentType][]string{
			parser.AgentClaude: {claudeDir},
			parser.AgentCodex:  {codexDir},
		},
		RawSync: config.RawSyncConfig{
			Upload:            true,
			Server:            hubServer.URL,
			DeviceID:          "dev-incomplete",
			CredentialFile:    credPath,
			AllowInsecureHTTP: true,
		},
	}
	board := rawwatch.NewStatusBoard(true)
	runner := newDaemonRawSync(cfg, board, daemonRawSyncOptions{
		Debounce:      50 * time.Millisecond,
		AuditInterval: 200 * time.Millisecond,
		RetryInterval: 100 * time.Millisecond,
		AuditLimit:    16,
	})
	runner.Start(t.Context())
	t.Cleanup(runner.Stop)

	// Both Claude's healthy sibling and Codex upload even though Claude's
	// discovery pass finished incomplete due to blockedProj.
	seenProviders := make(map[parser.AgentType]bool)
	for len(seenProviders) < 2 {
		select {
		case manifest := <-hub.committed:
			seenProviders[manifest.Provider] = true
		case <-time.After(10 * time.Second):
			require.FailNowf(t, "sibling and other provider did not upload", "seen=%v status=%+v", seenProviders, board.Snapshot())
		}
	}
	assert.True(t, seenProviders[parser.AgentClaude])
	assert.True(t, seenProviders[parser.AgentCodex])

	// The incomplete-scan warning must surface path-free on the status board
	// and persist even when another provider uploads cleanly.
	require.Eventually(t, func() bool {
		snap := board.Snapshot()
		return snap.State == rawwatch.StateError && snap.LastError == "permission denied"
	}, 10*time.Second, 20*time.Millisecond)
	assert.NotContains(t, board.Snapshot().LastError, blockedProj)

	f, err := os.OpenFile(codexFile, os.O_APPEND|os.O_WRONLY, 0o600)
	require.NoError(t, err)
	_, err = f.WriteString(`{"timestamp":"2026-12-06T10:01:00Z","type":"event_msg","payload":{"type":"user_message","message":"still uploading"}}` + "\n")
	require.NoError(t, err)
	require.NoError(t, f.Close())
	select {
	case manifest := <-hub.committed:
		assert.Equal(t, parser.AgentCodex, manifest.Provider)
	case <-time.After(10 * time.Second):
		require.FailNowf(t, "codex update did not upload while claude scan was incomplete", "status=%+v", board.Snapshot())
	}
	require.Eventually(t, func() bool {
		snap := board.Snapshot()
		return snap.PendingGenerations == 0 && snap.State == rawwatch.StateError && snap.LastError == "permission denied"
	}, 5*time.Second, 20*time.Millisecond)

	// Restoring directory permissions lets Claude's next audit finish cleanly
	// and clear the warning.
	require.NoError(t, os.Chmod(blockedProj, 0o700))
	require.Eventually(t, func() bool {
		snap := board.Snapshot()
		return snap.State == rawwatch.StateRunning && snap.LastError == ""
	}, 10*time.Second, 20*time.Millisecond)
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
		AgentDirs: map[parser.AgentType][]string{
			parser.AgentClaude: {claudeDir},
		},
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

	select {
	case manifest := <-hub.committed:
		assert.Equal(t, "claude", string(manifest.Provider))
	case <-time.After(10 * time.Second):
		debugLog, _ := os.ReadFile(filepath.Join(dataDir, "debug.log"))
		require.FailNowf(t, "timed out waiting for daemon raw capture to commit manifest",
			"status=%s\ndebug.log=%s", restartGet(t, base+"/api/v1/daemon/raw-sync"), string(debugLog))
	}

	var status rawwatch.UploadStatus
	require.Eventually(t, func() bool {
		body := restartGet(t, base+"/api/v1/daemon/raw-sync")
		if err := json.Unmarshal([]byte(body), &status); err != nil {
			return false
		}
		return status.Enabled && status.LastAcceptedAt != nil && status.PendingGenerations == 0
	}, 10*time.Second, 50*time.Millisecond)
	assert.Equal(t, rawwatch.StateRunning, status.State)
	assert.Equal(t, "laptop-e2e", status.DeviceID)
	assert.NotNil(t, status.LastCaptureAt)
	assert.NotNil(t, status.LastAcceptedAt)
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
	select {
	case serveErr := <-done:
		require.NoError(t, serveErr)
	case <-time.After(30 * time.Second):
		require.FailNow(t, "daemon did not shut down cleanly")
	}

	reopened, err := rawcheckpoint.Open(t.Context(), rawSyncCheckpointPath(dataDir))
	require.NoError(t, err, "daemon shutdown must release the rawcheckpoint lock")
	require.NoError(t, reopened.Close())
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
		body := restartGet(t, base+"/api/v1/daemon/raw-sync")
		var status rawwatch.UploadStatus
		require.NoError(t, json.Unmarshal([]byte(body), &status))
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
			AgentDirs: map[parser.AgentType][]string{
				parser.AgentClaude: {claudeDir},
			},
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
		base := "http://127.0.0.1:" + strconv.Itoa(waitForRestartRuntime(t, dataDir).Port)

		select {
		case manifest := <-hub.committed:
			assert.Equal(t, "claude", string(manifest.Provider))
		case <-time.After(15 * time.Second):
			debugLog, _ := os.ReadFile(filepath.Join(dataDir, "debug.log"))
			require.FailNowf(t, "timed out waiting for dual-mode raw capture commit",
				"status=%s\ndebug.log=%s", restartGet(t, base+"/api/v1/daemon/raw-sync"), string(debugLog))
		}

		require.NoError(t, os.WriteFile(
			filepath.Join(projDir, "22222222-2222-2222-2222-222222222222.jsonl"),
			[]byte(`{"type":"user","uuid":"u2","sessionId":"22222222-2222-2222-2222-222222222222","timestamp":"2026-12-06T10:05:00Z","message":{"role":"user","content":"second dual session"},"cwd":"/work/dual"}`+"\n"+
				`{"type":"assistant","uuid":"a2","parentUuid":"u2","sessionId":"22222222-2222-2222-2222-222222222222","timestamp":"2026-12-06T10:05:01Z","message":{"role":"assistant","content":"reply dual two"}}`+"\n"),
			0o600,
		))
		select {
		case manifest := <-hub.committed:
			assert.Equal(t, "claude", string(manifest.Provider))
		case <-time.After(15 * time.Second):
			debugLog, _ := os.ReadFile(filepath.Join(dataDir, "debug.log"))
			require.FailNowf(t, "timed out waiting for live raw-capture commit of new file",
				"status=%s\ndebug.log=%s", restartGet(t, base+"/api/v1/daemon/raw-sync"), string(debugLog))
		}

		require.FileExists(t, cfg.DBPath)
		type sessionListResp struct {
			Sessions []struct {
				ID           string `json:"id"`
				FirstMessage string `json:"first_message"`
			} `json:"sessions"`
		}
		var lastSessionsBody string
		var firstID, secondID string
		if !assert.Eventually(t, func() bool {
			lastSessionsBody = restartGet(t, base+"/api/v1/sessions?include_one_shot=true")
			var resp sessionListResp
			if err := json.Unmarshal([]byte(lastSessionsBody), &resp); err != nil {
				return false
			}
			firstID, secondID = "", ""
			for _, s := range resp.Sessions {
				switch s.FirstMessage {
				case "hello dual mode":
					firstID = s.ID
				case "second dual session":
					secondID = s.ID
				}
			}
			return firstID != "" && secondID != ""
		}, 15*time.Second, 50*time.Millisecond) {
			debugLog, _ := os.ReadFile(filepath.Join(dataDir, "debug.log"))
			require.FailNowf(t, "both fixture sessions must be synced into local SQLite archive",
				"sessions=%s\ndebug.log=%s", lastSessionsBody, string(debugLog))
		}
		assert.Contains(t, restartGet(t, base+"/api/v1/sessions/"+firstID+"/messages"), "reply dual one")
		assert.Contains(t, restartGet(t, base+"/api/v1/sessions/"+secondID+"/messages"), "reply dual two")

		cancel()
		select {
		case serveErr := <-done:
			require.NoError(t, serveErr)
		case <-time.After(30 * time.Second):
			require.FailNow(t, "dual-mode daemon did not shut down cleanly")
		}
	})
}
