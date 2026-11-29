package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/capture"
	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/dbtest"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/testjsonl"
)

func isolateHostedCLITest(t *testing.T) string {
	t.Helper()
	home := t.TempDir()
	setTestHome(t, home)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, "config"))
	t.Setenv("XDG_DATA_HOME", filepath.Join(home, "data"))
	for _, provider := range parser.Registry {
		if provider.EnvVar != "" {
			t.Setenv(provider.EnvVar, "")
		}
		if provider.DefaultRootEnvVar != "" {
			t.Setenv(provider.DefaultRootEnvVar, "")
		}
	}
	for _, key := range config.MetaHarnessEnvVars() {
		t.Setenv(key, "")
	}
	dir := filepath.Join(home, "agentsview")
	require.NoError(t, os.MkdirAll(dir, 0o700))
	t.Setenv("AGENTSVIEW_DATA_DIR", dir)
	t.Setenv("AGENTSVIEW_RAW_SYNC_HOSTED", "")
	return dir
}

func TestHostedCoverageOnlyReportsPresentOrExplicitSources(t *testing.T) {
	dir := isolateHostedCLITest(t)
	require.NoError(t, os.MkdirAll(filepath.Join(os.Getenv("HOME"), ".claude", "projects"), 0o700))
	cfg, err := config.LoadReadOnly()
	require.NoError(t, err)
	assert.Empty(t, unsupportedRawSyncProviders(cfg))
	require.NotEmpty(t, cfg.ResolveDirs(parser.AgentGemini))
	require.NoError(t, os.MkdirAll(cfg.ResolveDirs(parser.AgentGemini)[0], 0o700))
	cfg, err = config.LoadReadOnly()
	require.NoError(t, err)
	assert.Contains(t, unsupportedRawSyncProviders(cfg), "gemini")
	settings := fmt.Sprintf(
		"[agents.gemini]\ndirs = [%q]\n[agents.codex]\ndirs = [%q, \"s3://fixture/sessions\"]\n[agents.aider]\ndirs = []\n",
		filepath.Join(dir, "missing"), filepath.Join(dir, "local"),
	)
	require.NoError(t, os.WriteFile(filepath.Join(dir, "config.toml"), []byte(settings), 0o600))
	cfg, err = config.LoadReadOnly()
	require.NoError(t, err)
	gaps := unsupportedRawSyncProviders(cfg)
	assert.Contains(t, gaps, "gemini")
	assert.Contains(t, gaps, "codex")
	assert.NotContains(t, gaps, "aider")
	cfg.ArchiveSources = []config.ArchiveSource{{Name: "private-archive", Directory: "/private-archive-path"}}
	cfg.RemoteHosts = []config.RemoteHost{{Host: "private-host"}}
	warning := hostedCoverageWarning(cfg)
	for _, want := range []string{"gemini", "codex", "source raw status", "archive attachments", "remote host sync"} {
		assert.Contains(t, warning, want)
	}
	for _, secret := range []string{"fixture/sessions", "private-archive", "private-host", dir} {
		assert.NotContains(t, warning, secret)
	}
}

func TestHostedCaptureRunRefusesHostedConfigBeforeProducer(t *testing.T) {
	dir := isolateHostedCLITest(t)
	require.NoError(t, os.WriteFile(filepath.Join(dir, "config.toml"), []byte("[raw_sync]\nhosted = true\n"), 0o600))
	captureDir := filepath.Join(dir, "capture")
	cmd := newCaptureRunCommand()
	cmd.SetArgs([]string{"--provider", "claude", "--occurrence", "fixture", "--capture-dir", captureDir, "--result", filepath.Join(dir, "result.json"), "--", "synthetic-wrapper"})
	_, err := cmd.ExecuteC()
	require.ErrorIs(t, err, config.ErrHostedRawMode)
	assert.NoDirExists(t, captureDir)
	assert.NoFileExists(t, filepath.Join(dir, "result.json"))
}

func TestHostedSessionListWarnsForLocalArchive(t *testing.T) {
	dir := isolateHostedCLITest(t)
	seedSessionArchiveRows(t, dir, sessionSeed{id: "fixture-a", project: "fixture"}, sessionSeed{id: "fixture-b", project: "fixture"})
	url := registerSQLiteDaemonRuntime(t, dir)
	t.Setenv("AGENTSVIEW_RAW_SYNC_HOSTED", "true")
	for _, tc := range []struct {
		name        string
		args        []string
		wantWarning bool
	}{
		{"local daemon", []string{"session", "list", "--json"}, true},
		{"explicit server", []string{"session", "list", "--json", "--server", url}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var stdout, stderr bytes.Buffer
			processStderr := captureStderr(t, func() { require.NoError(t, executeCLIWithLegacyFlagCompat(tc.args, &stdout, &stderr)) })
			decodeCLIJSON[cliSessionList](t, stdout.String())
			assert.NotContains(t, stdout.String(), hostedLocalHistoryWarning)
			if tc.wantWarning {
				assert.Contains(t, stderr.String()+processStderr, hostedLocalHistoryWarning)
			} else {
				assert.NotContains(t, stderr.String()+processStderr, hostedLocalHistoryWarning)
			}
		})
	}
}

func TestHostedCaptureReportRefusesRecoveryButReplaysSealed(t *testing.T) {
	dir := isolateHostedCLITest(t)
	root := t.TempDir()
	captureDir := filepath.Join(dir, "capture")
	run := newCaptureRunCommand()
	run.SetArgs([]string{"--provider", "claude", "--occurrence", "fixture", "--capture-dir", captureDir, "--result", filepath.Join(dir, "first.json"), "--provider-root", root, "--", filepath.Join(root, "claude"), "-p", "prompt"})
	_, err := run.ExecuteC()
	require.Error(t, err)
	t.Setenv("AGENTSVIEW_RAW_SYNC_HOSTED", "true")
	report := func(result string) error {
		cmd := newCaptureReportCommand()
		cmd.SetArgs([]string{"--capture-dir", captureDir, "--result", result})
		_, execErr := cmd.ExecuteC()
		return execErr
	}
	err = report(filepath.Join(dir, "replay.json"))
	require.Error(t, err, "the recorded launch failure is replayed")
	require.NotErrorIs(t, err, config.ErrHostedRawMode, "sealed replay is not refused")

	captureDir = filepath.Join(dir, "unfinished")
	require.NoError(t, os.Mkdir(captureDir, 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(captureDir, "capture.lock"), nil, 0o600))
	manifestPath := filepath.Join(captureDir, "manifest.json")
	started := time.Date(2026, 7, 3, 12, 0, 0, 0, time.UTC)
	unfinished, err := json.Marshal(map[string]any{
		"version": 2, "occurrence_id": "fixture", "provider": "claude",
		"provider_session_id": "11111111-1111-4111-8111-111111111111",
		"provider_root":       root, "work_dir": root, "started_at": started,
		"execution": map[string]any{"started_at": started}, "invocation": "claude -p",
		"limits": capture.DefaultLimits(),
	})
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(manifestPath, unfinished, 0o600))
	err = report(filepath.Join(dir, "recovered.json"))
	require.ErrorIs(t, err, config.ErrHostedRawMode)
	assert.NoFileExists(t, filepath.Join(dir, "recovered.json"))
	after, readErr := os.ReadFile(manifestPath)
	require.NoError(t, readErr)
	assert.JSONEq(t, string(unfinished), string(after), "refusal must leave recoverable state untouched")
}

func TestHostedUsageNoDaemonReadsArchive(t *testing.T) {
	dir := isolateHostedCLITest(t)
	database := dbtest.OpenTestDBAt(t, sessionsDBPath(dir))
	seedExportGoldenArchive(t, database)
	require.NoError(t, database.Close())
	t.Setenv("AGENTSVIEW_RAW_SYNC_HOSTED", "true")
	t.Setenv("AGENTSVIEW_NO_DAEMON", "1")
	source := filepath.Join(dir, "source", "project")
	require.NoError(t, os.MkdirAll(source, 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(source, "new-session.jsonl"), []byte(testjsonl.NewSessionBuilder().AddClaudeUser("2026-07-03T11:00:00Z", "unparsed fixture").AddClaudeAssistant("2026-07-03T11:00:05Z", "reply").String()), 0o600))
	t.Setenv("CLAUDE_PROJECTS_DIR", filepath.Dir(source))
	t.Setenv("AGENTSVIEW_CURSOR_ATTRIBUTION_DB", filepath.Join(dir, "missing-cursor.db"))
	var stdout, stderr bytes.Buffer
	processStderr := captureStderr(t, func() {
		err := executeCLIWithLegacyFlagCompat([]string{"usage", "daily", "--json", "--since", "2026-07-01", "--until", "2026-07-03", "--timezone", "UTC"}, &stdout, &stderr)
		require.NoError(t, err)
	})
	var report db.DailyUsageResult
	require.NoError(t, json.Unmarshal(stdout.Bytes(), &report))
	assert.Equal(t, 2600, report.Totals.InputTokens)
	assert.Contains(t, processStderr+stderr.String(), hostedLocalHistoryWarning)
	archive, err := db.OpenReadOnly(t.Context(), sessionsDBPath(dir))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, archive.Close()) })
	session, err := archive.GetSession(t.Context(), "new-session")
	require.NoError(t, err)
	assert.Nil(t, session)
}

func TestHostedSessionSyncDoesNotStartDaemon(t *testing.T) {
	isolateHostedCLITest(t)
	t.Setenv("AGENTSVIEW_RAW_SYNC_HOSTED", "true")
	starts := 0
	stubStartBackgroundServeForTransport(t, func(context.Context, *config.Config, time.Duration, bool) (*DaemonRuntime, error) {
		starts++
		return nil, errors.New("unexpected daemon start")
	})
	var stdout, stderr bytes.Buffer
	err := executeCLIWithLegacyFlagCompat([]string{"session", "sync", "fixture"}, &stdout, &stderr)
	require.ErrorIs(t, err, config.ErrHostedRawMode)
	assert.Zero(t, starts)
}

func TestHostedSessionSyncRemoteAndPGValidation(t *testing.T) {
	isolateHostedCLITest(t)
	t.Setenv("AGENTSVIEW_RAW_SYNC_HOSTED", "true")
	calls := 0
	remote := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		assert.Equal(t, http.MethodPost, r.Method)
		assert.Equal(t, "/api/v1/sessions/sync", r.URL.Path)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"remote-fixture","agent":"claude","project":"fixture"}`))
	}))
	t.Cleanup(remote.Close)
	var stdout, stderr bytes.Buffer
	err := executeCLIWithLegacyFlagCompat([]string{"session", "sync", "--server", remote.URL, "fixture", "--json"}, &stdout, &stderr)
	require.NoError(t, err)
	assert.Contains(t, stdout.String(), "remote-fixture")
	assert.Equal(t, 1, calls)
	stdout.Reset()
	stderr.Reset()
	err = executeCLIWithLegacyFlagCompat([]string{"session", "sync", "--pg", "fixture"}, &stdout, &stderr)
	require.ErrorContains(t, err, "--pg is read-only")
	err = executeCLIWithLegacyFlagCompat([]string{"session", "sync", "--pg", "--server", remote.URL, "fixture"}, &stdout, &stderr)
	require.ErrorContains(t, err, "--server and --pg are mutually exclusive")
	assert.Equal(t, 1, calls)
}
