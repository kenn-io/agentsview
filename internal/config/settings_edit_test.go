package config

import (
	"errors"
	"os"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestEditMalformedRecall(t *testing.T) {
	cfg := recallSetupConfig(t, "[recall\n")
	require.ErrorIs(t, cfg.SaveRecallExtract(RecallExtractSetup{}), ErrConfigEdit)
}

func TestEditRecallRejectsNonTables(t *testing.T) {
	t.Parallel()
	for _, key := range []string{"recall", "recall.extract", "recall.extract.servers", "recall.extract.servers.settings"} {
		t.Run(key, func(t *testing.T) {
			t.Parallel()
			original := key + " = 42\n"
			cfg := recallSetupConfig(t, original)
			err := cfg.SaveRecallExtract(RecallExtractSetup{Enabled: true})
			require.ErrorIs(t, err, ErrInvalidRecallSetup)
			require.ErrorIs(t, err, ErrConfigEdit)
			data, err := os.ReadFile(cfg.configPath())
			require.NoError(t, err)
			assert.Equal(t, original, string(data))
		})
	}
}

func TestUpdateChatGPTReturnsProjectError(t *testing.T) {
	t.Parallel()
	cfg := Config{DataDir: t.TempDir()}
	unknown := errors.New("unknown project")
	err := cfg.UpdateChatGPT(func(*ChatGPTConfig) error { return unknown })
	require.ErrorIs(t, err, unknown)
	assert.NotErrorIs(t, err, ErrConfigEdit)
}

func TestSaveTerminalReplacesMixedCaseKeys(t *testing.T) {
	dir := setupTestEnv(t)
	writeRawConfig(t, dir, "[terminal]\nmode = 'auto'\nMode = 'old'\nCUSTOM_BIN = 'old'\nCustom_Args = 'old'\n")
	cfg, err := Default()
	require.NoError(t, err)
	cfg.DataDir = dir
	require.NoError(t, cfg.SaveTerminalConfig(TerminalConfig{Mode: "clipboard"}))
	data, err := os.ReadFile(cfg.configPath())
	require.NoError(t, err)
	assert.NotContains(t, string(data), "old")
	assert.Equal(t, "clipboard", readConfigFile(t, dir).Terminal.Mode)
}

func TestSaveSettingsAgentConflict(t *testing.T) {
	t.Parallel()
	cfg := Config{DataDir: t.TempDir()}
	const original = "claude_homes = ['one']\n[agents.claude]\nhomes = ['two']\n"
	require.NoError(t, os.WriteFile(cfg.configPath(), []byte(original), 0o600))
	err := cfg.SaveSettings(map[string]any{"require_auth": false})
	require.ErrorIs(t, err, ErrConfigEdit)
	data, err := os.ReadFile(cfg.configPath())
	require.NoError(t, err)
	assert.Equal(t, original, string(data))
}
