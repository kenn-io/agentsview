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

func TestUpdateChatGPTReturnsProjectError(t *testing.T) {
	t.Parallel()
	cfg := Config{DataDir: t.TempDir()}
	unknown := errors.New("unknown project")
	err := cfg.UpdateChatGPT(func(*ChatGPTConfig) error { return unknown })
	require.ErrorIs(t, err, unknown)
	assert.NotErrorIs(t, err, ErrConfigEdit)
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
