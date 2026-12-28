package clitest

import (
	"context"
	"encoding/json/v2"
	"fmt"
	"maps"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/storage"
	"go.kenn.io/agentsview/internal/vector"
	kitvec "go.kenn.io/kit/vector"
)

// FakeEmbedManager records every TryBuild call and returns scripted
// (started, err) results in order, repeating the last scripted result once
// the script is exhausted (default: started=true, err=nil).
type FakeEmbedManager struct {
	mu      sync.Mutex
	calls   []vector.BuildRequest
	Results []FakeTryBuildResult
	Paused  bool
}

type FakeTryBuildResult struct {
	Started bool
	Err     error
}

func (f *FakeEmbedManager) BuildState() (<-chan struct{}, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return nil, f.Paused
}

func (f *FakeEmbedManager) TryBuild(
	_ context.Context, req vector.BuildRequest,
) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, req)
	idx := len(f.calls) - 1
	if idx < len(f.Results) {
		r := f.Results[idx]
		return r.Started, r.Err
	}
	if len(f.Results) > 0 {
		r := f.Results[len(f.Results)-1]
		return r.Started, r.Err
	}
	return true, nil
}

func (f *FakeEmbedManager) CallCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.calls)
}

func (f *FakeEmbedManager) CallsSnapshot() []vector.BuildRequest {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]vector.BuildRequest(nil), f.calls...)
}

// WaitForSchedulerCondition polls cond until it is true or 2s pass, failing
// the test with msg otherwise. Avoids fixed sleeps that would either flake
// under load or slow the suite down needlessly.
func WaitForSchedulerCondition(t *testing.T, cond func() bool, msg string) {
	t.Helper()
	WaitForSchedulerConditionWithin(t, 2*time.Second, cond, msg)
}

func WaitForSchedulerConditionWithin(
	t *testing.T, timeout time.Duration, cond func() bool, msg string,
) {
	t.Helper()
	require.Eventually(t, cond, timeout, time.Millisecond, msg)
}

// VectorTestConfig returns a config.Config with a small-but-valid [vector]
// section (accepted by config.Validate) pointed at an embeddings endpoint
// that is never actually called in these tests — setupVectorServing only
// constructs the encoder, it does not exercise it.
func VectorTestConfig(dataDir string) config.Config {
	return config.Config{
		DataDir: dataDir,
		DBPath:  filepath.Join(dataDir, "sessions.db"),
		Vector: config.VectorConfig{
			Enabled: true,
			Embeddings: config.VectorEmbeddingsConfig{
				Model:         "test-model",
				Dimension:     3,
				MaxInputChars: 1000,
				Servers: map[string]config.VectorEmbeddingsServerConfig{
					"local": {
						Endpoint:    "http://127.0.0.1:1/v1",
						BatchSize:   10,
						Concurrency: 1,
						Timeout:     "5s",
						MaxRetries:  1,
					},
				},
			},
			Embed: config.VectorEmbedConfig{
				BackstopInterval: "24h",
				Recall:           true,
			},
		},
	}
}

// ListenLoopback opens a loopback listener on an OS-assigned port,
// returning it alongside the port so a caller can set cfg.Port to it
// before constructing the server: the host-check middleware validates
// the Host header against cfg.Host:cfg.Port exactly, so the request's
// destination port must be known up front rather than assigned by
// httptest.NewServer after the fact.
func ListenLoopback(t *testing.T) (net.Listener, int) {
	t.Helper()
	ln, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	require.NoError(t, err)
	return ln, ln.Addr().(*net.TCPAddr).Port
}

// StartTestServer serves handler on ln (already bound to the port cfg.Port
// was set to) and returns an *httptest.Server whose URL and lifecycle
// helpers work as usual.
func StartTestServer(t *testing.T, ln net.Listener, handler http.Handler) *httptest.Server {
	t.Helper()
	ts := httptest.NewUnstartedServer(handler)
	require.NoError(t, ts.Listener.Close())
	ts.Listener = ln
	ts.Start()
	t.Cleanup(ts.Close)
	return ts
}

// WriteEmbeddingsTestConfig writes a config.toml under dataDir with [vector]
// enabled and pointed at endpoint, using small-but-valid operational values
// so config.Validate accepts it.
func WriteEmbeddingsTestConfig(t *testing.T, dataDir, endpoint string) {
	t.Helper()
	WriteTestConfig(t, dataDir, fmt.Sprintf(`
[vector]
enabled = true

[vector.embeddings]
model = "test-model"
dimension = 3
max_input_chars = 1000

[vector.embeddings.servers.local]
endpoint = %q
batch_size = 10
timeout = "5s"
max_retries = 1
`, endpoint))
}

// NewEmbeddingsStubServer returns an httptest server that answers the
// OpenAI-compatible /embeddings endpoint with dimension-length vectors for
// every input, mirroring the shape internal/vector/encoder_test.go's stub
// uses.
func NewEmbeddingsStubServer(t *testing.T, dimension int) *httptest.Server {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet && r.URL.Path == "/api/ps" {
			http.NotFound(w, r)
			return
		}
		var req struct {
			Model string   `json:"model"`
			Input []string `json:"input"`
		}
		assert.NoError(t, json.UnmarshalRead(r.Body, &req))

		WriteEmbeddingsResponse(t, w, len(req.Input), dimension)
	}))
	t.Cleanup(server.Close)
	return server
}

func WriteEmbeddingsResponse(t *testing.T, w http.ResponseWriter, count, dimension int) {
	t.Helper()
	data := make([]map[string]any, count)
	for i := range data {
		values := make([]float32, dimension)
		for j := range values {
			values[j] = float32(i + 1)
		}
		data[i] = map[string]any{"index": i, "embedding": values}
	}
	w.Header().Set("Content-Type", "application/json")
	assert.NoError(t, json.MarshalWrite(w, map[string]any{"data": data}))
}

// RecipeProvider is a PostgreSQL-named replica that lists fixed generations.
type RecipeProvider struct {
	storage.Replica
	Gens    []storage.VectorGenerationInfo
	ListErr error
}

func (RecipeProvider) Name() string { return "pg" }

func (RecipeProvider) DisplayName() string { return "PostgreSQL" }

func (p RecipeProvider) VectorGenerations(
	context.Context, storage.ReplicaStore,
) ([]storage.VectorGenerationInfo, error) {
	return p.Gens, p.ListErr
}

func (RecipeProvider) OpenVectorSearcher(
	context.Context, storage.ReplicaStore, storage.VectorGenerationInfo, int,
	storage.VectorQueryEncoder,
) (db.VectorSearcher, string, error) {
	panic("not used by recipe adoption")
}

func PublishedRecipeConfig(model string) config.VectorEmbeddingsConfig {
	return config.VectorEmbeddingsConfig{
		Model: model, Dimension: 4, MaxInputChars: 8192,
		QueryPrefix: "query: ", DocumentPrefix: "passage: ", RequestDimensions: true,
	}
}

// PublishedRecipe is a generation row as a configured workstation's push
// publishes it. generation is vectors.VectorGeneration.
func PublishedRecipe(
	generation func(config.VectorEmbeddingsConfig) kitvec.Generation,
) storage.VectorGenerationInfo {
	gen := generation(PublishedRecipeConfig("published-model"))
	return storage.VectorGenerationInfo{
		Fingerprint: gen.Fingerprint(), Model: gen.Model, Dimension: gen.Dimensions,
		Params: maps.Clone(gen.Params),
	}
}

func DeploymentRecipeConfig() config.Config {
	return config.Config{
		Vector: config.VectorConfig{Embed: config.VectorEmbedConfig{BackstopInterval: "24h"}},
		DeploymentEmbeddings: &config.VectorEmbeddingsServerConfig{
			Endpoint: "http://embeddings.test/v1", BatchSize: 32, Concurrency: 4,
			Timeout: "30s", MaxRetries: 3,
		},
	}
}

// EnabledVectorConfig returns a minimal Config with [vector] enabled and a
// fresh DataDir, so the push source resolves a vectors.db path under a temp
// dir that no other test touches.
func EnabledVectorConfig(t *testing.T) config.Config {
	t.Helper()
	return config.Config{
		DataDir: t.TempDir(),
		Vector: config.VectorConfig{
			Enabled: true,
			Embeddings: config.VectorEmbeddingsConfig{
				Model:         "fake-model",
				Dimension:     4,
				MaxInputChars: 8192,
			},
		},
	}
}

// FakePushUnitSource is a vector.UnitSource that replays a fixed slice of
// units, enough to build a tiny active generation for the round-trip test.
type FakePushUnitSource struct {
	Units []db.EmbeddableUnit
}

func (f FakePushUnitSource) ScanEmbeddableUnits(
	_ context.Context, _ string, _ bool, _ []string, _ int, fn func(db.EmbeddableUnit) error,
) (string, error) {
	for _, u := range f.Units {
		if err := fn(u); err != nil {
			return "", err
		}
	}
	return "2024-01-01T00:00:03Z", nil
}

// FakePushEncoder returns a deterministic 4-dimensional encoder matching the
// gen dimension the round-trip test builds with.
func FakePushEncoder() kitvec.EncodeFunc {
	return func(_ context.Context, texts []string) ([][]float32, error) {
		out := make([][]float32, len(texts))
		for i := range texts {
			out[i] = []float32{1, 0, 0, 0}
		}
		return out, nil
	}
}

// PushUnitSource returns the fixed unit set the push-source tests build
// their vectors.db from: two sessions, three documents.
func PushUnitSource() FakePushUnitSource {
	return FakePushUnitSource{Units: []db.EmbeddableUnit{
		{SessionID: "session-1", Kind: "user", SourceUUID: "u1", Content: "hello"},
		{
			SessionID: "session-1", Kind: "run", SourceUUID: "a1",
			Ordinal: 1, OrdinalEnd: 2, Content: "first\n\nsecond",
			Offsets: []db.UnitOffset{{Ordinal: 1}, {Ordinal: 2, RuneStart: 7, ByteStart: 7}},
		},
		{SessionID: "session-2", Kind: "user", SourceUUID: "u2", Content: "world"},
	}}
}
