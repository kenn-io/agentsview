package config

import (
	"errors"
	"os"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/testutil"
)

func recallSetupConfig(t *testing.T, content string) Config {
	t.Helper()
	cfg, err := Default()
	require.NoError(t, err)
	cfg.DataDir = testutil.PrivateTempDir(t)
	if content != "" {
		require.NoError(t, os.WriteFile(cfg.configPath(), []byte(content), 0o600))
	}
	return cfg
}

func reloadRecall(t *testing.T, cfg Config) RecallExtractConfig {
	t.Helper()
	data, err := os.ReadFile(cfg.configPath())
	require.NoError(t, err)
	loaded, err := Default()
	require.NoError(t, err)
	require.NoError(t, loaded.applyConfigTOML(string(data)))
	require.NoError(t, resolveRecallExtractSecrets(&loaded.Recall.Extract))
	return loaded.Recall.Extract
}

func localSetup(key *string) RecallExtractSetup {
	return RecallExtractSetup{
		Enabled: true, Endpoint: "http://localhost:11434/v1", Model: "m", APIKey: key,
	}
}

func serverKey(t *testing.T, c RecallExtractConfig, name string) string {
	t.Helper()
	key, err := c.Servers[name].APIKey()
	require.NoError(t, err)
	return key
}

const handWrittenRecall = `[recall.extract]
enabled = true
model = "old"
quiet_period = "5m"
server = "box"

[recall.extract.servers.box]
endpoint = "https://box.example/v1"
api_key_env = "BOX_KEY"
timeout = "300s"
concurrency = 4
allow_http = true

[recall.extract.servers.other]
endpoint = "https://other.example/v1"
api_key = "other-key"
`

func TestSaveRecallExtractIntoEmptyConfig(t *testing.T) {
	cfg := recallSetupConfig(t, "")
	require.NoError(t, cfg.SaveRecallExtract(localSetup(new("first-key"))))

	saved := reloadRecall(t, cfg)
	assert.True(t, saved.Enabled)
	assert.Equal(t, "m", saved.Model)
	assert.Equal(t, "settings", saved.Server)
	assert.Equal(t, "first-key", serverKey(t, saved, "settings"))
	assert.Equal(t, saved.Model, cfg.Recall.Extract.Model)
}

func TestSaveRecallExtractKeepsUnrelatedServersAndSettings(t *testing.T) {
	cfg := recallSetupConfig(t, handWrittenRecall)
	require.NoError(t, cfg.SaveRecallExtract(RecallExtractSetup{Enabled: true, Model: "new"}))

	saved := reloadRecall(t, cfg)
	assert.Equal(t, "new", saved.Model)
	assert.Equal(t, "5m", saved.QuietPeriod)
	box := saved.Servers["box"]
	assert.Equal(t, "https://box.example/v1", box.Endpoint)
	assert.Equal(t, "BOX_KEY", box.APIKeyEnv, "an omitted key keeps the key source")
	assert.Equal(t, "300s", box.Timeout)
	assert.Equal(t, 4, box.Concurrency)
	assert.True(t, box.AllowHTTP)
	assert.Equal(t, "other-key", serverKey(t, saved, "other"))
}

func TestSaveRecallExtractSetsKeptAndRemovesKey(t *testing.T) {
	cfg := recallSetupConfig(t, "")
	require.NoError(t, cfg.SaveRecallExtract(localSetup(new("first"))))
	require.NoError(t, cfg.SaveRecallExtract(RecallExtractSetup{Enabled: true, Model: "m2"}))
	assert.Equal(t, "first", serverKey(t, reloadRecall(t, cfg), "settings"))

	require.NoError(t, cfg.SaveRecallExtract(localSetup(new("second"))))
	assert.Equal(t, "second", serverKey(t, reloadRecall(t, cfg), "settings"))

	require.NoError(t, cfg.SaveRecallExtract(localSetup(new(""))))
	assert.Empty(t, serverKey(t, reloadRecall(t, cfg), "settings"))
}

func TestSaveRecallExtractReplacesOtherKeySources(t *testing.T) {
	cfg := recallSetupConfig(t, handWrittenRecall)
	require.NoError(t, cfg.SaveRecallExtract(RecallExtractSetup{
		Enabled: true, Model: "m", APIKey: new("typed"),
	}))
	box := reloadRecall(t, cfg).Servers["box"]
	assert.Empty(t, box.APIKeyEnv)
	assert.Equal(t, "typed", box.Key)
}

func TestSaveRecallExtractNewAddressDropsKeyAndAllowHTTP(t *testing.T) {
	cfg := recallSetupConfig(t, handWrittenRecall)
	require.NoError(t, cfg.SaveRecallExtract(RecallExtractSetup{
		Enabled: true, Model: "m", Endpoint: "https://elsewhere.example/v1",
	}))
	box := reloadRecall(t, cfg).Servers["box"]
	assert.Equal(t, "https://elsewhere.example/v1", box.Endpoint)
	assert.Empty(t, box.APIKeyEnv)
	assert.Empty(t, box.Key)
	assert.False(t, box.AllowHTTP, "plaintext permission stays with the old address")
}

func TestSaveRecallExtractSeveralServersNoneSelected(t *testing.T) {
	cfg := recallSetupConfig(t, strings.Replace(handWrittenRecall, `server = "box"`, "", 1))
	require.NoError(t, cfg.SaveRecallExtract(localSetup(nil)))

	saved := reloadRecall(t, cfg)
	assert.Equal(t, "settings", saved.Server)
	assert.Equal(t, "http://localhost:11434/v1", saved.Servers["settings"].Endpoint)
	assert.Equal(t, "https://box.example/v1", saved.Servers["box"].Endpoint)
}

func TestSaveRecallExtractTurnOffChangesOnlyEnabled(t *testing.T) {
	cfg := recallSetupConfig(t, handWrittenRecall)
	before := reloadRecall(t, cfg)
	require.NoError(t, cfg.SaveRecallExtract(RecallExtractSetup{Enabled: false}))

	after := reloadRecall(t, cfg)
	assert.False(t, after.Enabled)
	after.Enabled = true
	assert.Equal(t, before, after)
}

func TestSaveRecallExtractRejectsWithoutWriting(t *testing.T) {
	failing := errors.New("bad prompt profile")
	tests := []struct {
		name  string
		setup RecallExtractSetup
		toml  string
		want  string
	}{
		{"caller check", localSetup(nil), "", "bad prompt profile"},
		{"plaintext to another computer", RecallExtractSetup{
			Enabled: true, Model: "m", Endpoint: "http://box.example/v1",
		}, "", "plaintext http"},
		{"no model", RecallExtractSetup{Enabled: true, Endpoint: "http://localhost:1/v1"}, "", "model is required"},
		{
			"another server's missing key file", localSetup(nil),
			"[recall.extract.servers.live]\nendpoint = \"https://l.example/v1\"\n[recall.extract.servers.dead]\nendpoint = \"https://x.example/v1\"\napi_key_file = \"/nonexistent/key\"\n", "api_key_file",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := recallSetupConfig(t, tt.toml)
			before, _ := os.ReadFile(cfg.configPath())
			tt.setup.Check = func(RecallExtractConfig) error {
				if tt.name == "caller check" {
					return failing
				}
				return nil
			}
			err := cfg.SaveRecallExtract(tt.setup)
			require.ErrorIs(t, err, ErrInvalidRecallSetup)
			require.ErrorContains(t, err, tt.want)
			after, _ := os.ReadFile(cfg.configPath())
			assert.Equal(t, string(before), string(after))
		})
	}
}

func TestSaveRecallExtractRejectsTwoKeySources(t *testing.T) {
	cfg := recallSetupConfig(t, "[recall.extract.servers.a]\nendpoint = \"https://a.example/v1\"\napi_key = \"k\"\napi_key_env = \"E\"\n")
	err := cfg.SaveRecallExtract(RecallExtractSetup{Enabled: true, Model: "m", Endpoint: "https://a.example/v1"})
	require.ErrorIs(t, err, ErrInvalidRecallSetup)
	assert.ErrorContains(t, err, "set only one of api_key and api_key_env")
}
