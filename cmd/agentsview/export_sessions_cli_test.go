package main

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"go.kenn.io/agentsview/internal/archivedb"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/cli"
	"go.kenn.io/agentsview/internal/cli/clitest"
	"go.kenn.io/agentsview/internal/cli/daemontest"
	"go.kenn.io/agentsview/internal/cli/exportcmd"
	"go.kenn.io/agentsview/internal/cli/runtimestate"
	"go.kenn.io/agentsview/internal/cli/runtimetest"
	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/parser"
	agentsync "go.kenn.io/agentsview/internal/sync"
	"go.kenn.io/agentsview/internal/testjsonl"
)

func TestExportSessionsCursorResetMainHelperProcess(t *testing.T) {
	if os.Getenv("AGENTSVIEW_EXPORT_SESSIONS_MAIN_HELPER") != "1" {
		return
	}
	for i, arg := range os.Args {
		if arg == "--" {
			os.Args = append([]string{"agentsview"}, os.Args[i+1:]...)
			main()
			return
		}
	}
	require.FailNow(t, "missing helper args")
}

func TestExportDaemonHelper(t *testing.T) {
	t.Parallel()
	if os.Getenv("AGENTSVIEW_EXPORT_HELPER") != "1" {
		return
	}
	dir := os.Getenv("AGENTSVIEW_DATA_DIR")
	cfg := config.Config{Host: "127.0.0.1", Port: 0, DataDir: dir, DBPath: filepath.Join(dir, "sessions.db"), NoSync: true}
	runServe(t.Context(), cfg, serveOptions{}, 0)
}

func TestExportSessionsSyncedStartFolders(t *testing.T) {
	runtimetest.IsolateServeTestHome(t)
	cfg := clitest.ConfigWithClaudeFixture(t)
	t.Setenv("AGENTSVIEW_DATA_DIR", cfg.DataDir)
	require.NoError(t, os.WriteFile(filepath.Join(cfg.DataDir, "telemetry-install-id"), []byte(cfg.InstallationID), 0o600))
	folders := map[string]string{"folder-a": "/work/a/Desktop", "folder-b": "/work/b/Desktop"}
	for id, folder := range folders {
		content := testjsonl.NewSessionBuilder().
			AddClaudeUser("2026-01-02T00:00:00Z", "hello", folder).
			AddClaudeAssistant("2026-01-02T00:00:01Z", "reply").
			AddClaudeUser("2026-01-02T00:00:02Z", "follow up").String()
		path := filepath.Join(cfg.AgentDirs[parser.AgentClaude][0], "-home-proj0", id+".jsonl")
		require.NoError(t, os.WriteFile(path, []byte(content), 0o644))
	}
	var out bytes.Buffer
	require.NoError(t, runSyncWorkerContext(t.Context(), cfg, syncWorkerRequest{Mode: "startup"}, &out))
	stdout, _, err := clitest.ExecuteExportSessionsCommand(newRootCommand(), "export", "sessions", "--start-folders", "--all")
	require.NoError(t, err)
	var got []string
	for _, row := range clitest.DecodeExportSessionsDocument(t, stdout).Sessions {
		if row.StartFolder != "" {
			got = append(got, row.StartFolder)
		}
	}
	assert.ElementsMatch(t, []string{folders["folder-a"], folders["folder-b"]}, got)
}

func TestExportSessionsCursorResetMainStderrIsOnlyStructuredJSON(t *testing.T) {
	dataDir := clitest.DataDir(t)
	clitest.SeedExportSessionsArchiveAt(t, filepath.Join(dataDir, "sessions.db"))

	cmd := exec.CommandContext(t.Context(),
		os.Args[0],
		"-test.run=^TestExportSessionsCursorResetMainHelperProcess$",
		"--",
		"export", "sessions", "--cursor", "not-a-cursor",
	)
	cmd.Env = append(os.Environ(),
		"AGENTSVIEW_EXPORT_SESSIONS_MAIN_HELPER=1",
		"AGENTSVIEW_DATA_DIR="+dataDir,
	)
	stdout, err := cmd.Output()
	require.Error(t, err, "cursor reset should exit non-zero")
	assert.Empty(t, stdout)

	var exitErr *exec.ExitError
	require.ErrorAs(t, err, &exitErr)
	assert.Equal(t, cli.SessionExportCursorResetExitCode, exitErr.ExitCode())
	stderr := string(exitErr.Stderr)
	assert.NotContains(t, stderr, "fatal:")

	var got clitest.ExportSessionsDocument
	require.NoError(t, json.Unmarshal([]byte(stderr), &got))
	assert.Equal(t, "cursor_reset", got.Error)
	assert.Equal(t, "session export cursor is no longer valid; restart the export",
		got.Message,
	)
	assert.NotEmpty(t, got.DatabaseID)
}

func TestExportSessionsMainPrintsValidationHintForInvalidFormat(t *testing.T) {
	dataDir := clitest.DataDir(t)
	clitest.SeedExportSessionsArchiveAt(t, filepath.Join(dataDir, "sessions.db"))

	cmd := exec.CommandContext(t.Context(),
		os.Args[0],
		"-test.run=^TestExportSessionsCursorResetMainHelperProcess$",
		"--",
		"export", "sessions", "--format", "xml",
	)
	cmd.Env = append(os.Environ(),
		"AGENTSVIEW_EXPORT_SESSIONS_MAIN_HELPER=1",
		"AGENTSVIEW_DATA_DIR="+dataDir,
	)
	stdout, err := cmd.Output()
	require.Error(t, err, "invalid format should exit non-zero")
	assert.Empty(t, stdout)

	var exitErr *exec.ExitError
	require.ErrorAs(t, err, &exitErr)
	assert.Equal(t, 65, exitErr.ExitCode())
	assert.Contains(t, string(exitErr.Stderr), "fatal:")
	assert.Contains(t, string(exitErr.Stderr), "\nhint:")
}

func TestExportStatusReportsLiveFailureWithOnePing(t *testing.T) {
	path := clitest.PendingExportArchive(t, false)
	var calls atomic.Int32
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprintf(w, `{"ok":true,"service":"agentsview","pid":%d,"project_identity_backfill_error":"blocked"}`, os.Getpid())
	}))
	t.Cleanup(ts.Close)
	ep := clitest.ServerEndpoint(t, ts)
	runtimetest.WriteDaemonRuntime(t, filepath.Dir(path), ep.Host, ep.Port, "test", false)
	stdout, _, err := clitest.ExecuteExportSessionsCommand(newRootCommand(), "export", "status")
	require.NoError(t, err)
	assert.Contains(t, stdout, "blocked")
	assert.Contains(t, stdout, "agentsview daemon restart")
	assert.EqualValues(t, 1, calls.Load())
}

func stubExportDaemon(t *testing.T, dir string) func() {
	t.Helper()
	home := t.TempDir()
	var child *exec.Cmd
	stop := func() {
		if child != nil && child.Process != nil {
			_ = child.Process.Kill()
			_ = child.Wait()
			child = nil
		}
	}
	daemontest.StubStartBackgroundServeForTransport(t, func(ctx context.Context, cfg *config.Config, _ time.Duration, replace bool) (*runtimestate.DaemonRuntime, error) {
		if replace {
			return nil, errors.New("unexpected daemon replacement")
		}
		child = exec.CommandContext(ctx, os.Args[0], "-test.run=^TestExportDaemonHelper$")
		child.Env = append(os.Environ(), "AGENTSVIEW_EXPORT_HELPER=1", "AGENTSVIEW_DATA_DIR="+dir, "HOME="+home, "XDG_CONFIG_HOME="+filepath.Join(home, "config"), "XDG_CACHE_HOME="+filepath.Join(home, "cache"))
		if err := child.Start(); err != nil {
			return nil, err
		}
		ticker := time.NewTicker(50 * time.Millisecond)
		defer ticker.Stop()
		for {
			if rt := runtimestate.FindWritableDaemonRuntime(t.Context(), cfg.DataDir, cfg.AuthToken); rt != nil {
				return rt, nil
			}
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-ticker.C:
			}
		}
	})
	t.Cleanup(stop)
	return stop
}

func TestExportSessionsStartsRealWorker(t *testing.T) {
	path := clitest.PendingExportArchive(t, false)
	stubExportDaemon(t, filepath.Dir(path))
	ctx, cancel := context.WithTimeout(t.Context(), 25*time.Second)
	defer cancel()
	out, done := exportWaitCommand(t, ctx, io.Discard)
	require.NoError(t, <-done)
	doc := clitest.DecodeExportSessionsDocument(t, out.String())
	require.Len(t, doc.Sessions, 2)
	assert.Equal(t, "alpha", doc.Sessions[0].ProjectReference.DisplayLabel)
	assert.NotEmpty(t, doc.Sessions[0].ProjectReference.ProjectKey)
	database, err := archivedb.Wrap(db.OpenReadOnly(t.Context(), path))
	require.NoError(t, err)
	defer database.Close()
	snapshots, err := database.ListSessionProjectIdentitySnapshots(t.Context())
	require.NoError(t, err)
	assert.Len(t, snapshots, 2)
}

func TestExportWaitAfterDaemonRestart(t *testing.T) {
	for _, mode := range []string{"missing evidence", "completed evidence"} {
		t.Run(mode, func(t *testing.T) { testExportFailureRecovery(t, mode, nil) })
	}
}

func TestExportLiveFailureReporting(t *testing.T) {
	testExportFailureRecovery(t, "unrecordable failure", func(t *testing.T) {
		t.Helper()
		status, _, err := clitest.ExecuteExportSessionsCommand(newRootCommand(), "export", "status")
		require.NoError(t, err)
		assert.Contains(t, status, "failed")
		assert.Contains(t, status, "backfill writes blocked")
		assert.Contains(t, status, "agentsview daemon restart")
		assert.NotContains(t, status, "agentsview export status")
		stdout, _, err := clitest.ExecuteExportSessionsCommand(newRootCommand(), "export", "sessions")
		require.ErrorContains(t, err, "backfill writes blocked")
		assert.Contains(t, err.Error(), "agentsview daemon restart")
		assert.Contains(t, err.Error(), "agentsview export status")
		assert.Empty(t, stdout)
	})
}

func testExportFailureRecovery(t *testing.T, mode string, verify func(*testing.T)) {
	t.Helper()
	path := clitest.PendingExportArchive(t, false)
	dir := filepath.Dir(path)
	if mode == "completed evidence" {
		database, err := archivedb.Wrap(db.Open(t.Context(), path))
		require.NoError(t, err)
		engine := agentsync.NewEngine(t.Context(), database, agentsync.EngineConfig{Machine: "local"})
		require.NoError(t, engine.BackfillProjectIdentitySnapshots(t.Context()))
		engine.Close()
		require.NoError(t, database.Close())
	}
	raw, err := sql.Open("sqlite3", path)
	require.NoError(t, err)
	defer raw.Close()
	_, err = raw.ExecContext(t.Context(), `INSERT INTO background_migrations (name, state) VALUES ('session_project_identity_snapshots_v1', 'pending') ON CONFLICT(name) DO UPDATE SET state = 'pending'`)
	require.NoError(t, err)
	trigger := `CREATE TRIGGER fail_backfill BEFORE INSERT ON session_project_identity_snapshots BEGIN SELECT RAISE(FAIL, 'backfill blocked'); END`
	switch mode {
	case "completed evidence":
		trigger = `CREATE TRIGGER fail_backfill BEFORE UPDATE ON background_migrations WHEN NEW.state = 'completed' BEGIN SELECT RAISE(FAIL, 'backfill blocked'); END`
	case "unrecordable failure":
		trigger = `CREATE TRIGGER fail_backfill BEFORE UPDATE ON background_migrations WHEN NEW.state IN ('running', 'failed') BEGIN SELECT RAISE(FAIL, 'backfill writes blocked'); END`
	}
	_, err = raw.ExecContext(t.Context(), trigger)
	require.NoError(t, err)
	stop := stubExportDaemon(t, dir)
	cfg := config.Config{DataDir: dir}
	_, err = exportcmd.StartExportDaemon(t.Context(), &cfg)
	require.NoError(t, err)
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	out, done := exportWaitCommand(t, ctx, io.Discard)
	err = <-done
	require.ErrorContains(t, err, "agentsview daemon restart")
	assert.Contains(t, err.Error(), "agentsview export status")
	assert.Empty(t, out.String())
	var state string
	require.NoError(t, raw.QueryRowContext(t.Context(), `SELECT state FROM background_migrations WHERE name = 'session_project_identity_snapshots_v1'`).Scan(&state))
	if mode != "unrecordable failure" {
		require.Equal(t, "failed", state)
	} else {
		require.Equal(t, "pending", state)
		assert.Contains(t, err.Error(), "backfill writes blocked")
		verify(t)
	}
	stop()
	_, err = raw.ExecContext(t.Context(), `DROP TRIGGER fail_backfill`)
	require.NoError(t, err)
	_, err = exportcmd.StartExportDaemon(t.Context(), &cfg)
	require.NoError(t, err)
	out, done = exportWaitCommand(t, ctx, io.Discard)
	require.NoError(t, <-done)
	assert.Len(t, clitest.DecodeExportSessionsDocument(t, out.String()).Sessions, 2)
	status, _, err := clitest.ExecuteExportSessionsCommand(newRootCommand(), "export", "status")
	require.NoError(t, err)
	assert.Contains(t, status, "completed")
}

func exportWaitCommand(t *testing.T, ctx context.Context, progress io.Writer) (*bytes.Buffer, <-chan error) {
	t.Helper()
	root, out := newRootCommand(), new(bytes.Buffer)
	root.SetArgs([]string{"export", "sessions", "--limit", "500", "--wait"})
	root.SetOut(out)
	root.SetErr(progress)
	done := make(chan error, 1)
	go func() { done <- root.ExecuteContext(ctx) }()
	return out, done
}
