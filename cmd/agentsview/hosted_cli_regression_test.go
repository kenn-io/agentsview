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
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/capture"
	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/dbtest"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/rawarchive"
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

// A producer that fails to launch leaves a recorded terminal error, not a
// sealed result, and its replay never reaches the configuration loader, so the
// hosted switch cannot refuse it. Replay of a sealed result is covered in
// internal/capture. An unfinished capture is recoverable work the hosted
// switch refuses without touching it.
func TestHostedCaptureReportRefusesRecoveryButReplaysTerminalFailure(t *testing.T) {
	dir := isolateHostedCLITest(t)
	root := t.TempDir()
	captureDir := filepath.Join(dir, "capture")
	run := newCaptureRunCommand()
	firstResult := filepath.Join(dir, "first.json")
	run.SetArgs([]string{"--provider", "claude", "--occurrence", "fixture", "--capture-dir", captureDir, "--result", firstResult, "--provider-root", root, "--", filepath.Join(root, "claude"), "-p", "prompt"})
	_, err := run.ExecuteC()
	require.ErrorContains(t, err, "starting producer")
	var recorded struct {
		TerminalError string `json:"terminal_error"`
		SealedDigest  string `json:"sealed_digest"`
	}
	recordedManifest, err := os.ReadFile(filepath.Join(captureDir, "manifest.json"))
	require.NoError(t, err)
	require.NoError(t, json.Unmarshal(recordedManifest, &recorded))
	require.Equal(t, "child_start_failed", recorded.TerminalError)
	require.Empty(t, recorded.SealedDigest, "a launch failure is recorded, not sealed")
	first, err := os.ReadFile(firstResult)
	require.NoError(t, err)
	t.Setenv("AGENTSVIEW_RAW_SYNC_HOSTED", "true")
	report := func(result string) error {
		cmd := newCaptureReportCommand()
		cmd.SetArgs([]string{"--capture-dir", captureDir, "--result", result})
		_, execErr := cmd.ExecuteC()
		return execErr
	}
	replayResult := filepath.Join(dir, "replay.json")
	err = report(replayResult)
	require.EqualError(t, err, "producer failed before execution started and cannot be recovered")
	require.NotErrorIs(t, err, config.ErrHostedRawMode, "recorded failure replay is not refused")
	replay, readErr := os.ReadFile(replayResult)
	require.NoError(t, readErr)
	assert.Equal(t, string(first), string(replay), "the recorded failure result is replayed unchanged")

	newUnfinished := func(name string) (string, string, []byte) {
		unfinishedDir := filepath.Join(dir, name)
		require.NoError(t, os.Mkdir(unfinishedDir, 0o700))
		require.NoError(t, os.WriteFile(filepath.Join(unfinishedDir, "capture.lock"), nil, 0o600))
		started := time.Date(2026, 7, 3, 12, 0, 0, 0, time.UTC)
		unfinished, marshalErr := json.Marshal(map[string]any{
			"version": 2, "occurrence_id": "fixture", "provider": "claude",
			"provider_session_id": "11111111-1111-4111-8111-111111111111",
			"provider_root":       root, "work_dir": root, "started_at": started,
			"execution": map[string]any{"started_at": started}, "invocation": "claude -p",
			"limits": capture.DefaultLimits(),
		})
		require.NoError(t, marshalErr)
		manifestPath := filepath.Join(unfinishedDir, "manifest.json")
		require.NoError(t, os.WriteFile(manifestPath, unfinished, 0o600))
		return unfinishedDir, manifestPath, unfinished
	}
	captureDir, manifestPath, unfinished := newUnfinished("unfinished")
	err = report(filepath.Join(dir, "recovered.json"))
	require.ErrorIs(t, err, config.ErrHostedRawMode)
	assert.NoFileExists(t, filepath.Join(dir, "recovered.json"))
	after, readErr := os.ReadFile(manifestPath)
	require.NoError(t, readErr)
	assert.JSONEq(t, string(unfinished), string(after), "refusal must leave recoverable state untouched")

	// An unrelated invalid pricing entry must not hide an effective hosted
	// setting, or recovery would seal a failure result over unfinished work.
	const badPricing = "[custom_model_pricing.fixture]\ninput_microdollars_per_mtok = -1\n"
	configPath := filepath.Join(dir, "config.toml")
	for _, tc := range []struct {
		name, env, file string
		unreadable      bool
		wantHosted      bool
	}{
		{"environment true with invalid pricing", "true", badPricing, false, true},
		{"environment true with unreadable config", "true", "", true, true},
		{"valid TOML hosted with invalid pricing", "", "[raw_sync]\nhosted = true\n" + badPricing, false, true},
		{"environment false overrides TOML hosted", "false", "[raw_sync]\nhosted = true\n" + badPricing, false, false},
		{"not hosted with invalid pricing", "", badPricing, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("AGENTSVIEW_RAW_SYNC_HOSTED", tc.env)
			require.NoError(t, os.RemoveAll(configPath))
			if tc.unreadable {
				require.NoError(t, os.Mkdir(configPath, 0o700))
			} else {
				require.NoError(t, os.WriteFile(configPath, []byte(tc.file), 0o600))
			}
			captureDir, manifestPath, unfinished := newUnfinished(
				"unfinished-" + strconv.FormatInt(time.Now().UnixNano(), 10))
			result := filepath.Join(dir, "pricing-"+filepath.Base(captureDir)+".json")
			reportErr := func() error {
				cmd := newCaptureReportCommand()
				cmd.SetArgs([]string{"--capture-dir", captureDir, "--result", result})
				_, execErr := cmd.ExecuteC()
				return execErr
			}()
			after, readErr := os.ReadFile(manifestPath)
			require.NoError(t, readErr)
			if tc.wantHosted {
				require.ErrorIs(t, reportErr, config.ErrHostedRawMode)
				assert.NoFileExists(t, result)
				assert.JSONEq(t, string(unfinished), string(after), "hosted refusal must leave recoverable state untouched")
				return
			}
			require.Error(t, reportErr)
			require.NotErrorIs(t, reportErr, config.ErrHostedRawMode)
			assert.FileExists(t, result, "ordinary pricing failure is persisted")
			assert.NotEqual(t, string(unfinished), string(after), "ordinary pricing failure is sealed")
		})
	}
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
	daily := func() (db.DailyUsageResult, string) {
		var stdout, stderr bytes.Buffer
		processStderr := captureStderr(t, func() {
			err := executeCLIWithLegacyFlagCompat([]string{"usage", "daily", "--json", "--since", "2026-07-01", "--until", "2026-07-03", "--timezone", "UTC"}, &stdout, &stderr)
			require.NoError(t, err)
		})
		var report db.DailyUsageResult
		require.NoError(t, json.Unmarshal(stdout.Bytes(), &report))
		return report, processStderr + stderr.String()
	}
	usageCacheFiles := func() []string {
		files, globErr := filepath.Glob(filepath.Join(dir, "usage-cache-v*"))
		require.NoError(t, globErr)
		return files
	}
	report, diagnostics := daily()
	assert.Equal(t, 2600, report.Totals.InputTokens)
	assert.Empty(t, usageCacheFiles(), "hosted reads keep the usage cache in memory: no cache database or lease beside the archive")
	assert.Contains(t, diagnostics, hostedLocalHistoryWarning)
	archive, err := db.OpenReadOnly(t.Context(), sessionsDBPath(dir))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, archive.Close()) })
	session, err := archive.GetSession(t.Context(), "new-session")
	require.NoError(t, err)
	assert.Nil(t, session)

	// Ordinary reads of the same archive keep the persistent side cache.
	t.Setenv("AGENTSVIEW_RAW_SYNC_HOSTED", "")
	t.Setenv("CLAUDE_PROJECTS_DIR", t.TempDir())
	ordinary, _ := daily()
	assert.Equal(t, report.Totals, ordinary.Totals)
	assert.NotEmpty(t, usageCacheFiles(), "non-hosted reads create the persistent usage cache")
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

// archive import --seed assembles and publishes a new archive, so the hosted
// switch must refuse it before staging anything, leaving the capture intact.
func TestHostedArchiveSeedRefused(t *testing.T) {
	isolateHostedCLITest(t)
	source := filepath.Join(t.TempDir(), "source")
	dbtest.WriteTestFile(t, filepath.Join(source, "telemetry-install-id"), []byte("aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"))
	database, err := db.OpenIsolatedContext(t.Context(), filepath.Join(source, "sessions.db"))
	require.NoError(t, err)
	require.NoError(t, database.Close())
	provider := t.TempDir()
	dbtest.WriteTestFile(t, filepath.Join(provider, "project", "saved.jsonl"), []byte(testjsonl.NewSessionBuilder().AddClaudeUserWithSessionID("2026-01-01T00:00:00Z", "captured", "saved").String()))
	captured := filepath.Join(t.TempDir(), "capture")
	_, err = rawarchive.Capture(t.Context(), rawarchive.CaptureOptions{
		DataDir: source, Destination: captured, Settings: rawarchive.RecoverySettings{LocalMachineName: "source"},
		Roots: []rawarchive.RootSpec{{Provider: "claude", Path: provider}},
	})
	require.NoError(t, err)
	snapshot := func() map[string]string {
		files := map[string]string{}
		require.NoError(t, filepath.WalkDir(captured, func(path string, entry os.DirEntry, walkErr error) error {
			if walkErr != nil || entry.IsDir() {
				return walkErr
			}
			content, readErr := os.ReadFile(path)
			files[path] = string(content)
			return readErr
		}))
		return files
	}
	before := snapshot()
	parent := t.TempDir()
	target := filepath.Join(parent, "seed")
	t.Setenv("AGENTSVIEW_DATA_DIR", target)
	seed := func() error {
		cmd := newRootCommand()
		var out bytes.Buffer
		cmd.SetOut(&out)
		cmd.SetErr(&out)
		cmd.SetArgs([]string{"archive", "import", "--seed", "--spec", filepath.Join(captured, "capture.json")})
		return cmd.ExecuteContext(t.Context())
	}
	t.Setenv("AGENTSVIEW_RAW_SYNC_HOSTED", "true")
	require.ErrorIs(t, seed(), config.ErrHostedRawMode)
	assert.NoDirExists(t, target)
	entries, err := os.ReadDir(parent)
	require.NoError(t, err)
	assert.Empty(t, entries, "no staging directory is left beside the destination")
	assert.Equal(t, before, snapshot(), "the valid capture is untouched")

	t.Setenv("AGENTSVIEW_RAW_SYNC_HOSTED", "")
	require.NoError(t, seed(), "the same capture and target seed when hosted mode is off")
	assert.FileExists(t, filepath.Join(target, "sessions.db"))
}
