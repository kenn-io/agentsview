package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestEditMixedCaseSecrets(t *testing.T) {
	cfg := Config{DataDir: t.TempDir()}
	const original = "Auth_Token = 'existing'\nCursor_Secret = 'saved'\n"
	require.NoError(t, os.WriteFile(cfg.configPath(), []byte(original), 0o600))
	require.NoError(t, cfg.EnsureAuthToken())
	require.NoError(t, cfg.ensureCursorSecret())
	assert.Equal(t, "existing", cfg.AuthToken)
	assert.Equal(t, "saved", cfg.CursorSecret)
	data, err := os.ReadFile(cfg.configPath())
	require.NoError(t, err)
	assert.Equal(t, original, string(data))
}

func TestEditMalformedRecall(t *testing.T) {
	cfg := recallSetupConfig(t, "[recall\n")
	require.ErrorIs(t, cfg.SaveRecallExtract(RecallExtractSetup{}), ErrConfigEdit)
}

func TestEditModelPrices(t *testing.T) {
	cfg := Config{DataDir: t.TempDir()}
	const original = "[custom_model_pricing.model]\ninput_microdollars_per_mtok = 1\noutput_microdollars_per_mtok = 2\n"
	require.NoError(t, os.WriteFile(cfg.configPath(), []byte(original), 0o600))
	prices := map[string]CustomModelRate{"model": {InputMicrodollarsPerMTok: 1, OutputMicrodollarsPerMTok: 2}, "new": {InputMicrodollarsPerMTok: 3}}
	require.NoError(t, cfg.SaveSettings(map[string]any{"custom_model_pricing": prices}))
	data, err := os.ReadFile(cfg.configPath())
	require.NoError(t, err)
	assert.NotContains(t, string(data), "cache_")
}

func TestEditLegacyAgentBOM(t *testing.T) {
	for _, mark := range []string{"\xff\xfe", "\xfe\xff"} {
		dir := setupTestEnv(t)
		path := filepath.Join(dir, configFileName)
		require.NoError(t, os.WriteFile(path, []byte(mark+"claude_project_dirs = []\n"), 0o600))
		cfg, err := LoadReadOnlyAt(dir)
		if !assert.NoError(t, err) {
			continue
		}
		require.NoError(t, cfg.migrateAgentTables())
		data, err := os.ReadFile(path)
		require.NoError(t, err)
		assert.True(t, strings.HasPrefix(string(data), mark))
		assert.Contains(t, string(data), "[agents.claude]")
	}
}
