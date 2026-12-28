package main

import (
	"context"
	"encoding/json/v2"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/cli/clitest"
	"go.kenn.io/agentsview/internal/cli/daemonctl"
	"go.kenn.io/agentsview/internal/cli/rawsynccmd"
	"go.kenn.io/agentsview/internal/cli/runtimetest"
	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/rawcheckpoint"
	"go.kenn.io/agentsview/internal/rawwatch"
)

func TestDaemonHostedRawCaptureEndToEndAndCleanShutdown(t *testing.T) {
	runtimetest.IsolateServeTestHome(t)
	clitest.ClearRawSyncEnv(t)

	dataDir := t.TempDir()
	t.Setenv("AGENTSVIEW_DATA_DIR", dataDir)
	credPath := clitest.WritePrivateRawSyncCredential(t, dataDir, "avdc_e2e_secret")

	claudeDir := filepath.Join(t.TempDir(), "claude-projects")
	projDir := filepath.Join(claudeDir, "-tmp-demo")
	require.NoError(t, os.MkdirAll(projDir, 0o700))
	require.NoError(t, os.WriteFile(
		filepath.Join(projDir, "sess-1.jsonl"),
		[]byte(`{"type":"user","uuid":"u1","timestamp":"2026-12-06T10:00:00Z","message":{"role":"user","content":"hello hosted raw"}}`+"\n"),
		0o600,
	))

	hubServer, hub := clitest.NewStubRawSyncHub(t, "laptop-e2e", "avdc_e2e_secret")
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

	manifest := <-hub.Committed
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

	lines := daemonctl.RawSyncStatusLines(t.Context(), base, "", true)
	require.NotEmpty(t, lines)
	assert.Contains(t, lines[0], "raw-sync: no queued uploads")

	closedSrv := httptest.NewServer(http.NotFoundHandler())
	closedSrv.Close()
	assert.Empty(t, daemonctl.RawSyncStatusLines(t.Context(), closedSrv.URL, "", false))
	assert.NotEmpty(t, daemonctl.RawSyncStatusLines(t.Context(), closedSrv.URL, "", true))

	_, err := os.Stat(cfg.DBPath)
	require.ErrorIs(t, err, os.ErrNotExist)

	cancel()
	require.NoError(t, <-done)

	reopened, err := rawcheckpoint.Open(t.Context(), rawsynccmd.RawSyncCheckpointPath(dataDir))
	require.NoError(t, err, "daemon shutdown must release the rawcheckpoint lock")
	require.NoError(t, reopened.Close())
}

func TestDaemonRawSyncFollowsSavedSessionFolders(t *testing.T) {
	const line = `{"type":"user","uuid":"u1","timestamp":"2026-12-06T10:00:00Z","message":{"role":"user","content":"hello"}}` + "\n"
	runtimetest.IsolateServeTestHome(t)
	clitest.ClearRawSyncEnv(t)
	dataDir := t.TempDir()
	t.Setenv("AGENTSVIEW_DATA_DIR", dataDir)
	credPath := clitest.WritePrivateRawSyncCredential(t, dataDir, "avdc_folders_secret")
	write := func(root, id string) {
		path := filepath.Join(root, "-tmp-project", id+".jsonl")
		require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o700))
		require.NoError(t, os.WriteFile(path, []byte(line), 0o600))
	}
	removed, kept := filepath.Join(t.TempDir(), "projects"), filepath.Join(t.TempDir(), "projects")
	write(removed, "removed-1")
	hubServer, hub := clitest.NewStubRawSyncHub(t, "laptop-folders", "avdc_folders_secret")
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
	first := <-hub.Committed

	write(kept, "kept-1")
	body, err := json.Marshal(map[string]any{"scan_dirs": map[string][]string{"claude": {kept}}})
	require.NoError(t, err)
	restartTestSend(t, http.MethodPut, base+"/api/v1/settings", string(body), "", http.StatusOK)

	// Only a capture that watches the saved folder uploads from a new root.
	for {
		manifest := <-hub.Committed
		if manifest.ConfiguredRootID != first.ConfiguredRootID {
			return
		}
	}
}

func TestDaemonRawSyncNoSyncAndDualMode(t *testing.T) {
	t.Run("no-sync keeps raw capture off and reports state", func(t *testing.T) {
		runtimetest.IsolateServeTestHome(t)
		clitest.ClearRawSyncEnv(t)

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

		lines := daemonctl.RawSyncStatusLines(t.Context(), base, "", true)
		require.NotEmpty(t, lines)
		assert.Contains(t, lines[0], "raw-sync: off (--no-sync)")
	})

	t.Run("dual mode runs local archive sync and raw capture together", func(t *testing.T) {
		runtimetest.IsolateServeTestHome(t)
		clitest.ClearRawSyncEnv(t)

		dataDir := t.TempDir()
		t.Setenv("AGENTSVIEW_DATA_DIR", dataDir)
		credPath := clitest.WritePrivateRawSyncCredential(t, dataDir, "avdc_dual_secret")

		claudeDir := filepath.Join(t.TempDir(), "claude-projects")
		projDir := filepath.Join(claudeDir, "-tmp-dual")
		require.NoError(t, os.MkdirAll(projDir, 0o700))
		require.NoError(t, os.WriteFile(
			filepath.Join(projDir, "11111111-1111-1111-1111-111111111111.jsonl"),
			[]byte(`{"type":"user","uuid":"u1","sessionId":"11111111-1111-1111-1111-111111111111","timestamp":"2026-12-06T10:00:00Z","message":{"role":"user","content":"hello dual mode"},"cwd":"/work/dual"}`+"\n"+
				`{"type":"assistant","uuid":"a1","parentUuid":"u1","sessionId":"11111111-1111-1111-1111-111111111111","timestamp":"2026-12-06T10:00:01Z","message":{"role":"assistant","content":"reply dual one"}}`+"\n"),
			0o600,
		))

		hubServer, hub := clitest.NewStubRawSyncHub(t, "laptop-dual", "avdc_dual_secret")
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

		manifest := <-hub.Committed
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
