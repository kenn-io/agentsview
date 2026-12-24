package config

import (
	"os"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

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
