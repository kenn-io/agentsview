package main

import (
	"bytes"
	"encoding/json/v2"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/cli"
	"go.kenn.io/agentsview/internal/cli/clitest"
	"go.kenn.io/agentsview/internal/cli/runtimetest"
	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/parser"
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
