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
		const source = `[vector.Embeddings.servers.box]
endpoint = "https://box.example/v1"
`
		cfg := recallSetupConfig(t, source)
		require.NoError(t, cfg.applyConfigTOML(source))
		assert.NotContains(t, cfg.Vector.Embeddings.Servers, "box")
		err := cfg.SaveVectorEmbeddingsServer("https://embed.example/v1", "embeddinggemma", 768, "", "", false)
		require.ErrorContains(t, err, "rename [vector.Embeddings] to [vector.embeddings]")
		data, err := os.ReadFile(cfg.configPath())
		require.NoError(t, err)
		assert.Equal(t, source, string(data))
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

func TestRecallSaveRefusesUnsafeFields(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ name, source, reason string }{
		{"recall", `recall = "unfinished"`, "expected a TOML table"},
		{"server", `recall.extract.servers.box = "unfinished"`, "expected a TOML table"},
		{"endpoint", `[recall.extract.servers.box]
endpoint = "https://one.example/v1"
Endpoint = "https://two.example/v1"`, "multiple spellings"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			cfg := recallSetupConfig(t, tc.source)
			setup := RecallExtractSetup{Enabled: true, Model: "new"}
			if tc.name != "endpoint" {
				setup.Endpoint = "https://box.example/v1"
			}
			err := cfg.SaveRecallExtract(setup)
			require.ErrorContains(t, err, tc.reason)
			data, err := os.ReadFile(cfg.configPath())
			require.NoError(t, err)
			assert.Equal(t, tc.source, string(data))
		})
	}
}
