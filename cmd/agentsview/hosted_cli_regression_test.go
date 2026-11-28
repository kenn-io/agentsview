package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/parser"
)

func isolateHostedCLITest(t *testing.T) string {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, "config"))
	t.Setenv("XDG_DATA_HOME", filepath.Join(home, "data"))
	for _, key := range []string{"CLAUDE_CONFIG_DIR", "CLAUDE_PROJECTS_DIR", "CODEX_HOME", "CODEX_SESSIONS_DIR", "PI_CODING_AGENT_DIR", "PI_CODING_AGENT_SESSION_DIR", "PI_DIR", "GEMINI_DIR"} {
		t.Setenv(key, "")
	}
	dir := filepath.Join(home, "agentsview")
	require.NoError(t, os.MkdirAll(dir, 0700))
	t.Setenv("AGENTSVIEW_DATA_DIR", dir)
	t.Setenv("AGENTSVIEW_RAW_SYNC_HOSTED", "")
	return dir
}

func TestHostedCoverageOnlyReportsPresentOrExplicitSources(t *testing.T) {
	dir := isolateHostedCLITest(t)
	require.NoError(t, os.MkdirAll(filepath.Join(os.Getenv("HOME"), ".claude", "projects"), 0700))
	cfg, err := config.LoadReadOnly()
	require.NoError(t, err)
	assert.Empty(t, unsupportedRawSyncProviders(cfg))
	require.NotEmpty(t, cfg.ResolveDirs(parser.AgentGemini))
	require.NoError(t, os.MkdirAll(cfg.ResolveDirs(parser.AgentGemini)[0], 0700))
	cfg, err = config.LoadReadOnly()
	require.NoError(t, err)
	assert.Contains(t, unsupportedRawSyncProviders(cfg), "gemini")
	require.NoError(t, os.WriteFile(filepath.Join(dir, "config.toml"), []byte("[agents.gemini]\ndirs = [\""+filepath.Join(dir, "missing")+"\"]\n[agents.codex]\ndirs = [\"s3://fixture/sessions\"]\n[agents.aider]\ndirs = []\n"), 0600))
	cfg, err = config.LoadReadOnly()
	require.NoError(t, err)
	gaps := unsupportedRawSyncProviders(cfg)
	assert.Contains(t, gaps, "gemini")
	assert.Contains(t, gaps, "codex")
	assert.NotContains(t, gaps, "aider")
}

func TestHostedCaptureRunHonorsConfigPrecedenceBeforeProducer(t *testing.T) {
	for _, tc := range []struct {
		name, file, env string
		hosted          bool
	}{
		{"toml", "true", "", true}, {"env enables", "false", "true", true}, {"env disables", "true", "false", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := isolateHostedCLITest(t)
			require.NoError(t, os.WriteFile(filepath.Join(dir, "config.toml"), []byte("[raw_sync]\nhosted = "+tc.file+"\n"), 0600))
			t.Setenv("AGENTSVIEW_RAW_SYNC_HOSTED", tc.env)
			captureDir := filepath.Join(dir, "capture")
			cmd := newCaptureRunCommand()
			cmd.SetArgs([]string{"--provider", "claude", "--occurrence", "fixture", "--capture-dir", captureDir, "--result", filepath.Join(dir, "result.json"), "--", "synthetic-wrapper"})
			_, err := cmd.ExecuteC()
			require.Error(t, err)
			if tc.hosted {
				assert.ErrorIs(t, err, config.ErrHostedRawMode)
			} else {
				assert.ErrorContains(t, err, "wrapper requires --session-id")
			}
			assert.NoDirExists(t, captureDir)
		})
	}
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
			result := decodeCLIJSON[cliSessionList](t, stdout.String())
			assert.Equal(t, 2, result.Total)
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
	manifestPath := filepath.Join(captureDir, "manifest.json")
	sealedManifest, err := os.ReadFile(manifestPath)
	require.NoError(t, err)
	t.Setenv("AGENTSVIEW_RAW_SYNC_HOSTED", "true")
	report := func(result string) error {
		cmd := newCaptureReportCommand()
		cmd.SetArgs([]string{"--capture-dir", captureDir, "--result", result})
		_, execErr := cmd.ExecuteC()
		return execErr
	}
	err = report(filepath.Join(dir, "replay.json"))
	require.Error(t, err, "the recorded launch failure is replayed")
	assert.NotErrorIs(t, err, config.ErrHostedRawMode, "sealed replay is not refused")

	var fields map[string]any
	require.NoError(t, json.Unmarshal(sealedManifest, &fields))
	delete(fields, "sealed_digest")
	delete(fields, "terminal_error")
	unfinished, err := json.Marshal(fields)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(manifestPath, unfinished, 0600))
	err = report(filepath.Join(dir, "recovered.json"))
	require.ErrorIs(t, err, config.ErrHostedRawMode)
	assert.NoFileExists(t, filepath.Join(dir, "recovered.json"))
	after, readErr := os.ReadFile(manifestPath)
	require.NoError(t, readErr)
	assert.JSONEq(t, string(unfinished), string(after), "refusal must leave recoverable state untouched")
}
