package main

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/archivedb"
	"go.kenn.io/agentsview/internal/cli/clitest"
	"go.kenn.io/agentsview/internal/cli/daemonctl"
	"go.kenn.io/agentsview/internal/cli/rawsynccmd"
	"go.kenn.io/agentsview/internal/cli/runtimestate"
	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/filewatch"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/rawcheckpoint"
	"go.kenn.io/agentsview/internal/storage"
	syncpkg "go.kenn.io/agentsview/internal/sync"
	"go.kenn.io/agentsview/internal/testjsonl"
	"go.kenn.io/agentsview/internal/testutil"
)

func TestArchiveOnlyRefusesReceivingHostOnRestart(t *testing.T) {
	cfg := clitest.ConfigWithClaudeFixture(t)
	cfg.Host = "127.0.0.1"
	database, err := archivedb.Wrap(db.Open(t.Context(), cfg.DBPath))
	require.NoError(t, err)
	require.NoError(t, database.EnableArchiveOnly(t.Context()))
	require.NoError(t, database.Close())
	clitest.MarkArchiveStale(t, cfg.DBPath)
	data, err := json.Marshal(cfg)
	require.NoError(t, err)
	for range 2 {
		out, err := runRuntimeWarningHelperProcess(t, "serve", "TestServeStaleArchiveHelperProcess",
			[]string{"AGENTSVIEW_STALE_SERVE_CONFIG=" + string(data), "AGENTSVIEW_STALE_SERVE_SOURCES=" + cfg.AgentDirs[parser.AgentClaude][0]}, "listening at")
		require.NoError(t, err, string(out))
		// Read only: a writable open can truncate the WAL while Windows still
		// maps it for the helper process that just exited.
		database, err = archivedb.Wrap(db.OpenReadOnly(t.Context(), cfg.DBPath))
		require.NoError(t, err)
		var count int
		require.NoError(t, database.Reader().QueryRow(t.Context(), "SELECT count(*) FROM sessions").Scan(&count))
		assert.Zero(t, count, "receiver files must not become retired-machine sessions")
		assert.False(t, database.NeedsResync())
		require.NoError(t, database.Close())
	}
	for _, mode := range []string{"startup", "sync", "audit"} {
		var out bytes.Buffer
		err := runSyncWorkerContext(t.Context(), cfg, syncWorkerRequest{Mode: mode}, &out)
		assert.ErrorContains(t, err, "archive-only", mode)
	}
}

func TestRawSyncRejectsUnreadableArchive(t *testing.T) {
	for _, primary := range []string{"directory", "corrupt", "missing-pending", "corrupt-pending"} {
		for _, command := range []string{"watch", "backfill"} {
			t.Run(primary+"/"+command, func(t *testing.T) {
				cfg := clitest.ConfigWithClaudeFixture(t)
				if primary == "directory" {
					require.NoError(t, os.Mkdir(cfg.DBPath, 0o700))
				} else if primary != "missing-pending" {
					require.NoError(t, os.WriteFile(cfg.DBPath, []byte("unreadable archive"), 0o600))
				}
				if strings.HasSuffix(primary, "pending") {
					require.NoError(t, os.WriteFile(filepath.Join(cfg.DataDir, "compact-recovery.json"), []byte("interrupted manifest"), 0o600))
				}
				err := runRawSyncWithoutHostWork(t, cfg, command)
				require.Error(t, err)
				assert.NotErrorIs(t, err, db.ErrArchiveOnly)
			})
		}
	}
}

func TestRawSyncAllowsAbsentArchive(t *testing.T) {
	for _, command := range []string{"watch", "backfill"} {
		t.Run(command, func(t *testing.T) {
			cfg := clitest.ConfigWithClaudeFixture(t)
			t.Setenv("AGENTSVIEW_DATA_DIR", cfg.DataDir)
			t.Setenv("AGENTSVIEW_RAW_SYNC_CREDENTIAL", "test-credential")
			require.NoError(t, os.WriteFile(filepath.Join(cfg.DataDir, "config.toml"), []byte(fmt.Sprintf("[agents.claude]\ndirs = [%q]\n", cfg.AgentDirs[parser.AgentClaude][0])), 0o600))
			store, err := rawcheckpoint.Open(t.Context(), rawsynccmd.RawSyncCheckpointPath(cfg.DataDir))
			require.NoError(t, err)
			require.NoError(t, store.EnsureDevice(t.Context(), "original-device"))
			require.NoError(t, store.Close())
			args := []string{"raw-sync", command, "--server", "http://127.0.0.1:1", "--device-id", "different-device", "--allow-insecure-http"}
			if command == "backfill" {
				args = append(args, "--run-id", "test-run", "--provider", "claude")
			}
			_, err = clitest.ExecuteCommand(newRootCommand(), args...)
			require.ErrorContains(t, err, "device")
		})
	}
}

func runRawSyncWithoutHostWork(t *testing.T, cfg config.Config, command string) error {
	t.Helper()
	t.Setenv("AGENTSVIEW_DATA_DIR", cfg.DataDir)
	t.Setenv("AGENTSVIEW_RAW_SYNC_CREDENTIAL", "test-credential")
	require.NoError(t, os.WriteFile(filepath.Join(cfg.DataDir, "config.toml"), []byte(fmt.Sprintf("[agents.claude]\ndirs = [%q]\n", cfg.AgentDirs[parser.AgentClaude][0])), 0o600))
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		requests.Add(1)
		http.Error(w, "unexpected raw-sync request", http.StatusForbidden)
	}))
	defer server.Close()
	cmd := newRootCommand()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	cmd.SetContext(ctx)
	args := []string{"raw-sync", command, "--server", server.URL, "--device-id", "original-device", "--allow-insecure-http"}
	if command == "backfill" {
		args = append(args, "--run-id", "test-run", "--provider", "claude")
	}
	_, err := clitest.ExecuteCommand(cmd, args...)
	assert.Zero(t, requests.Load())
	assert.NoDirExists(t, filepath.Join(cfg.DataDir, "raw-sync"), "rejection must precede captures and checkpoint writes")
	return err
}

func TestArchiveOnlyRefusesRawSyncWatch(t *testing.T) {
	for _, command := range []string{"watch", "backfill"} {
		t.Run(command, func(t *testing.T) {
			cfg := clitest.ConfigWithClaudeFixture(t)
			database, err := archivedb.Wrap(db.Open(t.Context(), cfg.DBPath))
			require.NoError(t, err)
			require.NoError(t, database.EnableArchiveOnly(t.Context()))
			require.NoError(t, database.Close())
			err = runRawSyncWithoutHostWork(t, cfg, command)
			require.ErrorIs(t, err, db.ErrArchiveOnly)
		})
	}
}

func TestArchiveOnlyConfigOnlyBackgroundStart(t *testing.T) {
	cfg := clitest.ConfigWithClaudeFixture(t)
	cfg.Host, cfg.NoBrowser, cfg.NoSync = "127.0.0.1", true, true
	database, err := archivedb.Wrap(db.Open(t.Context(), cfg.DBPath))
	require.NoError(t, err)
	require.NoError(t, database.EnableArchiveOnly(t.Context()))
	require.NoError(t, database.Close())
	previousStart := daemonctl.StartServeBackgroundProcessForRun
	t.Cleanup(func() { daemonctl.StartServeBackgroundProcessForRun = previousStart })
	// Re-exec the test binary through the real background launcher. The helper
	// runs the real foreground entry point; only executable argument dispatch
	// differs from the release binary.
	daemonctl.StartServeBackgroundProcessForRun = func(ctx context.Context, childCfg config.Config, _ []string) (*exec.Cmd, string, error) {
		data, err := json.Marshal(childCfg)
		require.NoError(t, err)
		t.Setenv("AGENTSVIEW_STALE_SERVE_CONFIG", string(data))
		t.Setenv("AGENTSVIEW_STALE_SERVE_SOURCES", childCfg.AgentDirs[parser.AgentClaude][0])
		// The daemon is killed in cleanup, so its own t.TempDir cleanup never
		// runs. Put its temp files under this test's temp dir.
		testutil.SetTempDirEnv(t, t.TempDir())
		return daemonctl.StartServeBackgroundProcess(ctx, childCfg, []string{"-test.run=^TestServeStaleArchiveHelperProcess$"})
	}
	result, err := daemonctl.StartServeBackground(t.Context(), cfg, []string{"serve"}, daemonctl.ServeReplacementOptions{}, daemonctl.BackgroundLaunchPolicy{ConfigOnly: true})
	require.NoError(t, err)
	require.NotNil(t, result.Runtime)
	// Windows reports the killed daemon's exit before it releases the data
	// directory's files, and the temp directory cannot be removed until then.
	t.Cleanup(func() {
		_ = daemonctl.StopDaemonProcess(result.Runtime.Record, 5*time.Second)
		assert.NoError(t, runtimestate.WaitForStoppedDaemonWriter(context.WithoutCancel(t.Context()), cfg))
	})
	client := &http.Client{Timeout: 5 * time.Second}
	request, err := http.NewRequestWithContext(t.Context(), http.MethodGet, daemonctl.URLFromDaemonRuntime(result.Runtime)+"/api/v1/sessions", nil)
	require.NoError(t, err)
	response, err := client.Do(request)
	require.NoError(t, err)
	require.NoError(t, response.Body.Close())
	assert.Equal(t, http.StatusOK, response.StatusCode)
	require.NoError(t, daemonctl.StopDaemonProcess(result.Runtime.Record, 5*time.Second))
}

// ordinaryImportInputs writes valid exports for archive-only import refusal
// checks. The ChatGPT export includes an image, so a successful import also
// writes an asset.
func ordinaryImportInputs(t *testing.T) map[string]string {
	t.Helper()
	root := t.TempDir()
	claudeAI := filepath.Join(root, "claude-ai", "conversations.json")
	chatGPT := filepath.Join(root, "chatgpt")
	for _, dir := range []string{filepath.Dir(claudeAI), chatGPT} {
		require.NoError(t, os.MkdirAll(dir, 0o700))
	}
	require.NoError(t, os.WriteFile(claudeAI, []byte(`[{"uuid":"archive-import","name":"Import",`+
		`"created_at":"2026-03-01T10:00:00.000000Z","updated_at":"2026-03-01T10:05:00.000000Z",`+
		`"chat_messages":[{"uuid":"m1","text":"Imported","sender":"human",`+
		`"content":[{"type":"text","text":"Imported"}],"created_at":"2026-03-01T10:00:00.000000Z"}]}]`), 0o600))
	for name, data := range testjsonl.ChatGPTImageExport() {
		require.NoError(t, os.WriteFile(filepath.Join(chatGPT, name), []byte(data), 0o600))
	}
	return map[string]string{"claude-ai": claudeAI, "chatgpt": chatGPT}
}

// archiveImportState captures what an import could change: session rows and
// stored asset bytes.
func archiveImportState(t *testing.T, dataDir string) (map[string]string, map[string]string) {
	t.Helper()
	database, err := archivedb.Wrap(db.OpenIsolatedContext(t.Context(), filepath.Join(dataDir, "sessions.db")))
	require.NoError(t, err)
	defer func() { require.NoError(t, database.Close()) }()
	rows, err := database.Reader().Query(t.Context(), "SELECT id, coalesce(first_message,'') FROM sessions ORDER BY id")
	require.NoError(t, err)
	defer rows.Close()
	sessions := map[string]string{}
	for rows.Next() {
		var id, first string
		require.NoError(t, rows.Scan(&id, &first))
		sessions[id] = first
	}
	require.NoError(t, rows.Err())
	assets := map[string]string{}
	entries, err := os.ReadDir(filepath.Join(dataDir, "assets"))
	if !os.IsNotExist(err) {
		require.NoError(t, err)
	}
	for _, entry := range entries {
		data, err := os.ReadFile(filepath.Join(dataDir, "assets", entry.Name()))
		require.NoError(t, err)
		assets[entry.Name()] = string(data)
	}
	return sessions, assets
}

func TestArchiveOnlyRefusesOrdinaryImports(t *testing.T) {
	t.Setenv("AGENTSVIEW_NO_DAEMON", "1")
	inputs := ordinaryImportInputs(t)
	for _, importType := range []string{"chatgpt"} {
		t.Run(importType, func(t *testing.T) {
			preserved := clitest.DataDir(t)
			database, err := archivedb.Wrap(db.Open(t.Context(), filepath.Join(preserved, "sessions.db")))
			require.NoError(t, err)
			first := "preserved history"
			require.NoError(t, database.UpsertSession(t.Context(), db.Session{
				ID: "preserved", Agent: "claude", Project: "project-a", Machine: "retired", FirstMessage: &first,
			}))
			require.NoError(t, database.EnableArchiveOnly(t.Context()))
			require.NoError(t, database.Close())
			require.NoError(t, os.MkdirAll(filepath.Join(preserved, "assets"), 0o700))
			require.NoError(t, os.WriteFile(filepath.Join(preserved, "assets", "existing.png"), []byte("existing"), 0o600))
			beforeSessions, beforeAssets := archiveImportState(t, preserved)

			err = importSessions(t.Context(), ImportConfig{Type: importType, Path: inputs[importType]})
			require.ErrorIs(t, err, db.ErrArchiveOnly)
			afterSessions, afterAssets := archiveImportState(t, preserved)
			assert.Equal(t, beforeSessions, afterSessions, "a preserved archive does not gain or change sessions")
			assert.Equal(t, beforeAssets, afterAssets, "a preserved archive does not gain or change assets")
		})
	}
}

func TestArchiveOnlyRefusesDaemonPushWatch(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "sessions.db")
	database, err := archivedb.Wrap(db.Open(t.Context(), dbPath))
	require.NoError(t, err)
	require.NoError(t, database.EnableArchiveOnly(t.Context()))
	require.NoError(t, database.Close())
	for _, tt := range []struct {
		name string
		run  func(context.Context, daemonArchiveWriteBackend) error
	}{
		{name: "replica", run: func(ctx context.Context, b daemonArchiveWriteBackend) error {
			return b.ReplicaPushWatch(ctx, pgReplica{}, storage.ConfiguredReplica{}, ReplicaPushConfig{}, nil, nil, time.Hour, time.Hour)
		}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			// A watch that starts anyway stops at once instead of running forever.
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			h := newPushWatchOwnerHarness()
			hooks := h.hooks()
			startWatcher := hooks.startWatcher
			hooks.startWatcher = func(
				cfg config.Config, engine *syncpkg.Engine, callback filewatch.WatchCallback,
				options filewatch.WatcherOptions,
			) (func(), func(), []string) {
				cancel()
				return startWatcher(cfg, engine, callback, options)
			}
			err := tt.run(ctx, daemonArchiveWriteBackend{
				appCfg: config.Config{DBPath: dbPath}, watchHooks: hooks,
			})
			require.ErrorIs(t, err, db.ErrArchiveOnly)
			h.mu.Lock()
			defer h.mu.Unlock()
			assert.Empty(t, h.events, "the watch must not collect source roots or push")
			assert.Empty(t, h.attempts)
		})
	}
}
