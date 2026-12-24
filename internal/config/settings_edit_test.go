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
