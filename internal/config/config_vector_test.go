package config

import (
	"maps"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/testutil"
	"go.kenn.io/kit/embedlocal"
)

// validVectorConfig returns a VectorConfig with every field enabled
// and populated with values that pass Validate, so each table case
// below can mutate exactly the field under test.
func validVectorConfig() VectorConfig {
	return VectorConfig{
		Enabled: true,
		Embeddings: VectorEmbeddingsConfig{
			Model:         "nomic-embed-text",
			Dimension:     768,
			MaxInputChars: 8192,
			DefaultServer: "local",
			Servers: map[string]VectorEmbeddingsServerConfig{
				"local": {
					Endpoint:    "http://localhost:11434/v1",
					Timeout:     "30s",
					BatchSize:   32,
					Concurrency: 4,
					MaxRetries:  3,
				},
				"remote": {
					Endpoint:    "http://build-box:30000/v1",
					Timeout:     "300s",
					BatchSize:   32,
					Concurrency: 6,
					MaxRetries:  3,
				},
			},
		},
		Embed: VectorEmbedConfig{
			BackstopInterval: "24h",
		},
	}
}

// mutateServer applies fn to the named server entry, working around map
// values not being addressable.
func mutateServer(c *VectorConfig, name string, fn func(*VectorEmbeddingsServerConfig)) {
	s := c.Embeddings.Servers[name]
	fn(&s)
	c.Embeddings.Servers[name] = s
}

func TestVectorConfigValidate(t *testing.T) {
	tests := []struct {
		name    string
		mutate  func(*VectorConfig)
		wantErr string
	}{
		{
			name:   "disabled is valid even with empty fields",
			mutate: func(c *VectorConfig) { *c = VectorConfig{} },
		},
		{
			name:    "enabled missing model",
			mutate:  func(c *VectorConfig) { c.Embeddings.Model = "" },
			wantErr: "model is required",
		},
		{
			name:    "enabled negative recall_max_revision_lag",
			mutate:  func(c *VectorConfig) { c.RecallMaxRevisionLag = -1 },
			wantErr: "recall_max_revision_lag",
		},
		{
			name:   "enabled zero recall_max_revision_lag is valid",
			mutate: func(c *VectorConfig) { c.RecallMaxRevisionLag = 0 },
		},
		{
			name:    "enabled missing dimension",
			mutate:  func(c *VectorConfig) { c.Embeddings.Dimension = 0 },
			wantErr: "dimension",
		},
		{
			name:    "enabled negative dimension",
			mutate:  func(c *VectorConfig) { c.Embeddings.Dimension = -1 },
			wantErr: "dimension",
		},
		{
			name:    "enabled zero max_input_chars",
			mutate:  func(c *VectorConfig) { c.Embeddings.MaxInputChars = 0 },
			wantErr: "max_input_chars",
		},
		{
			name:    "enabled negative max_input_chars",
			mutate:  func(c *VectorConfig) { c.Embeddings.MaxInputChars = -1 },
			wantErr: "max_input_chars",
		},
		{
			name:    "enabled negative model_context_tokens",
			mutate:  func(c *VectorConfig) { c.Embeddings.ModelContextTokens = -1 },
			wantErr: "model_context_tokens",
		},
		{
			name:    "enabled with explicit empty servers",
			mutate:  func(c *VectorConfig) { c.Embeddings.Servers = map[string]VectorEmbeddingsServerConfig{} },
			wantErr: "at least one server",
		},
		{
			name: "default Nomic rejects oversized dimensions",
			mutate: func(c *VectorConfig) {
				c.Embeddings.Servers = nil
				c.Embeddings.DefaultServer = ""
				c.Embeddings.Dimension = 1024
			},
			wantErr: "dimension must be at most 768",
		},
		{
			name: "default Nomic reduced dimensions require a request",
			mutate: func(c *VectorConfig) {
				c.Embeddings.Servers = nil
				c.Embeddings.DefaultServer = ""
				c.Embeddings.Dimension = 256
			},
			wantErr: "request_dimensions must be true",
		},
		{
			name: "default Nomic permits reduced dimensions",
			mutate: func(c *VectorConfig) {
				c.Embeddings.Servers = nil
				c.Embeddings.DefaultServer = ""
				c.Embeddings.Dimension = 256
				c.Embeddings.RequestDimensions = true
			},
		},
		{
			name:   "remote Nomic permits provider-specific dimensions",
			mutate: func(c *VectorConfig) { c.Embeddings.Dimension = 1024 },
		},
		{
			name: "local server rejects an endpoint",
			mutate: func(c *VectorConfig) {
				mutateServer(c, "local", func(s *VectorEmbeddingsServerConfig) { s.Local = true })
			},
			wantErr: "local cannot be combined with endpoint",
		},
		{
			name: "local server rejects another model",
			mutate: func(c *VectorConfig) {
				c.Embeddings.Model = "other-model"
				mutateServer(c, "local", func(s *VectorEmbeddingsServerConfig) { s.Local, s.Endpoint = true, "" })
			},
			wantErr: "changing models requires rebuilding",
		},
		{
			name: "local server rejects namespaced alias",
			mutate: func(c *VectorConfig) {
				c.Embeddings.Model = "nomic-ai/nomic-embed-text-v1.5"
				mutateServer(c, "local", func(s *VectorEmbeddingsServerConfig) { s.Local, s.Endpoint = true, "" })
			},
			wantErr: "changing models requires rebuilding",
		},
		{
			name: "local server preserves nomic-embed-text",
			mutate: func(c *VectorConfig) {
				c.Embeddings.Model = "nomic-embed-text"
				mutateServer(c, "local", func(s *VectorEmbeddingsServerConfig) { s.Local, s.Endpoint = true, "" })
			},
		},
		{
			name: "local server preserves nomic-embed-text:latest",
			mutate: func(c *VectorConfig) {
				c.Embeddings.Model = "nomic-embed-text:latest"
				mutateServer(c, "local", func(s *VectorEmbeddingsServerConfig) { s.Local, s.Endpoint = true, "" })
			},
		},
		{
			name: "local server preserves nomic-embed-text:v1.5",
			mutate: func(c *VectorConfig) {
				c.Embeddings.Model = "nomic-embed-text:v1.5"
				mutateServer(c, "local", func(s *VectorEmbeddingsServerConfig) { s.Local, s.Endpoint = true, "" })
			},
		},
		{
			name: "automatic default can be selected explicitly",
			mutate: func(c *VectorConfig) {
				c.Embeddings.Servers = nil
				c.Embeddings.DefaultServer = "automatic"
			},
		},
		{
			name: "automatic discovery rejects an unknown default",
			mutate: func(c *VectorConfig) {
				c.Embeddings.Servers = nil
				c.Embeddings.DefaultServer = "missing"
			},
			wantErr: `default_server "missing" is not a defined server (have: automatic)`,
		},
		{
			name: "multiple servers without default_server",
			mutate: func(c *VectorConfig) {
				c.Embeddings.DefaultServer = ""
			},
			wantErr: "default_server is required",
		},
		{
			name: "default_server names an undefined server",
			mutate: func(c *VectorConfig) {
				c.Embeddings.DefaultServer = "nope"
			},
			wantErr: `default_server "nope" is not a defined server`,
		},
		{
			name: "single server needs no default_server",
			mutate: func(c *VectorConfig) {
				delete(c.Embeddings.Servers, "remote")
				c.Embeddings.DefaultServer = ""
			},
		},
		{
			name: "server missing endpoint",
			mutate: func(c *VectorConfig) {
				mutateServer(c, "local", func(s *VectorEmbeddingsServerConfig) { s.Endpoint = "" })
			},
			wantErr: "[vector.embeddings.servers.local] endpoint is required",
		},
		{
			name: "server zero batch_size",
			mutate: func(c *VectorConfig) {
				mutateServer(c, "local", func(s *VectorEmbeddingsServerConfig) { s.BatchSize = 0 })
			},
			wantErr: "batch_size",
		},
		{
			name: "server negative batch_size",
			mutate: func(c *VectorConfig) {
				mutateServer(c, "local", func(s *VectorEmbeddingsServerConfig) { s.BatchSize = -1 })
			},
			wantErr: "batch_size",
		},
		{
			name: "server negative max_batch_tokens",
			mutate: func(c *VectorConfig) {
				mutateServer(c, "local", func(s *VectorEmbeddingsServerConfig) {
					s.MaxBatchTokens = -1
				})
			},
			wantErr: "max_batch_tokens",
		},
		{
			name: "server max_batch_tokens requires model context",
			mutate: func(c *VectorConfig) {
				mutateServer(c, "local", func(s *VectorEmbeddingsServerConfig) {
					s.MaxBatchTokens = 120000
				})
			},
			wantErr: "requires [vector.embeddings] model_context_tokens",
		},
		{
			name: "server max_batch_tokens must fit one model context",
			mutate: func(c *VectorConfig) {
				c.Embeddings.ModelContextTokens = 32000
				mutateServer(c, "local", func(s *VectorEmbeddingsServerConfig) {
					s.MaxBatchTokens = 30000
				})
			},
			wantErr: "must be at least model_context_tokens",
		},
		{
			name: "server token budget accepts Voyage repro limits",
			mutate: func(c *VectorConfig) {
				c.Embeddings.ModelContextTokens = 32000
				mutateServer(c, "local", func(s *VectorEmbeddingsServerConfig) {
					s.MaxBatchTokens = 120000
				})
			},
		},
		{
			name: "server unsupported API",
			mutate: func(c *VectorConfig) {
				mutateServer(c, "remote", func(s *VectorEmbeddingsServerConfig) { s.API = "vertex" })
			},
			wantErr: "api must be openai or kit",
		},
		{
			name: "server zero concurrency",
			mutate: func(c *VectorConfig) {
				mutateServer(c, "remote", func(s *VectorEmbeddingsServerConfig) { s.Concurrency = 0 })
			},
			wantErr: "[vector.embeddings.servers.remote] concurrency",
		},
		{
			name: "server negative max_retries",
			mutate: func(c *VectorConfig) {
				mutateServer(c, "local", func(s *VectorEmbeddingsServerConfig) { s.MaxRetries = -1 })
			},
			wantErr: "max_retries",
		},
		{
			name: "server zero max_retries disables retries and is valid",
			mutate: func(c *VectorConfig) {
				mutateServer(c, "local", func(s *VectorEmbeddingsServerConfig) { s.MaxRetries = 0 })
			},
		},
		{
			name: "server bad timeout",
			mutate: func(c *VectorConfig) {
				mutateServer(c, "local", func(s *VectorEmbeddingsServerConfig) { s.Timeout = "not-a-duration" })
			},
			wantErr: "timeout",
		},
		{
			name: "server zero timeout",
			mutate: func(c *VectorConfig) {
				mutateServer(c, "local", func(s *VectorEmbeddingsServerConfig) { s.Timeout = "0s" })
			},
			wantErr: "timeout",
		},
		{
			name: "server negative timeout",
			mutate: func(c *VectorConfig) {
				mutateServer(c, "local", func(s *VectorEmbeddingsServerConfig) { s.Timeout = "-1s" })
			},
			wantErr: "timeout",
		},
		{
			name:    "enabled bad backstop interval",
			mutate:  func(c *VectorConfig) { c.Embed.BackstopInterval = "not-a-duration" },
			wantErr: "backstop_interval",
		},
		{
			name:    "enabled explicit zero backstop interval is invalid",
			mutate:  func(c *VectorConfig) { c.Embed.BackstopInterval = "0s" },
			wantErr: "use a negative value to disable",
		},
		{
			name:   "enabled negative backstop interval disables and is valid",
			mutate: func(c *VectorConfig) { c.Embed.BackstopInterval = "-1s" },
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := validVectorConfig()
			tt.mutate(&cfg)
			err := cfg.Validate()
			if tt.wantErr == "" {
				assert.NoError(t, err)
				return
			}
			require.Error(t, err)
			assert.Contains(t, err.Error(), tt.wantErr)
		})
	}
}

func TestVectorEmbeddingsServerResolution(t *testing.T) {
	c := validVectorConfig().Embeddings

	name, server, err := c.Server("")
	require.NoError(t, err)
	assert.Equal(t, "local", name, "empty name resolves to default_server")
	assert.Equal(t, "http://localhost:11434/v1", server.Endpoint)

	name, server, err = c.Server("remote")
	require.NoError(t, err)
	assert.Equal(t, "remote", name)
	assert.Equal(t, "http://build-box:30000/v1", server.Endpoint)

	_, _, err = c.Server("nope")
	require.Error(t, err)
	assert.Contains(t, err.Error(), `no server named "nope"`)
	assert.Contains(t, err.Error(), "local, remote", "error lists the defined servers")

	c.DefaultServer = ""
	delete(c.Servers, "remote")
	name, _, err = c.Server("")
	require.NoError(t, err)
	assert.Equal(t, "local", name, "a single server is the implicit default")
}

func TestVectorConfigDefaults(t *testing.T) {
	cfg, err := Default()
	require.NoError(t, err)

	assert.Equal(t, 8192, cfg.Vector.Embeddings.MaxInputChars)
	assert.Empty(t, cfg.Vector.Embeddings.Servers)
	assert.True(t, cfg.Vector.Embed.RunAfterSyncEnabled(),
		"run_after_sync defaults to true when unset")
	assert.False(t, cfg.Vector.Embed.Recall,
		"automatic Recall embedding requires explicit opt-in")
	assert.Equal(t, DefaultRecallMaxRevisionLag, cfg.Vector.RecallMaxRevisionLag,
		"the Recall index may trail the corpus by the default lag")

	disabled := false
	cfg.Vector.Embed.RunAfterSync = &disabled
	assert.False(t, cfg.Vector.Embed.RunAfterSyncEnabled(),
		"explicit false overrides the default")

	assert.Equal(t, filepath.Join(cfg.DataDir, "vectors.db"),
		cfg.Vector.ResolvedDBPath(cfg.DataDir), "falls back to <dataDir>/vectors.db")

	cfg.Vector.DBPath = "/custom/path/vec.db"
	assert.Equal(t, "/custom/path/vec.db", cfg.Vector.ResolvedDBPath(cfg.DataDir),
		"explicit db_path overrides the fallback")
}

func TestVectorConfigAPIKeyEnv(t *testing.T) {
	server := VectorEmbeddingsServerConfig{}
	assert.Empty(t, requireAPIKey(t, server), "no env var configured")

	server.APIKeyEnv = "AGENTSVIEW_TEST_VECTOR_API_KEY"
	assert.Empty(t, requireAPIKey(t, server), "configured env var not set in environment")

	t.Setenv("AGENTSVIEW_TEST_VECTOR_API_KEY", "secret-123")
	assert.Equal(t, "secret-123", requireAPIKey(t, server))
}

func TestSwitchEmbeddingsServerAPI(t *testing.T) {
	for _, tc := range []struct {
		name, model, api, want string
	}{
		{"same model keeps API", "old-model", "", "kit"},
		{"same model overrides API", "old-model", "openai", "openai"},
		{"new model defaults to OpenAI", "new-model", "", ""},
		{"new model uses explicit API", "new-model", "kit", "kit"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newConfigFixture(t)
			f.WriteConfigText(t, "[vector]\nenabled = true\n[vector.embeddings]\nmodel = 'old-model'\ndimension = 768\n[vector.embeddings.servers.old]\nendpoint = 'http://127.0.0.1:1'\napi = 'kit'\n")
			cfg := f.LoadFile(t)
			candidate, err := cfg.VectorEmbeddingsServerCandidate("https://embed.example/v1", tc.model, 768, "", tc.api, false)
			require.NoError(t, err)
			require.NoError(t, cfg.SaveVectorEmbeddingsServer("https://embed.example/v1", tc.model, 768, "", tc.api, false))
			assert.Equal(t, tc.want, candidate.Servers["default"].API)
			assert.Equal(t, tc.want, f.LoadFile(t).Vector.Embeddings.Servers["default"].API)
		})
	}
}

func TestSaveVectorEmbeddingsServer(t *testing.T) {
	f := newConfigFixture(t)
	f.WriteTOML(t, map[string]any{
		"unrelated": map[string]any{"keep": true},
		"vector": map[string]any{
			"enabled": false, "include_automated": true, "roles": []string{"user"},
			"db_path": "custom-vectors.db",
			"embed":   map[string]any{"recall": true},
			"embeddings": map[string]any{
				"model": "nomic-embed-text", "dimension": 768, "max_input_chars": 4000,
				"query_prefix": "old query: ", "document_prefix": "old document: ",
				"default_server": "old",
				"servers": map[string]any{
					"old":   map[string]any{"endpoint": "http://127.0.0.1:11434/v1", "timeout": "5m"},
					"extra": map[string]any{"endpoint": "http://127.0.0.1:8000/v1"},
				},
			},
		},
	})
	keyDir := testutil.PrivateTempDir(t)
	require.NoError(t, os.Chmod(keyDir, 0o700))
	keyPath := filepath.Join(keyDir, "embedding-api-key")
	writePrivateFile(t, keyPath, "private test key")
	cfg := f.LoadFile(t)
	require.NoError(t, cfg.SaveVectorEmbeddingsServer(
		"https://embed.example/v1", "embeddinggemma", 768, keyPath,
		"", false))

	got := f.LoadFile(t)
	assert.True(t, got.Vector.Enabled)
	assert.Equal(t, "embeddinggemma", got.Vector.Embeddings.Model)
	assert.Equal(t, 768, got.Vector.Embeddings.Dimension)
	assert.Equal(t, []string{"default"}, got.Vector.Embeddings.ServerNames())
	assert.Empty(t, got.Vector.Embeddings.DefaultServer)
	server := got.Vector.Embeddings.Servers["default"]
	assert.Equal(t, "https://embed.example/v1", server.Endpoint)
	assert.Equal(t, keyPath, server.APIKeyFile)
	assert.Equal(t, "30s", server.Timeout)
	assert.Equal(t, 8192, got.Vector.Embeddings.MaxInputChars)
	assert.Empty(t, got.Vector.Embeddings.QueryPrefix)
	assert.Empty(t, got.Vector.Embeddings.DocumentPrefix)

	t.Run("Nomic keeps its default input recipe", func(t *testing.T) {
		f := newConfigFixture(t)
		f.WriteTOML(t, map[string]any{"vector": map[string]any{"enabled": true}})
		cfg := f.LoadFile(t)
		require.NoError(t, cfg.SaveVectorEmbeddingsServer(
			"https://embed.example/v1", "nomic-embed-text", 768, "",
			"", false))
		got := f.LoadFile(t).Vector.Embeddings
		assert.Equal(t, 4000, got.MaxInputChars)
		assert.Equal(t, 2048, got.ModelContextTokens)
		assert.Equal(t, "search_query: ", got.QueryPrefix)
		assert.Equal(t, "search_document: ", got.DocumentPrefix)
	})

	t.Run("implicit Nomic keeps requested dimensions", func(t *testing.T) {
		f := newConfigFixture(t)
		f.WriteConfigText(t, "[vector]\nenabled = true\n[vector.embeddings]\ndimension = 512\nrequest_dimensions = true\n")
		cfg := f.LoadFile(t)
		require.NoError(t, cfg.SaveVectorEmbeddingsServer("https://embed.example/v1", "nomic-embed-text", 512, "", "", false))
		got := f.LoadFile(t).Vector.Embeddings
		assert.True(t, got.RequestDimensions)
		assert.Equal(t, 4000, got.MaxInputChars)
		assert.Equal(t, 2048, got.ModelContextTokens)
		assert.Equal(t, "search_query: ", got.QueryPrefix)
		assert.Equal(t, "search_document: ", got.DocumentPrefix)
	})

	t.Run("explicit Nomic keeps effective recipe", func(t *testing.T) {
		f := newConfigFixture(t)
		f.WriteConfigText(t, "[vector]\nenabled = true\n[vector.embeddings]\nmodel = 'nomic-embed-text'\ndimension = 768\n")
		cfg := f.LoadFile(t)
		before := cfg.Vector.Embeddings
		require.NoError(t, cfg.SaveVectorEmbeddingsServer("https://embed.example/v1", "nomic-embed-text", 768, "", "", false))
		after := f.LoadFile(t).Vector.Embeddings
		assert.Equal(t, before.MaxInputChars, after.MaxInputChars)
		assert.Equal(t, before.ModelContextTokens, after.ModelContextTokens)
		assert.Equal(t, before.QueryPrefix, after.QueryPrefix)
		assert.Equal(t, before.DocumentPrefix, after.DocumentPrefix)
	})

	t.Run("same model keeps recipe", func(t *testing.T) {
		for _, model := range []string{"custom", "nomic-ai/nomic-embed-text-v1.5"} {
			t.Run(model, func(t *testing.T) {
				f := newConfigFixture(t)
				f.WriteTOML(t, map[string]any{"vector": map[string]any{"enabled": true, "embeddings": map[string]any{
					"model": model, "dimension": 768, "max_input_chars": 1234, "input_suffix": "suffix",
				}}})
				cfg := f.LoadFile(t)
				require.NoError(t, cfg.SaveVectorEmbeddingsServer("https://embed.example/v1", model, 768, "", "", false))
				got := f.LoadFile(t).Vector.Embeddings
				assert.Equal(t, 1234, got.MaxInputChars)
				assert.Equal(t, "suffix", got.InputSuffix)
				assert.Empty(t, got.QueryPrefix)
				assert.Empty(t, got.DocumentPrefix)
			})
		}
	})

	t.Run("same model keeps default server tuning", func(t *testing.T) {
		f := newConfigFixture(t)
		f.WriteConfigText(t, `[vector]
enabled = true
[vector.embeddings]
model = 'custom'
dimension = 768
model_context_tokens = 512
default_server = 'selected'
[vector.embeddings.servers.selected]
endpoint = 'http://127.0.0.1:1/v1'
api = 'kit'
api_key_env = 'OLD_EMBEDDING_KEY'
timeout = '5m'
batch_size = 4
max_batch_tokens = 1024
concurrency = 2
max_retries = 7
[vector.embeddings.servers.other]
endpoint = 'http://127.0.0.1:2/v1'
timeout = '1s'
`)
		cfg := f.LoadFile(t)
		candidate, err := cfg.VectorEmbeddingsServerCandidate("https://embed.example/v1", "custom", 768, "", "", false)
		require.NoError(t, err)
		require.NoError(t, cfg.SaveVectorEmbeddingsServer("https://embed.example/v1", "custom", 768, "", "", false))
		for _, got := range []VectorEmbeddingsConfig{candidate, f.LoadFile(t).Vector.Embeddings} {
			server := got.Servers["default"]
			assert.Equal(t, "kit", server.API)
			assert.Equal(t, "5m", server.Timeout)
			assert.Equal(t, 4, server.BatchSize)
			assert.Equal(t, 1024, server.MaxBatchTokens)
			assert.Equal(t, 2, server.Concurrency)
			assert.Equal(t, 7, server.MaxRetries)
			assert.Empty(t, server.APIKeyEnv)
		}
		override, err := cfg.VectorEmbeddingsServerCandidate("https://embed.example/v1", "custom", 768, "", "openai", false)
		require.NoError(t, err)
		assert.Equal(t, "openai", override.Servers["default"].API)
	})

	t.Run("same model keeps sole server timeout", func(t *testing.T) {
		f := newConfigFixture(t)
		f.WriteConfigText(t, "[vector]\nenabled = true\n[vector.embeddings]\nmodel = 'custom'\ndimension = 768\n[vector.embeddings.servers.old]\nendpoint = 'http://127.0.0.1:1/v1'\ntimeout = '5m'\n")
		cfg := f.LoadFile(t)
		require.NoError(t, cfg.SaveVectorEmbeddingsServer("https://embed.example/v1", "custom", 768, "", "", false))
		assert.Equal(t, "5m", f.LoadFile(t).Vector.Embeddings.Servers["default"].Timeout)
	})

	for _, tc := range []struct {
		oldModel, model string
	}{
		{"custom", "nomic-embed-text"},
		{"custom", "nomic-embed-text:latest"},
		{"custom", "nomic-embed-text:v1.5"},
		{"custom", "nomic-embed-text-v1.5"},
		{"custom", "nomic-ai/nomic-embed-text-v1.5"},
		{"nomic-embed-text", "nomic-embed-text-v1.5"},
	} {
		t.Run(tc.oldModel+" to "+tc.model, func(t *testing.T) {
			f := newConfigFixture(t)
			f.WriteTOML(t, map[string]any{"vector": map[string]any{"enabled": true, "embeddings": map[string]any{
				"model": tc.oldModel, "dimension": 768, "input_suffix": "suffix", "query_prefix": "custom: ",
			}}})
			cfg := f.LoadFile(t)
			candidate, err := cfg.VectorEmbeddingsServerCandidate("https://embed.example/v1", tc.model, 768, "", "", false)
			require.NoError(t, err)
			require.NoError(t, cfg.SaveVectorEmbeddingsServer("https://embed.example/v1", tc.model, 768, "", "", false))
			for _, got := range []VectorEmbeddingsConfig{candidate, f.LoadFile(t).Vector.Embeddings} {
				assert.Equal(t, tc.model, got.Model)
				assert.Equal(t, 768, got.Dimension)
				assert.Empty(t, got.InputSuffix)
				assert.Equal(t, 4000, got.MaxInputChars)
				assert.Equal(t, 2048, got.ModelContextTokens)
				assert.Equal(t, "search_query: ", got.QueryPrefix)
				assert.Equal(t, "search_document: ", got.DocumentPrefix)
			}
		})
	}

	for _, model := range []string{"gemini-embedding-2", "gemini-embedding-2-preview"} {
		t.Run("new "+model+" gets role prefixes", func(t *testing.T) {
			f := newConfigFixture(t)
			f.WriteConfigText(t, "[vector]\nenabled = true\n[vector.embeddings]\nmodel = 'custom'\ndimension = 768\nquery_prefix = 'old: '\n")
			cfg := f.LoadFile(t)
			candidate, err := cfg.VectorEmbeddingsServerCandidate("https://embed.example/v1", model, 768, "", "", false)
			require.NoError(t, err)
			require.NoError(t, cfg.SaveVectorEmbeddingsServer("https://embed.example/v1", model, 768, "", "", false))
			for _, got := range []VectorEmbeddingsConfig{candidate, f.LoadFile(t).Vector.Embeddings} {
				assert.Equal(t, model, got.Model)
				assert.Equal(t, 768, got.Dimension)
				assert.Equal(t, "task: search result | query: ", got.QueryPrefix)
				assert.Equal(t, "title: none | text: ", got.DocumentPrefix)
			}
		})
	}

	for _, model := range []string{"gemini-embedding-20", "gemini-embedding-2x", "gemini-embedding-2-other"} {
		t.Run("unrecognized Gemini-like model "+model, func(t *testing.T) {
			f := newConfigFixture(t)
			f.WriteConfigText(t, "[vector]\nenabled = true\n[vector.embeddings]\nmodel = 'custom'\ndimension = 768\n")
			cfg := f.LoadFile(t)
			candidate, err := cfg.VectorEmbeddingsServerCandidate("https://embed.example/v1", model, 768, "", "", true)
			require.NoError(t, err)
			assert.Empty(t, candidate.QueryPrefix)
			assert.Empty(t, candidate.DocumentPrefix)
		})
	}

	t.Run("same Gemini model keeps recipe", func(t *testing.T) {
		f := newConfigFixture(t)
		f.WriteConfigText(t, "[vector]\nenabled = true\n[vector.embeddings]\nmodel = 'gemini-embedding-2'\ndimension = 768\nquery_prefix = 'custom: '\ndocument_prefix = ''\ninput_suffix = 'suffix'\n")
		cfg := f.LoadFile(t)
		candidate, err := cfg.VectorEmbeddingsServerCandidate("https://embed.example/v1", "gemini-embedding-2", 768, "", "", false)
		require.NoError(t, err)
		require.NoError(t, cfg.SaveVectorEmbeddingsServer("https://embed.example/v1", "gemini-embedding-2", 768, "", "", false))
		for _, got := range []VectorEmbeddingsConfig{candidate, f.LoadFile(t).Vector.Embeddings} {
			assert.Equal(t, "custom: ", got.QueryPrefix)
			assert.Empty(t, got.DocumentPrefix)
			assert.Equal(t, "suffix", got.InputSuffix)
		}
	})

	t.Run("reset same Gemini model and use kit API", func(t *testing.T) {
		f := newConfigFixture(t)
		f.WriteConfigText(t, "[vector]\nenabled = true\n[vector.embeddings]\nmodel = 'gemini-embedding-2'\ndimension = 768\nmodel_context_tokens = 2048\nquery_prefix = 'stale: '\ndocument_prefix = ''\ninput_suffix = 'suffix'\n[vector.embeddings.servers.old]\nendpoint = 'https://embed.example/v1'\ntimeout = '5m'\nmax_batch_tokens = 4096\n")
		cfg := f.LoadFile(t)
		candidate, err := cfg.VectorEmbeddingsServerCandidate("https://embed.example", "gemini-embedding-2", 768, "", "kit", true)
		require.NoError(t, err)
		require.NoError(t, cfg.SaveVectorEmbeddingsServer("https://embed.example", "gemini-embedding-2", 768, "", "kit", true))
		for _, got := range []VectorEmbeddingsConfig{candidate, f.LoadFile(t).Vector.Embeddings} {
			assert.Equal(t, "task: search result | query: ", got.QueryPrefix)
			assert.Equal(t, "title: none | text: ", got.DocumentPrefix)
			assert.Empty(t, got.InputSuffix)
			assert.Equal(t, 2048, got.ModelContextTokens)
			assert.Equal(t, 4096, got.Servers["default"].MaxBatchTokens)
			assert.Equal(t, "kit", got.Servers["default"].API)
		}
	})

	t.Run("reset same Nomic model", func(t *testing.T) {
		f := newConfigFixture(t)
		f.WriteConfigText(t, "[vector]\nenabled = true\n[vector.embeddings]\nmodel = 'nomic-embed-text-v1.5'\ndimension = 768\nrequest_dimensions = true\nquery_prefix = 'stale: '\ninput_suffix = 'suffix'\n")
		cfg := f.LoadFile(t)
		got, err := cfg.VectorEmbeddingsServerCandidate("https://embed.example/v1", "nomic-embed-text-v1.5", 768, "", "", true)
		require.NoError(t, err)
		assert.Equal(t, "search_query: ", got.QueryPrefix)
		assert.Equal(t, "search_document: ", got.DocumentPrefix)
		assert.Empty(t, got.InputSuffix)
		assert.True(t, got.RequestDimensions)
	})

	for _, tc := range []struct {
		name, endpoint string
		deployment     bool
	}{
		{name: "invalid endpoint", endpoint: "file:///bad"},
		{name: "deployment conflict", endpoint: "https://embed.example/v1", deployment: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newConfigFixture(t)
			f.WriteConfigText(t, "[vector]\nenabled = false\n")
			before, err := os.ReadFile(f.Path(configFileName))
			require.NoError(t, err)
			cfg := f.LoadFile(t)
			if tc.deployment {
				t.Setenv("AGENTSVIEW_MODE", "serve")
				t.Setenv("AGENTSVIEW_EMBEDDINGS_ENDPOINT", "https://embed.example/v1")
			}
			err = cfg.SaveVectorEmbeddingsServer(
				tc.endpoint, "embeddinggemma", 768, "",
				"", false)
			require.Error(t, err)
			if tc.deployment {
				require.ErrorContains(t, err, "cannot be combined with a [vector] section")
			}
			after, readErr := os.ReadFile(f.Path(configFileName))
			require.NoError(t, readErr)
			assert.Equal(t, before, after)
		})
	}
}

func TestResetNomicContextHonorsBatchCap(t *testing.T) {
	f := newConfigFixture(t)
	f.WriteConfigText(t, "[vector]\nenabled = true\n[vector.embeddings]\nmodel = 'nomic-embed-text-v1.5'\ndimension = 768\nmodel_context_tokens = 1000\n[vector.embeddings.servers.old]\nendpoint = 'https://embed.example/v1'\nmax_batch_tokens = 4000\n")
	cfg := f.LoadFile(t)
	candidate, err := cfg.VectorEmbeddingsServerCandidate("https://embed.example/v1", "nomic-embed-text-v1.5", 768, "", "", true)
	require.NoError(t, err)
	require.NoError(t, cfg.SaveVectorEmbeddingsServer("https://embed.example/v1", "nomic-embed-text-v1.5", 768, "", "", true))
	for _, got := range []VectorEmbeddingsConfig{candidate, f.LoadFile(t).Vector.Embeddings} {
		assert.Equal(t, 2048, got.ModelContextTokens)
		assert.Equal(t, 4000, got.Servers["default"].MaxBatchTokens)
	}
}

func TestResetNomicContextKeepsSmallerBatchCap(t *testing.T) {
	f := newConfigFixture(t)
	f.WriteConfigText(t, "[vector]\nenabled = true\n[vector.embeddings]\nmodel = 'nomic-embed-text-v1.5'\ndimension = 768\nmodel_context_tokens = 1000\n[vector.embeddings.servers.old]\nendpoint = 'https://embed.example/v1'\nmax_batch_tokens = 1000\n")
	cfg := f.LoadFile(t)
	candidate, err := cfg.VectorEmbeddingsServerCandidate("https://embed.example/v1", "nomic-embed-text-v1.5", 768, "", "", true)
	require.NoError(t, err)
	require.NoError(t, cfg.SaveVectorEmbeddingsServer("https://embed.example/v1", "nomic-embed-text-v1.5", 768, "", "", true))
	for _, got := range []VectorEmbeddingsConfig{candidate, f.LoadFile(t).Vector.Embeddings} {
		assert.Equal(t, 1000, got.ModelContextTokens)
		assert.Equal(t, 1000, got.Servers["default"].MaxBatchTokens)
	}
}

func TestSwitchNomicModelWithSmallerPreviousBatchCap(t *testing.T) {
	f := newConfigFixture(t)
	f.WriteConfigText(t, "[vector]\nenabled = true\n[vector.embeddings]\nmodel = 'other-model'\ndimension = 768\nmodel_context_tokens = 1000\n[vector.embeddings.servers.old]\nendpoint = 'https://embed.example/v1'\nmax_batch_tokens = 1000\n")
	cfg := f.LoadFile(t)
	candidate, err := cfg.VectorEmbeddingsServerCandidate("https://embed.example/v1", "nomic-embed-text-v1.5", 768, "", "", false)
	require.NoError(t, err)
	require.NoError(t, cfg.SaveVectorEmbeddingsServer("https://embed.example/v1", "nomic-embed-text-v1.5", 768, "", "", false))
	for _, got := range []VectorEmbeddingsConfig{candidate, f.LoadFile(t).Vector.Embeddings} {
		assert.Equal(t, 2048, got.ModelContextTokens)
		assert.Zero(t, got.Servers["default"].MaxBatchTokens)
	}
}

// minimalServers returns the smallest valid servers table for TOML load
// tests, as the raw map shape loadMinimalWithConfig marshals.
func minimalServers() map[string]any {
	return map[string]any{
		"local": map[string]any{
			"endpoint": "http://localhost:11434/v1",
		},
	}
}

// TestVectorConfigTOMLLoad exercises the full config-file load path so the
// default-merge logic in applyConfigTOML (not just the section types in
// isolation) is covered, including per-server defaults and the ability to
// explicitly override a zero-value field like max_retries.
func TestVectorConfigTOMLLoad(t *testing.T) {
	t.Run("enabled only selects the Nomic recipe", func(t *testing.T) {
		cfg := loadMinimalWithConfig(t, map[string]any{"vector": map[string]any{"enabled": true}})
		c := cfg.Vector.Embeddings
		assert.Equal(t, "nomic-embed-text", c.Model)
		assert.Equal(t, 768, c.Dimension)
		assert.Equal(t, 4000, c.MaxInputChars)
		assert.Equal(t, 2048, c.ModelContextTokens)
		assert.Equal(t, "search_query: ", c.QueryPrefix)
		assert.Equal(t, "search_document: ", c.DocumentPrefix)
	})
	t.Run("default recipe preserves explicit overrides", func(t *testing.T) {
		cfg := loadMinimalWithConfig(t, map[string]any{"vector": map[string]any{
			"enabled": true, "embeddings": map[string]any{
				"max_input_chars": 3000, "model_context_tokens": 0,
				"query_prefix": "", "document_prefix": "custom: ",
			},
		}})
		assert.Equal(t, 3000, cfg.Vector.Embeddings.MaxInputChars)
		assert.Zero(t, cfg.Vector.Embeddings.ModelContextTokens)
		assert.Empty(t, cfg.Vector.Embeddings.QueryPrefix)
		assert.Equal(t, "custom: ", cfg.Vector.Embeddings.DocumentPrefix)
	})
	t.Run("unset server fields keep defaults, explicit zero overrides", func(t *testing.T) {
		cfg := loadMinimalWithConfig(t, map[string]any{
			"vector": map[string]any{
				"enabled": true,
				"embeddings": map[string]any{
					"model":                "nomic-embed-text",
					"dimension":            768,
					"model_context_tokens": 32000,
					"servers": map[string]any{
						"local": map[string]any{
							"endpoint":         "http://localhost:11434/v1",
							"max_retries":      0,
							"max_batch_tokens": 120000,
						},
					},
				},
			},
		})
		require.True(t, cfg.Vector.Enabled)
		server := cfg.Vector.Embeddings.Servers["local"]
		assert.Equal(t, "http://localhost:11434/v1", server.Endpoint)
		assert.Equal(t, 32, server.BatchSize, "unset batch_size keeps default")
		assert.Equal(t, 4, server.Concurrency, "unset concurrency keeps default")
		assert.Equal(t, "30s", server.Timeout, "unset timeout keeps default")
		assert.Equal(t, 0, server.MaxRetries, "explicit max_retries=0 overrides default")
		assert.Equal(t, 120000, server.MaxBatchTokens)
		assert.Equal(t, 8192, cfg.Vector.Embeddings.MaxInputChars, "unset max_input_chars keeps default")
		assert.Equal(t, 32000, cfg.Vector.Embeddings.ModelContextTokens)
		assert.Equal(t, "24h", cfg.Vector.Embed.BackstopInterval, "unset backstop_interval keeps default")
		assert.False(t, cfg.Vector.IncludeAutomated, "unset include_automated keeps the false default")
		assert.Empty(t, cfg.Vector.Embeddings.QueryPrefix, "unset query_prefix defaults to empty")
		assert.Empty(t, cfg.Vector.Embeddings.DocumentPrefix,
			"unset document_prefix defaults to empty")
		assert.Empty(t, cfg.Vector.Embeddings.InputSuffix, "unset input_suffix defaults to empty")
		assert.False(t, cfg.Vector.Embeddings.RequestDimensions,
			"unset request_dimensions keeps the false default")
	})

	t.Run("role prefixes load verbatim", func(t *testing.T) {
		cfg := loadMinimalWithConfig(t, map[string]any{
			"vector": map[string]any{
				"enabled": true,
				"embeddings": map[string]any{
					"model":           "embeddinggemma",
					"dimension":       768,
					"query_prefix":    "task: search result | query: ",
					"document_prefix": "title: none | text: ",
					"servers":         minimalServers(),
				},
			},
		})
		assert.Equal(t, "task: search result | query: ",
			cfg.Vector.Embeddings.QueryPrefix)
		assert.Equal(t, "title: none | text: ",
			cfg.Vector.Embeddings.DocumentPrefix)
	})

	t.Run("request_dimensions true is loaded", func(t *testing.T) {
		cfg := loadMinimalWithConfig(t, map[string]any{
			"vector": map[string]any{
				"enabled": true,
				"embeddings": map[string]any{
					"model":              "qwen3-embedding:0.6b",
					"dimension":          256,
					"request_dimensions": true,
					"servers":            minimalServers(),
				},
			},
		})
		assert.True(t, cfg.Vector.Embeddings.RequestDimensions)
		assert.Equal(t, 256, cfg.Vector.Embeddings.Dimension)
	})

	t.Run("Ollama CPU fallback loads explicitly", func(t *testing.T) {
		cfg := loadMinimalWithConfig(t, map[string]any{
			"vector": map[string]any{
				"enabled": true,
				"embeddings": map[string]any{
					"model":     "qwen3-embedding:4b-8k",
					"dimension": 2560,
					"servers": map[string]any{
						"local": map[string]any{
							"endpoint":            "http://localhost:11434/proxy/v1/",
							"ollama_cpu_fallback": true,
						},
					},
				},
			},
		})
		assert.True(t, cfg.Vector.Embeddings.Servers["local"].OllamaCPUFallback)
	})

	t.Run("named servers with default_server load and resolve", func(t *testing.T) {
		cfg := loadMinimalWithConfig(t, map[string]any{
			"vector": map[string]any{
				"enabled": true,
				"embeddings": map[string]any{
					"model":          "qwen3-embedding-4b",
					"dimension":      2560,
					"input_suffix":   "<|endoftext|>",
					"default_server": "local",
					"servers": map[string]any{
						"local": map[string]any{
							"endpoint": "http://127.0.0.1:30000/v1",
						},
						"remote": map[string]any{
							"endpoint":    "http://build-box:30000/v1",
							"timeout":     "300s",
							"concurrency": 6,
						},
					},
				},
			},
		})
		assert.Equal(t, "<|endoftext|>", cfg.Vector.Embeddings.InputSuffix)
		assert.Equal(t, "local", cfg.Vector.Embeddings.DefaultServer)

		name, server, err := cfg.Vector.Embeddings.Server("")
		require.NoError(t, err)
		assert.Equal(t, "local", name)
		assert.Equal(t, "http://127.0.0.1:30000/v1", server.Endpoint)

		_, remote, err := cfg.Vector.Embeddings.Server("remote")
		require.NoError(t, err)
		assert.Equal(t, "300s", remote.Timeout, "per-server timeout override")
		assert.Equal(t, 6, remote.Concurrency, "per-server concurrency override")
		assert.Equal(t, 32, remote.BatchSize, "unset per-server batch_size keeps default")
	})

	t.Run("recall_max_revision_lag is loaded, including an explicit 0", func(t *testing.T) {
		for _, want := range []int{0, 32} {
			cfg := loadMinimalWithConfig(t, map[string]any{
				"vector": map[string]any{
					"enabled":                 true,
					"recall_max_revision_lag": want,
					"embeddings": map[string]any{
						"model":     "nomic-embed-text",
						"dimension": 768,
						"servers":   minimalServers(),
					},
				},
			})
			assert.Equal(t, want, cfg.Vector.RecallMaxRevisionLag)
		}
	})

	t.Run("include_automated true is loaded", func(t *testing.T) {
		cfg := loadMinimalWithConfig(t, map[string]any{
			"vector": map[string]any{
				"enabled":           true,
				"include_automated": true,
				"embeddings": map[string]any{
					"model":     "nomic-embed-text",
					"dimension": 768,
					"servers":   minimalServers(),
				},
			},
		})
		assert.True(t, cfg.Vector.IncludeAutomated)
	})

	t.Run("automatic Recall embedding opt-in is loaded", func(t *testing.T) {
		cfg := loadMinimalWithConfig(t, map[string]any{
			"vector": map[string]any{
				"enabled": true,
				"embeddings": map[string]any{
					"model":     "nomic-embed-text",
					"dimension": 768,
					"servers":   minimalServers(),
				},
				"embed": map[string]any{
					"recall": true,
				},
			},
		})
		assert.True(t, cfg.Vector.Embed.Recall)
	})

	t.Run("built-in servers default to CPU-sized transport", func(t *testing.T) {
		tests := []struct {
			name            string
			embeddings      map[string]any
			server          string
			wantBatchSize   int
			wantConcurrency int
			wantTimeout     string
		}{
			{
				name:       "automatic discovery",
				embeddings: map[string]any{"model": "nomic-embed-text", "dimension": 768},
				server:     "automatic", wantBatchSize: 8, wantConcurrency: 1, wantTimeout: embedlocal.RequestTimeout.String(),
			},
			{
				name: "local server",
				embeddings: map[string]any{
					"model": "nomic-embed-text", "dimension": 768,
					"servers": map[string]any{"shared": map[string]any{"local": true}},
				},
				server: "shared", wantBatchSize: 8, wantConcurrency: 1, wantTimeout: embedlocal.RequestTimeout.String(),
			},
			{
				name: "local server keeps explicit transport",
				embeddings: map[string]any{
					"model": "nomic-embed-text", "dimension": 768,
					"servers": map[string]any{"shared": map[string]any{
						"local": true, "batch_size": 2, "concurrency": 3, "timeout": "90s",
					}},
				},
				server: "shared", wantBatchSize: 2, wantConcurrency: 3, wantTimeout: "90s",
			},
			{
				name: "endpoint server",
				embeddings: map[string]any{
					"model": "nomic-embed-text", "dimension": 768,
					"servers": map[string]any{"remote": map[string]any{"endpoint": "http://localhost:11434/v1"}},
				},
				server: "remote", wantBatchSize: 32, wantConcurrency: 4, wantTimeout: "30s",
			},
		}
		for _, tt := range tests {
			t.Run(tt.name, func(t *testing.T) {
				cfg := loadMinimalWithConfig(t, map[string]any{"vector": map[string]any{
					"enabled": true, "embeddings": tt.embeddings,
				}})
				name, server, err := cfg.Vector.Embeddings.Server("")
				require.NoError(t, err)
				assert.Equal(t, tt.server, name)
				assert.Equal(t, tt.wantBatchSize, server.BatchSize)
				assert.Equal(t, tt.wantConcurrency, server.Concurrency)
				assert.Equal(t, tt.wantTimeout, server.Timeout)
				assert.Equal(t, 3, server.MaxRetries)
			})
		}
	})

	t.Run("automatic untagged Nomic preserves its recipe", func(t *testing.T) {
		cfg := loadMinimalWithConfig(t, map[string]any{"vector": map[string]any{
			"enabled": true, "embeddings": map[string]any{"model": "nomic-embed-text", "dimension": 768},
		}})
		c := cfg.Vector.Embeddings
		assert.Equal(t, "nomic-embed-text", c.Model)
		assert.Nil(t, c.Servers)
		assert.Equal(t, []string{"automatic"}, c.ServerNames())
		name, server, err := c.Server("")
		require.NoError(t, err)
		assert.Equal(t, "automatic", name)
		assert.Empty(t, server.Endpoint)
		assert.False(t, server.Local)
		assert.Equal(t, 8192, c.MaxInputChars)
		assert.Zero(t, c.ModelContextTokens)
		assert.Empty(t, c.QueryPrefix)
		assert.Empty(t, c.DocumentPrefix)
	})
	for _, model := range []string{"other-model", "nomic-embed-text:latest"} {
		t.Run(model+" requires a named server", func(t *testing.T) {
			err := loadMinimalErrWithConfig(t, map[string]any{"vector": map[string]any{
				"enabled": true, "embeddings": map[string]any{"model": model, "dimension": 768},
			}})
			require.ErrorContains(t, err, "at least one server is required")
		})
	}
	t.Run("explicit empty server table stays empty", func(t *testing.T) {
		cfg := loadMinimalWithConfig(t, map[string]any{"vector": map[string]any{
			"embeddings": map[string]any{"model": "nomic-embed-text", "dimension": 768, "servers": map[string]any{}},
		}})
		require.NotNil(t, cfg.Vector.Embeddings.Servers)
		assert.Empty(t, cfg.Vector.Embeddings.ServerNames())
		_, _, err := cfg.Vector.Embeddings.Server("")
		require.ErrorContains(t, err, "no server named")
	})
	t.Run("multiple servers without default_server fails to load", func(t *testing.T) {
		servers := minimalServers()
		servers["remote"] = map[string]any{"endpoint": "http://build-box:30000/v1"}
		err := loadMinimalErrWithConfig(t, map[string]any{
			"vector": map[string]any{
				"enabled": true,
				"embeddings": map[string]any{
					"model":     "nomic-embed-text",
					"dimension": 768,
					"servers":   servers,
				},
			},
		})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "default_server is required")
	})

	t.Run("disabled section with no fields loads fine", func(t *testing.T) {
		cfg := loadMinimalWithConfig(t, map[string]any{
			"vector": map[string]any{},
		})
		assert.False(t, cfg.Vector.Enabled)
	})

	t.Run("explicit zero/negative operational overrides fail to load", func(t *testing.T) {
		tests := []struct {
			name    string
			server  map[string]any
			embed   map[string]any
			wantErr string
		}{
			{
				name:    "explicit zero batch_size",
				server:  map[string]any{"batch_size": 0},
				wantErr: "batch_size",
			},
			{
				name:    "explicit negative batch_size",
				server:  map[string]any{"batch_size": -1},
				wantErr: "batch_size",
			},
			{
				name:    "explicit zero concurrency",
				server:  map[string]any{"concurrency": 0},
				wantErr: "concurrency",
			},
			{
				name:    "explicit negative max_retries",
				server:  map[string]any{"max_retries": -1},
				wantErr: "max_retries",
			},
			{
				name:    "explicit zero timeout",
				server:  map[string]any{"timeout": "0s"},
				wantErr: "timeout",
			},
			{
				name: "Ollama CPU fallback without v1 endpoint",
				server: map[string]any{
					"endpoint":            "http://localhost:11434/openai",
					"ollama_cpu_fallback": true,
				},
				wantErr: "ollama_cpu_fallback requires an endpoint ending in /v1",
			},
			{
				name: "relative endpoint",
				server: map[string]any{
					"endpoint": "/v1",
				},
				wantErr: "[vector.embeddings.servers.local] embed endpoint must use http or https",
			},
			{
				name:    "explicit zero backstop_interval",
				embed:   map[string]any{"backstop_interval": "0s"},
				wantErr: "use a negative value to disable",
			},
		}
		for _, tt := range tests {
			t.Run(tt.name, func(t *testing.T) {
				local := map[string]any{"endpoint": "http://localhost:11434/v1"}
				maps.Copy(local, tt.server)
				vector := map[string]any{
					"enabled": true,
					"embeddings": map[string]any{
						"model":     "nomic-embed-text",
						"dimension": 768,
						"servers":   map[string]any{"local": local},
					},
				}
				if tt.embed != nil {
					vector["embed"] = tt.embed
				}
				err := loadMinimalErrWithConfig(t, map[string]any{"vector": vector})
				require.Error(t, err)
				assert.Contains(t, err.Error(), tt.wantErr)
			})
		}
	})
}

// TestVectorConfigTOMLLoadUnknownKeys covers #1866: keys under [vector] that
// no config field decodes loaded without error and were then dropped. A
// max_batch_tokens written under [vector.embeddings] instead of the per-server
// table left builds at the default batch size with no diagnostic.
func TestVectorConfigTOMLLoadUnknownKeys(t *testing.T) {
	serverOnly := []struct {
		key   string
		value any
	}{
		{"endpoint", "http://localhost:11434/v1"},
		{"ollama_cpu_fallback", true},
		{"api_key_env", "OPENAI_API_KEY"},
		{"batch_size", 8},
		{"max_batch_tokens", 32768},
		{"concurrency", 4},
		{"timeout", "300s"},
		{"max_retries", 1},
	}
	for _, tt := range serverOnly {
		t.Run(tt.key+" in the parent table fails to load", func(t *testing.T) {
			embeddings := map[string]any{
				"model":                "nomic-embed-text",
				"dimension":            768,
				"model_context_tokens": 32000,
				"servers":              minimalServers(),
			}
			embeddings[tt.key] = tt.value
			err := loadMinimalErrWithConfig(t, map[string]any{
				"vector": map[string]any{
					"enabled":    true,
					"embeddings": embeddings,
				},
			})
			require.Error(t, err)
			assert.Contains(t, err.Error(), tt.key)
			assert.Contains(t, err.Error(), "[vector.embeddings.servers.<name>]")
		})
	}

	unknown := []struct {
		name string
		// place writes the unknown key into an otherwise valid section.
		place func(vector, embeddings, server map[string]any)
		want  string
	}{
		{
			name: "misspelled enabled key",
			place: func(vector, _, _ map[string]any) {
				delete(vector, "enabled")
				vector["enabeld"] = true
			},
			want: "vector.enabeld",
		},
		{
			name: "misspelled key under vector",
			place: func(vector, _, _ map[string]any) {
				vector["include_automatd"] = true
			},
			want: "vector.include_automatd",
		},
		{
			name: "misspelled key under vector.embeddings",
			place: func(_, embeddings, _ map[string]any) {
				embeddings["model_context_token"] = 32000
			},
			want: "vector.embeddings.model_context_token",
		},
		{
			name: "misspelled key in a server table",
			place: func(_, _, server map[string]any) {
				server["max_batch_token"] = 32768
			},
			want: "vector.embeddings.servers.local.max_batch_token",
		},
	}
	for _, tt := range unknown {
		t.Run(tt.name+" fails to load", func(t *testing.T) {
			server := map[string]any{"endpoint": "http://localhost:11434/v1"}
			embeddings := map[string]any{
				"model":     "nomic-embed-text",
				"dimension": 768,
				"servers":   map[string]any{"local": server},
			}
			vector := map[string]any{"enabled": true, "embeddings": embeddings}
			tt.place(vector, embeddings, server)
			err := loadMinimalErrWithConfig(t, map[string]any{"vector": vector})
			require.Error(t, err)
			assert.Contains(t, err.Error(), tt.want)
			assert.Contains(t, err.Error(), "unknown config key")
		})
	}

	t.Run("unknown key outside vector still loads", func(t *testing.T) {
		cfg := loadMinimalWithConfig(t, map[string]any{
			"not_a_real_key": true,
			"vector": map[string]any{
				"enabled": true,
				"embeddings": map[string]any{
					"model":     "nomic-embed-text",
					"dimension": 768,
					"servers":   minimalServers(),
				},
			},
		})
		assert.True(t, cfg.Vector.Enabled)
	})

	t.Run("correctly placed max_batch_tokens still applies", func(t *testing.T) {
		cfg := loadMinimalWithConfig(t, map[string]any{
			"vector": map[string]any{
				"enabled": true,
				"embeddings": map[string]any{
					"model":                "nomic-embed-text",
					"dimension":            768,
					"model_context_tokens": 32000,
					"servers": map[string]any{
						"local": map[string]any{
							"endpoint":         "http://localhost:11434/v1",
							"max_batch_tokens": 120000,
						},
					},
				},
			},
		})
		assert.Equal(t, 120000, cfg.Vector.Embeddings.Servers["local"].MaxBatchTokens)
	})

	t.Run("no max_batch_tokens anywhere is unaffected", func(t *testing.T) {
		cfg := loadMinimalWithConfig(t, map[string]any{
			"vector": map[string]any{
				"enabled": true,
				"embeddings": map[string]any{
					"model":     "nomic-embed-text",
					"dimension": 768,
					"servers":   minimalServers(),
				},
			},
		})
		assert.Zero(t, cfg.Vector.Embeddings.Servers["local"].MaxBatchTokens)
	})

	t.Run("disabled section with a misplaced key fails to load", func(t *testing.T) {
		err := loadMinimalErrWithConfig(t, map[string]any{
			"vector": map[string]any{
				"enabled": false,
				"embeddings": map[string]any{
					"max_batch_tokens": 32768,
				},
			},
		})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "max_batch_tokens")
		assert.Contains(t, err.Error(), "[vector.embeddings.servers.<name>]")
	})
}

// requireAPIKey returns a server's API key, failing the test when it cannot
// be read.
func requireAPIKey(t *testing.T, server interface{ APIKey() (string, error) }) string {
	t.Helper()
	key, err := server.APIKey()
	require.NoError(t, err)
	return key
}

func TestVectorConfigAgents(t *testing.T) {
	for _, agents := range [][]string{{}, {"claude", "codex"}} {
		cfg := loadMinimalWithConfig(t, map[string]any{"vector": map[string]any{"agents": agents}})
		assert.Equal(t, agents, cfg.Vector.Agents)
	}
	disabled := loadMinimalWithConfig(t, map[string]any{"vector": map[string]any{"agents": []string{"nope"}}})
	assert.Equal(t, []string{"nope"}, disabled.Vector.Agents)
	err := loadMinimalErrWithConfig(t, map[string]any{"vector": map[string]any{"enabled": true, "agents": []string{"nope"}}})
	require.ErrorContains(t, err, `unknown agent "nope"`)
	t.Run("stored agents", func(t *testing.T) {
		for _, def := range parser.Registry {
			for _, agent := range parser.ProviderStoredAgents(def.Type) {
				t.Run(string(agent), func(t *testing.T) {
					cfg := validVectorConfig()
					cfg.Agents = []string{string(agent)}
					require.NoError(t, cfg.Validate())
				})
			}
		}
	})
}

func TestVectorConfigRoles(t *testing.T) {
	for _, roles := range [][]string{{}, {"user"}, {"assistant", "user"}} {
		cfg := loadMinimalWithConfig(t, map[string]any{"vector": map[string]any{"roles": roles}})
		assert.Equal(t, roles, cfg.Vector.Roles)
	}
	err := loadMinimalErrWithConfig(t, map[string]any{"vector": map[string]any{"enabled": true, "roles": []string{"system"}}})
	require.ErrorContains(t, err, `unknown role "system"`)
}
