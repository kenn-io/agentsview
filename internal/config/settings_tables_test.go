package config

import (
	"os"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestEditNestedTables(t *testing.T) {
	t.Run("extract", func(t *testing.T) {
		cfg := recallSetupConfig(t, strings.ReplaceAll(handWrittenRecall, "recall.extract", "recall.Extract"))
		require.NoError(t, cfg.SaveRecallExtract(RecallExtractSetup{}))
		data, err := os.ReadFile(cfg.configPath())
		require.NoError(t, err)
		assert.NotContains(t, string(data), "[recall.extract]")
		assert.False(t, reloadRecall(t, cfg).Enabled)
	})
	t.Run("servers", func(t *testing.T) {
		cfg := recallSetupConfig(t, strings.ReplaceAll(handWrittenRecall, ".servers.", ".Servers."))
		require.NoError(t, cfg.SaveRecallExtract(RecallExtractSetup{Enabled: true, Model: "new"}))
		assert.Len(t, reloadRecall(t, cfg).Servers, 2)
	})
	t.Run("embeddings", func(t *testing.T) {
		cfg := recallSetupConfig(t, "[vector.Embeddings]\nmax_input_chars = 1234\n")
		require.NoError(t, cfg.SaveVectorEmbeddingsServer("https://embed.example/v1", "embeddinggemma", 768, "", "", false))
		data, err := os.ReadFile(cfg.configPath())
		require.NoError(t, err)
		assert.NotContains(t, string(data), "[vector.embeddings]")
	})
	t.Run("ambiguous", func(t *testing.T) {
		cfg := recallSetupConfig(t, "[recall.extract]\n[recall.Extract]\n")
		require.ErrorIs(t, cfg.SaveRecallExtract(RecallExtractSetup{}), ErrConfigEdit)
	})
}

func TestEditTerminalModeOnly(t *testing.T) {
	cfg := Config{DataDir: t.TempDir()}
	require.NoError(t, cfg.SaveTerminalConfig(TerminalConfig{Mode: "clipboard"}))
	data, err := os.ReadFile(cfg.configPath())
	require.NoError(t, err)
	assert.NotContains(t, string(data), "custom_")
}
