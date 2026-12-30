package config

import (
	"os"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestImageTextConfig(t *testing.T) {
	cfg, err := Default()
	require.NoError(t, err)
	require.NoError(t, cfg.applyConfigTOML("[image_text]\nenabled = true\nendpoint = 'http://127.0.0.1:1234/glmocr/parse'\n"))
	require.True(t, cfg.ImageText.Enabled)
	policy, err := cfg.ImageText.Policy()
	require.NoError(t, err)
	require.Equal(t, "http://127.0.0.1:1234/glmocr/parse", policy.Values().Endpoint)
	require.NoError(t, cfg.validateSections())
	require.NoError(t, cfg.applyConfigTOML("[image_text]\nenabled = true\nendpoint = 'https://example.com/glmocr/parse'\n"))
	require.ErrorContains(t, cfg.validateSections(), "endpoint must be an explicit loopback HTTP")

	require.NoError(t, cfg.applyConfigTOML("[image_text]\nenabled = true\nlocal = true\n"))
	require.True(t, cfg.ImageText.Local)
	require.NoError(t, cfg.validateSections())
	cfg.ImageText.Endpoint = "http://127.0.0.1:1234/glmocr/parse"
	require.ErrorContains(t, cfg.validateSections(), "local cannot be combined with endpoint")
}

func TestSaveImageText(t *testing.T) {
	t.Parallel()
	cfg := Config{DataDir: t.TempDir()}
	const original = `# keep
[image_text]
endpoint = 'http://127.0.0.1:1234/glmocr/parse' # server
`
	require.NoError(t, os.WriteFile(cfg.configPath(), []byte(original), 0o600))
	_, err := cfg.SaveImageText(false, true)
	require.NoError(t, err)
	paused, err := os.ReadFile(cfg.configPath())
	require.NoError(t, err)
	require.NotContains(t, string(paused), "enabled")
	require.NotContains(t, string(paused), "local")
	next, err := cfg.SaveImageText(true, false)
	require.NoError(t, err)
	require.True(t, next.Enabled)
	require.False(t, next.Local)
	next, err = cfg.SaveImageText(false, true)
	require.NoError(t, err)
	require.True(t, next.Paused)
	data, err := os.ReadFile(cfg.configPath())
	require.NoError(t, err)
	require.Contains(t, string(data), original)
	var saved Config
	require.NoError(t, saved.applyConfigTOML(string(data)))
	require.Equal(t, next, saved.ImageText)
}
