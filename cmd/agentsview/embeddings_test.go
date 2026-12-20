package main

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kit/daemon"
	"go.kenn.io/kit/embedclient"
	"go.kenn.io/kit/embedconfig"
	"go.kenn.io/kit/safefileio"
	kitvec "go.kenn.io/kit/vector"
	"go.kenn.io/kit/vector/sqlitevec"

	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/dbtest"
	"go.kenn.io/agentsview/internal/testutil"
	"go.kenn.io/agentsview/internal/vector"
)

// writeEmbeddingsTestConfig writes a config.toml under dataDir with [vector]
// enabled and pointed at endpoint, using small-but-valid operational values
// so config.Validate accepts it.
func writeEmbeddingsTestConfig(t *testing.T, dataDir, endpoint string) {
	t.Helper()
	writeTestConfig(t, dataDir, fmt.Sprintf(`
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

// newEmbeddingsStubServer returns an httptest server that answers the
// OpenAI-compatible /embeddings endpoint with dimension-length vectors for
// every input, mirroring the shape internal/vector/encoder_test.go's stub
// uses.
func newEmbeddingsStubServer(t *testing.T, dimension int) *httptest.Server {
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

		writeEmbeddingsResponse(t, w, len(req.Input), dimension)
	}))
	t.Cleanup(server.Close)
	return server
}

func writeEmbeddingsResponse(t *testing.T, w http.ResponseWriter, count, dimension int) {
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

// seedEmbeddableArchive creates sessions.db at cfg's default path with one
// session carrying one user and one assistant message, both eligible for
// embedding.
func seedEmbeddableArchive(t *testing.T, dataDir string) {
	t.Helper()
	d := dbtest.OpenTestDBAt(t, filepath.Join(dataDir, "sessions.db"))
	// Three messages but only TWO embeddable units: the user message plus
	// the contiguous assistant run [1,2]. Tests asserting document counts
	// against this seed are therefore discriminating between unit-grouped
	// and per-message counting.
	dbtest.SeedSessionWithMessages(t, d, "sess-1", "proj", []db.Message{
		dbtest.UserMsg("sess-1", 0, "hello there"),
		dbtest.AsstMsg("sess-1", 1, "hi back"),
		dbtest.AsstMsg("sess-1", 2, "and a follow-up thought"),
	})
}

// seedEmbeddableArchiveWithAutomated seeds the same normal session
// seedEmbeddableArchive does, plus one automated session with one
// embeddable message, for the include-automated scope tests.
func seedEmbeddableArchiveWithAutomated(t *testing.T, dataDir string) {
	t.Helper()
	d := dbtest.OpenTestDBAt(t, filepath.Join(dataDir, "sessions.db"))
	dbtest.SeedSessionWithMessages(t, d, "sess-1", "proj", []db.Message{
		dbtest.UserMsg("sess-1", 0, "hello there"),
		dbtest.AsstMsg("sess-1", 1, "hi back"),
		dbtest.AsstMsg("sess-1", 2, "and a follow-up thought"),
	})
	dbtest.SeedSessionWithMessages(t, d, "sess-auto", "proj", []db.Message{
		dbtest.UserMsg("sess-auto", 0, "roborev output"),
	}, func(s *db.Session) { s.IsAutomated = true })
}

// TestVectorGenerationParams asserts vectorGeneration's Params map carries
// exactly the three run_v1 fingerprint keys the plan requires, with
// chunk_overlap_chars derived from vector.ChunkOverlap so a future change to
// that formula cannot silently drift from the fingerprint. Empty affixes must
// be absent from the map (not present as ""), so configs written before these
// keys existed keep their fingerprints; non-empty affixes cut a new generation.
func TestVectorGenerationParams(t *testing.T) {
	c := config.VectorEmbeddingsConfig{
		Model:         "test-model",
		Dimension:     3,
		MaxInputChars: 4000,
	}

	gen := vectorGeneration(c)

	assert.Equal(t, "test-model", gen.Model)
	assert.Equal(t, 3, gen.Dimensions)
	assert.Equal(t, map[string]string{
		"max_input_chars":     "4000",
		"doc_unit_scheme":     "run_v1",
		"chunk_overlap_chars": strconv.Itoa(vector.ChunkOverlap(4000)),
	}, gen.Params)
	baselineFingerprint := gen.Fingerprint()

	c.InputSuffix = "<|endoftext|>"
	gen = vectorGeneration(c)
	assert.Equal(t, map[string]string{
		"max_input_chars":     "4000",
		"doc_unit_scheme":     "run_v1",
		"chunk_overlap_chars": strconv.Itoa(vector.ChunkOverlap(4000)),
		"input_suffix":        "<|endoftext|>",
	}, gen.Params)
	assert.NotEqual(t, baselineFingerprint, gen.Fingerprint(),
		"adding an input suffix cuts a new generation")

	suffixFingerprint := gen.Fingerprint()
	c.QueryPrefix = "task: search result | query: "
	gen = vectorGeneration(c)
	assert.Equal(t, map[string]string{
		"max_input_chars":     "4000",
		"doc_unit_scheme":     "run_v1",
		"chunk_overlap_chars": strconv.Itoa(vector.ChunkOverlap(4000)),
		"input_suffix":        "<|endoftext|>",
		"query_prefix":        "task: search result | query: ",
	}, gen.Params)
	assert.NotEqual(t, suffixFingerprint, gen.Fingerprint(),
		"adding a query prefix cuts a new generation")

	queryFingerprint := gen.Fingerprint()
	c.DocumentPrefix = "title: none | text: "
	gen = vectorGeneration(c)
	assert.Equal(t, map[string]string{
		"max_input_chars":     "4000",
		"doc_unit_scheme":     "run_v1",
		"chunk_overlap_chars": strconv.Itoa(vector.ChunkOverlap(4000)),
		"input_suffix":        "<|endoftext|>",
		"query_prefix":        "task: search result | query: ",
		"document_prefix":     "title: none | text: ",
	}, gen.Params)
	assert.NotEqual(t, queryFingerprint, gen.Fingerprint(),
		"adding a document prefix cuts a new generation")

	// request_dimensions follows the same only-when-set rule, and enabling it
	// must change the fingerprint even at an unchanged dimension value, so
	// the staleness gate forces a rebuild before reduced query vectors are
	// compared against native-dimension stored vectors.
	nativeFingerprint := gen.Fingerprint()
	c.RequestDimensions = true
	gen = vectorGeneration(c)
	assert.Equal(t, map[string]string{
		"max_input_chars":     "4000",
		"doc_unit_scheme":     "run_v1",
		"chunk_overlap_chars": strconv.Itoa(vector.ChunkOverlap(4000)),
		"input_suffix":        "<|endoftext|>",
		"query_prefix":        "task: search result | query: ",
		"document_prefix":     "title: none | text: ",
		"request_dimensions":  "true",
	}, gen.Params)
	assert.NotEqual(t, nativeFingerprint, gen.Fingerprint(),
		"enabling request_dimensions cuts a new generation")
}

func TestNewVectorEncoderWiresOllamaCPUFallback(t *testing.T) {
	var nativeCalls, cpuCalls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/v1/embeddings":
			assert.NoError(t, json.MarshalWrite(w, map[string]any{
				"data": []map[string]any{{
					"index": 0, "embedding": []float32{0, 0, 0},
				}},
			}))
		case "/api/embed":
			nativeCalls.Add(1)
			var request struct {
				Options map[string]any `json:"options"`
			}
			assert.NoError(t, json.UnmarshalRead(r.Body, &request))
			if request.Options == nil {
				assert.NoError(t, json.MarshalWrite(w, map[string]any{
					"model":      "test-model",
					"embeddings": [][]float32{{0, 0, 0}},
				}))
				return
			}
			cpuCalls.Add(1)
			assert.NoError(t, json.MarshalWrite(w, map[string]any{
				"model":      "test-model",
				"embeddings": [][]float32{{1, 2, 3}},
			}))
		case "/api/ps":
			assert.NoError(t, json.MarshalWrite(w, map[string]any{"models": []any{}}))
		default:
			assert.Fail(t, "unexpected request path", r.URL.Path)
			return
		}
	}))
	defer srv.Close()

	enc, err := newVectorEncoder(config.VectorEmbeddingsConfig{
		Model:     "test-model",
		Dimension: 3,
		Servers: map[string]config.VectorEmbeddingsServerConfig{
			"local": {
				Endpoint:          srv.URL + "/v1",
				Timeout:           "1s",
				MaxRetries:        1,
				OllamaCPUFallback: true,
			},
		},
	}, "local", embedconfig.RoleDocument, false)
	require.NoError(t, err)

	out, err := enc.Encode(t.Context(), []string{"alpha"})
	require.NoError(t, err)
	assert.Equal(t, [][]float32{{1, 2, 3}}, out)
	assert.Equal(t, int32(3), nativeCalls.Load())
	assert.Equal(t, int32(1), cpuCalls.Load())
}

type countingEmbeddingSource struct {
	*db.DB
	scans int
}

func (s *countingEmbeddingSource) ScanEmbeddableUnits(ctx context.Context, since string, automated bool, agents []string, maxRunes int, fn func(db.EmbeddableUnit) error) (string, error) {
	s.scans++
	return s.DB.ScanEmbeddableUnits(ctx, since, automated, agents, maxRunes, fn)
}

func TestVectorManagerRemoteOutageAndDeletion(t *testing.T) {
	var down atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if down.Load() {
			conn, _, err := w.(http.Hijacker).Hijack()
			if err == nil {
				_ = conn.Close()
			}
			return
		}
		var request struct {
			Input []string `json:"input"`
		}
		if !assert.NoError(t, json.UnmarshalRead(r.Body, &request)) {
			return
		}
		writeEmbeddingsResponse(t, w, len(request.Input), 3)
	}))
	t.Cleanup(srv.Close)
	cfg := config.VectorEmbeddingsConfig{Model: "test-model", Dimension: 3, DefaultServer: "local", Servers: map[string]config.VectorEmbeddingsServerConfig{
		"local": {Endpoint: srv.URL + "/v1", Timeout: "1s", MaxRetries: 1},
	}}
	encoders, err := vectorDocumentEncoderSet(cfg)
	require.NoError(t, err)
	archive := dbtest.OpenTestDB(t)
	dbtest.SeedSessionWithMessages(t, archive, "gone", "project", []db.Message{dbtest.UserMsg("gone", 0, "deleted text")})
	src := &countingEmbeddingSource{DB: archive}
	ix, err := vector.Open(t.Context(), filepath.Join(t.TempDir(), "vectors.db"), false, 1000)
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, ix.Close()) })
	m := vector.NewManager(ix, src, encoders, vectorGeneration(cfg))
	_, err = m.TryBuild(t.Context(), vector.BuildRequest{})
	require.NoError(t, err)
	down.Store(true)
	dbtest.SeedSessionWithMessages(t, archive, "new", "project", []db.Message{dbtest.UserMsg("new", 0, "new text")})
	_, err = m.TryBuild(t.Context(), vector.BuildRequest{})
	require.Error(t, err)
	before := src.scans
	_, err = m.TryBuild(t.Context(), vector.BuildRequest{})
	require.Error(t, err)
	assert.Equal(t, before, src.scans)
	deleted, err := archive.DeleteParserExcludedSessions(t.Context(), []string{"gone"})
	require.NoError(t, err)
	require.Equal(t, 1, deleted)
	_, err = m.TryBuild(t.Context(), vector.BuildRequest{})
	require.Error(t, err)
	down.Store(false)
	hits, err := ix.Search(t.Context(), encoders.ByName["local"].Encode, "deleted text", 10)
	require.NoError(t, err)
	for _, hit := range hits {
		assert.NotEqual(t, "gone", hit.SessionID)
	}
	_, err = m.TryBuild(t.Context(), vector.BuildRequest{})
	require.NoError(t, err)
	hits, err = ix.Search(t.Context(), encoders.ByName["local"].Encode, "new text", 10)
	require.NoError(t, err)
	assert.NotEmpty(t, hits)
}

func TestVectorEncoderPrepareFailsWhileServerDown(t *testing.T) {
	var calls atomic.Int32
	var mode atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		switch mode.Load() {
		case 1:
			conn, _, err := w.(http.Hijacker).Hijack()
			if err == nil {
				_ = conn.Close()
			}
		case 2:
			http.Error(w, "bad request", http.StatusBadRequest)
		case 4:
			http.Error(w, "server error", http.StatusInternalServerError)
		case 5:
			http.Error(w, "rate limited", http.StatusTooManyRequests)
		case 3:
			if calls.Load() <= 2 {
				http.Error(w, "rate limited", http.StatusTooManyRequests)
				return
			}
			fallthrough
		default:
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"data":[{"index":0,"embedding":[1,2,3]}]}`)
		}
	}))
	t.Cleanup(srv.Close)
	set, err := vectorDocumentEncoderSet(config.VectorEmbeddingsConfig{
		Model: "test-model", Dimension: 3, DefaultServer: "local",
		Servers: map[string]config.VectorEmbeddingsServerConfig{
			"local": {Endpoint: srv.URL + "/v1", Timeout: "1s", MaxRetries: 3},
		},
	})
	require.NoError(t, err)
	enc := set.ByName["local"]
	require.NotNil(t, enc.Prepare)
	require.NoError(t, enc.Prepare(t.Context()))
	assert.Zero(t, calls.Load())

	mode.Store(1)
	_, err = enc.Encode(t.Context(), []string{"document"})
	require.Error(t, err)
	err = enc.Prepare(t.Context())
	_, ok := errors.AsType[*embedclient.TransportError](err)
	assert.True(t, ok)
	mode.Store(0)
	require.NoError(t, enc.Prepare(t.Context()))
	before := calls.Load()
	require.NoError(t, enc.Prepare(t.Context()))
	assert.Equal(t, before, calls.Load())

	mode.Store(1)
	_, err = enc.Encode(t.Context(), []string{"document"})
	require.Error(t, err)
	mode.Store(4)
	require.Error(t, enc.Prepare(t.Context()))
	require.Error(t, enc.Prepare(t.Context()))
	mode.Store(5)
	previousTimeout := vectorProbeTimeout
	vectorProbeTimeout = 20 * time.Millisecond
	err = enc.Prepare(t.Context())
	vectorProbeTimeout = previousTimeout
	require.Error(t, err)
	mode.Store(2)
	require.Error(t, enc.Prepare(t.Context()))
	require.Error(t, enc.Prepare(t.Context()))
	mode.Store(0)
	require.NoError(t, enc.Prepare(t.Context()))

	mode.Store(1)
	_, err = enc.Encode(t.Context(), []string{"document"})
	require.Error(t, err)
	mode.Store(3)
	calls.Store(0)
	require.NoError(t, enc.Prepare(t.Context()))
	assert.GreaterOrEqual(t, calls.Load(), int32(3))

	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, err = enc.Encode(ctx, []string{"document"})
	require.Error(t, err)
	before = calls.Load()
	require.NoError(t, enc.Prepare(t.Context()))
	assert.Equal(t, before, calls.Load())
}

func TestVectorDocumentEncoderSetWiresBuildTokenBudget(t *testing.T) {
	encoders, err := vectorDocumentEncoderSet(config.VectorEmbeddingsConfig{
		Model:              "voyage-4-large",
		Dimension:          1024,
		ModelContextTokens: 32000,
		DefaultServer:      "voyage",
		Servers: map[string]config.VectorEmbeddingsServerConfig{
			"voyage": {
				Endpoint:       "https://api.example.com/v1",
				BatchSize:      4,
				MaxBatchTokens: 120000,
				Concurrency:    2,
				Timeout:        "30s",
			},
		},
	})
	require.NoError(t, err)

	settings := encoders.ByName["voyage"].Settings
	assert.Equal(t, vector.EncodeSettings{
		BatchSize:          4,
		ModelContextTokens: 32000,
		MaxBatchTokens:     120000,
		Concurrency:        2,
	}, settings)
}

func TestVectorDocumentEncoderSetFillsLoopbackOllamaCPUSized(t *testing.T) {
	dataDir := testDataDir(t)
	writeTestConfig(t, dataDir, `
[vector]
enabled = true

[vector.embeddings]
model = "test-model"
dimension = 3

[vector.embeddings.servers.local]
endpoint = "http://localhost:11434/v1"
`)
	cfg, err := config.LoadMinimal()
	require.NoError(t, err)

	encoders, err := vectorDocumentEncoderSet(cfg.Vector.Embeddings)
	require.NoError(t, err)

	assert.Equal(t, vector.EncodeSettings{
		BatchSize:   8,
		Concurrency: 1,
	}, encoders.ByName["local"].Settings)
}

func TestRecallVectorGenerationExtendsExtractionFingerprint(t *testing.T) {
	cfg := config.VectorEmbeddingsConfig{
		Model: "embed-model", Dimension: 3, MaxInputChars: 4000,
	}

	oldGeneration := recallVectorGeneration(cfg, "extract-old")
	newGeneration := recallVectorGeneration(cfg, "extract-new")

	assert.Equal(t, "extract-old",
		oldGeneration.Params[vector.CorpusFingerprintParam])
	assert.Equal(t, "recall_entry_v2", oldGeneration.Params["doc_unit_scheme"])
	assert.NotEqual(t, oldGeneration.Fingerprint(), newGeneration.Fingerprint())
}

func TestVectorStoreSpecIncludesRecall(t *testing.T) {
	spec, err := vectorStoreSpec("recall")

	require.NoError(t, err)
	assert.Equal(t, vector.RecallIndexSpec(), spec)
}

// TestEmbeddingsDisabledReturnsError checks the management commands when
// vector search is disabled.
func TestEmbeddingsDisabledReturnsError(t *testing.T) {
	tests := []struct {
		name   string
		newCmd func() *cobra.Command
		args   []string
	}{
		{"list", newEmbeddingsListCommand, nil},
		{"activate", newEmbeddingsActivateCommand, []string{"1"}},
		{"retire", newEmbeddingsRetireCommand, []string{"1"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			testDataDir(t)

			cmd := tt.newCmd()
			var out bytes.Buffer
			cmd.SetOut(&out)
			cmd.SetArgs(tt.args)

			err := cmd.Execute()
			require.Error(t, err)
			assert.Equal(t,
				"vector search is not enabled: run 'agentsview index embeddings build' or turn it on in Settings → Embeddings → Turn on",
				err.Error())
		})
	}
}

// TestEmbeddingsListRendersTable seeds vectors.db directly with one
// generation (bypassing a full build) and asserts `embeddings list`
// renders it as a table with the documented columns and a
// fingerprint truncated to 12 characters.
func TestEmbeddingsListRendersTable(t *testing.T) {
	dataDir := testDataDir(t)
	writeEmbeddingsTestConfig(t, dataDir, "http://127.0.0.1:1")

	cfg, err := config.LoadMinimal()
	require.NoError(t, err)

	ctx := t.Context()
	ix, err := vector.Open(ctx, cfg.Vector.ResolvedDBPath(cfg.DataDir), false,
		cfg.Vector.Embeddings.MaxInputChars)
	require.NoError(t, err)
	fp, err := ix.EnsureGeneration(ctx, vectorGeneration(cfg.Vector.Embeddings), sqlitevec.StateActive)
	require.NoError(t, err)
	require.NoError(t, ix.Close())

	cmd := newEmbeddingsListCommand()
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetArgs(nil)
	require.NoError(t, cmd.Execute())

	lines := strings.Split(strings.TrimSpace(out.String()), "\n")
	require.Len(t, lines, 2, "expected a header line and one generation row, got: %q", out.String())
	assert.Contains(t, lines[0], "STORE")
	assert.Contains(t, lines[0], "ID")
	assert.Contains(t, lines[0], "STATE")
	assert.Contains(t, lines[0], "MODEL")
	assert.Contains(t, lines[0], "DIM")
	assert.Contains(t, lines[0], "EMBEDDED")
	assert.Contains(t, lines[0], "MISSING")
	assert.Contains(t, lines[0], "FINGERPRINT")

	assert.Contains(t, lines[1], "messages")
	assert.Contains(t, lines[1], "active")
	assert.Contains(t, lines[1], "test-model")
	assert.Contains(t, lines[1], truncateFingerprint(fp))
	assert.NotContains(t, lines[1], fp, "fingerprint column must be truncated to 12 chars")
}

// TestEmbeddingsUnknownStoreFails asserts an unrecognized --store value
// fails fast with the known-stores list, before any config-driven daemon
// detection or vectors.db access.
func TestEmbeddingsUnknownStoreFails(t *testing.T) {
	dataDir := testDataDir(t)
	writeEmbeddingsTestConfig(t, dataDir, "http://127.0.0.1:1")

	err := runEmbeddingsList(t.Context(), io.Discard, false, "bogus")
	require.Error(t, err)
	assert.Contains(t, err.Error(), `unknown embedding store "bogus"`)
	assert.Contains(t, err.Error(), "messages")
}

// TestEmbeddingsListShowsStoreColumn asserts `embeddings list --store
// messages` renders the STORE column stamped with the resolved store name.
func TestEmbeddingsListShowsStoreColumn(t *testing.T) {
	dataDir := testDataDir(t)
	writeEmbeddingsTestConfig(t, dataDir, "http://127.0.0.1:1")

	cfg, err := config.LoadMinimal()
	require.NoError(t, err)
	ctx := t.Context()
	ix, err := vector.Open(ctx, cfg.Vector.ResolvedDBPath(cfg.DataDir), false,
		cfg.Vector.Embeddings.MaxInputChars)
	require.NoError(t, err)
	_, err = ix.EnsureGeneration(ctx, vectorGeneration(cfg.Vector.Embeddings), sqlitevec.StateActive)
	require.NoError(t, err)
	require.NoError(t, ix.Close())

	var buf bytes.Buffer
	require.NoError(t, runEmbeddingsList(t.Context(), &buf, false, "messages"))
	assert.Contains(t, buf.String(), "STORE")
	assert.Contains(t, buf.String(), "messages")
}

// TestEmbeddingsListJSONFormat asserts `embeddings list --format json`
// wraps the generation list in the same {"generations": [...]} shape the
// Task 14 HTTP endpoint uses.
func TestEmbeddingsListJSONFormat(t *testing.T) {
	for _, tc := range []struct {
		name     string
		stale    bool
		endpoint string
	}{
		{name: "current", endpoint: "http://127.0.0.1:1"},
		{name: "stale", stale: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dataDir := testDataDir(t)
			writeEmbeddingsTestConfig(t, dataDir, "http://127.0.0.1:1")
			cfg, err := config.LoadMinimal()
			require.NoError(t, err)
			generationConfig := cfg.Vector.Embeddings
			if tc.stale {
				generationConfig.QueryPrefix = "old query: "
			}
			ix, err := vector.Open(t.Context(), cfg.Vector.ResolvedDBPath(cfg.DataDir), false, cfg.Vector.Embeddings.MaxInputChars)
			require.NoError(t, err)
			_, err = ix.EnsureGeneration(t.Context(), vectorGeneration(generationConfig), sqlitevec.StateActive)
			require.NoError(t, err)
			require.NoError(t, ix.Close())
			cmd := newEmbeddingsListCommand()
			var out bytes.Buffer
			cmd.SetOut(&out)
			cmd.SetArgs([]string{"--format", "json"})
			require.NoError(t, cmd.Execute())
			var body struct {
				Generations []vector.GenerationInfo `json:"generations"`
			}
			require.NoError(t, json.Unmarshal(out.Bytes(), &body))
			require.Len(t, body.Generations, 1)
			assert.Equal(t, "active", body.Generations[0].State)
			assert.Equal(t, "messages", body.Generations[0].Store)
			assert.Equal(t, tc.endpoint, body.Generations[0].SearchEndpoint)
		})
	}
}

// TestEmbeddingsListEmptyIndexReturnsNoRows asserts `embeddings list`
// against a data dir where vectors.db was never built prints only the
// header, without erroring.
func TestEmbeddingsListEmptyIndexReturnsNoRows(t *testing.T) {
	dataDir := testDataDir(t)
	writeEmbeddingsTestConfig(t, dataDir, "http://127.0.0.1:1")

	cmd := newEmbeddingsListCommand()
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetArgs(nil)
	require.NoError(t, cmd.Execute())

	lines := strings.Split(strings.TrimSpace(out.String()), "\n")
	require.Len(t, lines, 1, "expected only the header line, got: %q", out.String())
}

func TestDirectListGenerationsReturnsEmptyForUnbuiltSelectedStore(t *testing.T) {
	for _, tc := range []struct {
		name  string
		built vector.IndexSpec
		list  vector.IndexSpec
	}{
		{name: "message only", built: vector.MessageIndexSpec(), list: vector.RecallIndexSpec()},
		{name: "recall only", built: vector.RecallIndexSpec(), list: vector.MessageIndexSpec()},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dataDir := t.TempDir()
			cfg := vectorTestConfig(dataDir)
			ix, err := vector.OpenSpec(
				t.Context(), cfg.Vector.ResolvedDBPath(dataDir), tc.built,
				false, cfg.Vector.Embeddings.MaxInputChars,
			)
			require.NoError(t, err)
			require.NoError(t, ix.Close())

			generations, err := directListGenerations(t.Context(), cfg, tc.list, false)

			require.NoError(t, err)
			assert.Empty(t, generations)
		})
	}
}

// TestEmbeddingsBuildDirectEndToEnd seeds a temp archive with one user
// message and a two-message assistant run (two embeddable units), points
// [vector.embeddings] at an httptest OpenAI-compatible stub, and asserts the
// direct build path embeds both units and prints the exact final summary and
// activation line.
func TestEmbeddingsBuildDirectEndToEnd(t *testing.T) {
	dataDir := testDataDir(t)
	stub := newEmbeddingsStubServer(t, 3)
	defer stub.Close()
	writeEmbeddingsTestConfig(t, dataDir, stub.URL+"/v1")
	seedEmbeddableArchive(t, dataDir)

	cmd := newEmbeddingsBuildCommand()
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetArgs(nil)
	require.NoError(t, cmd.Execute())

	assert.Contains(t, out.String(), "Embedded 2 documents (2 chunks), skipped 0, stale 0")
	assert.Contains(t, out.String(), "Generation activated.")
}

func TestImportedOnlyRecallEmbeddingsBuildAndVectorQueryEndToEnd(t *testing.T) {
	dataDir := testDataDir(t)
	stub := newEmbeddingsStubServer(t, 3)
	defer stub.Close()
	writeEmbeddingsTestConfig(t, dataDir, stub.URL+"/v1")

	archivePath := filepath.Join(dataDir, "sessions.db")
	database, err := db.Open(t.Context(), archivePath)
	require.NoError(t, err)
	dbtest.SeedSession(t, database, "s1", "agentsview")
	_, err = database.InsertRecallEntry(t.Context(), db.RecallEntry{
		ID: "recall-entry", Type: "fact", Scope: "project", Status: "accepted",
		Title: "Database pool", Body: "Reuse idle connections.",
		Project: "agentsview", SourceSessionID: "s1",
		SourceRunID: "import-run", ExtractorMethod: "import-v1",
	})
	require.NoError(t, err)
	require.NoError(t, database.Close())

	cmd := newEmbeddingsBuildCommand()
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetArgs([]string{"--store", "recall"})
	require.NoError(t, cmd.Execute())
	assert.Contains(t, out.String(), "Embedded 1 documents (1 chunks)")

	database, err = db.Open(cmd.Context(), archivePath)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, database.Close()) })
	cfg, err := config.LoadMinimal()
	require.NoError(t, err)
	closeVector := installDirectVectorSearcher(t.Context(), cfg, database)
	require.NotNil(t, closeVector)
	t.Cleanup(func() { require.NoError(t, closeVector()) })

	page, err := database.QueryRecallEntries(t.Context(), db.RecallQuery{
		Text: "connection reuse", Mode: db.RecallQueryModeVector, Limit: 5,
	})
	require.NoError(t, err)
	require.Len(t, page.RecallEntries, 1)
	assert.Equal(t, "recall-entry", page.RecallEntries[0].ID)
}

// TestRoleAwarePrefixesReachBuildAndSearch exercises the user-visible role
// split through a real direct build, vectors.db, and SQLite semantic search.
// The embeddings server observes document-prefixed build inputs and a
// query-prefixed search input, with the shared suffix applied last. Changing
// any part of the input recipe makes search refuse the old generation
// without sending the query to the endpoint.
func TestRoleAwarePrefixesReachBuildAndSearch(t *testing.T) {
	dataDir := t.TempDir()
	seedEmbeddableArchive(t, dataDir)

	var mu sync.Mutex
	var captured []string
	stub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Input []string `json:"input"`
		}
		assert.NoError(t, json.UnmarshalRead(r.Body, &req))
		mu.Lock()
		captured = append(captured, req.Input...)
		mu.Unlock()

		data := make([]map[string]any, len(req.Input))
		for i := range req.Input {
			data[i] = map[string]any{
				"index": i, "embedding": []float32{1, 2, 3},
			}
		}
		w.Header().Set("Content-Type", "application/json")
		assert.NoError(t, json.MarshalWrite(w, map[string]any{"data": data}))
	}))
	defer stub.Close()

	cfg := vectorTestConfig(dataDir)
	server := cfg.Vector.Embeddings.Servers["local"]
	server.Endpoint = stub.URL + "/v1"
	cfg.Vector.Embeddings.Servers["local"] = server
	cfg.Vector.Embeddings.QueryPrefix = "query: "
	cfg.Vector.Embeddings.DocumentPrefix = "document: "
	cfg.Vector.Embeddings.InputSuffix = "<eos>"

	var buildOut bytes.Buffer
	require.NoError(t, runEmbeddingsBuildDirect(
		t.Context(), &buildOut, cfg, vector.BuildRequest{}))

	database := dbtest.OpenTestDBAt(t, filepath.Join(dataDir, "sessions.db"))
	closeVector := installDirectVectorSearcher(t.Context(), cfg, database)
	require.NotNil(t, closeVector)
	t.Cleanup(func() { require.NoError(t, closeVector()) })

	filter := db.ContentSearchFilter{
		Pattern:        "find greeting",
		Mode:           "semantic",
		Limit:          5,
		IncludeOneShot: true,
	}
	result, err := database.SearchContent(t.Context(), filter)
	require.NoError(t, err)
	require.NotEmpty(t, result.Matches,
		"semantic search should return the indexed session")

	capturedCount := func() int {
		mu.Lock()
		defer mu.Unlock()
		return len(captured)
	}
	mu.Lock()
	got := append([]string(nil), captured...)
	mu.Unlock()
	require.Len(t, got, 3, "two indexed units and one search query should be encoded")
	assert.Contains(t, got, "document: hello there<eos>")
	assert.Contains(t, got, "document: hi back\n\nand a follow-up thought<eos>")
	assert.Contains(t, got, "query: find greeting<eos>")

	for _, change := range []struct {
		name  string
		apply func(*config.VectorEmbeddingsConfig)
	}{
		{"query prefix", func(c *config.VectorEmbeddingsConfig) { c.QueryPrefix = "q: " }},
		{"document prefix", func(c *config.VectorEmbeddingsConfig) { c.DocumentPrefix = "d: " }},
		{"suffix", func(c *config.VectorEmbeddingsConfig) { c.InputSuffix = "" }},
		{"requested dimensions", func(c *config.VectorEmbeddingsConfig) { c.RequestDimensions = true }},
	} {
		t.Run("stale "+change.name, func(t *testing.T) {
			changed := cfg
			change.apply(&changed.Vector.Embeddings)
			closeChanged := installDirectVectorSearcher(t.Context(), changed, database)
			require.NotNil(t, closeChanged)
			t.Cleanup(func() { require.NoError(t, closeChanged()) })
			before := capturedCount()

			result, err := database.SearchContent(t.Context(), filter)
			require.ErrorIs(t, err, db.ErrSemanticUnavailable)
			assert.Empty(t, result.Matches)
			assert.Equal(t, before, capturedCount(),
				"a stale generation must be refused before the query is encoded")
		})
	}
}

func TestRunDirectBuildPrintsFailedAttemptResult(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "vectors.db")
	ix, err := vector.Open(ctx, path, false, 8192)
	require.NoError(t, err)
	defer ix.Close()
	gen := kitvec.Generation{Model: "fake-model", Dimensions: 4}
	src := testPushUnitSource()
	_, err = ix.Build(ctx, src, fakePushEncoder(), gen, vector.BuildOptions{})
	require.NoError(t, err)

	raw, err := sql.Open(vectorTestDriverName, path)
	require.NoError(t, err)
	var ordinal int64
	require.NoError(t, raw.QueryRowContext(ctx,
		`SELECT ordinal FROM message_vectors_generations WHERE gen_key = ?`,
		gen.Fingerprint()).Scan(&ordinal))
	_, err = raw.ExecContext(ctx, `UPDATE message_vectors_v`+strconv.FormatInt(ordinal, 10)+` SET embedding = ?`,
		make([]byte, 4*4))
	require.NoError(t, err)
	require.NoError(t, raw.Close())

	failingEncoder := func(context.Context, []string) ([][]float32, error) {
		return nil, &embedclient.APIError{StatusCode: http.StatusBadRequest, Reason: embedclient.ReasonInputTooLong}
	}
	m := vector.NewManager(ix, src, vector.EncoderSet{
		Default: "default",
		ByName: map[string]vector.ManagedEncoder{
			"default": {Encode: failingEncoder},
		},
	}, gen)

	var out bytes.Buffer
	err = runDirectBuild(ctx, &out, m, vector.BuildRequest{RepairInvalid: true})
	require.ErrorContains(t, err, "3 permanently rejected")
	status := m.Status()
	require.NotNil(t, status.LastResult)
	assert.True(t, status.LastResult.Repair.ScanComplete)
	assert.Equal(t, 3, status.LastResult.Repair.Failed)
	assert.Equal(t, 3, status.LastResult.Repair.Remaining)
	assert.True(t, status.LastResult.Repair.RemainingKnown)
	assert.Contains(t, out.String(), "Repair targets: 3 documents (3 chunks invalidated).")
	assert.Contains(t, out.String(), "Repair incomplete: 3 failed, 3 remaining.")
	assert.Contains(t, out.String(), "Embedded 0 documents (0 chunks), skipped 0, stale 0")

	mux := http.NewServeMux()
	mux.HandleFunc("/api/v1/embeddings/build", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusAccepted)
	})
	mux.HandleFunc("/api/v1/embeddings/status", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		assert.NoError(t, json.MarshalWrite(w, status))
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	var daemonOut bytes.Buffer
	err = buildViaDaemon(ctx, &daemonOut, embeddingsDaemonClient{baseURL: srv.URL},
		vector.BuildRequest{RepairInvalid: true})
	require.ErrorContains(t, err, "3 permanently rejected")
	assert.Contains(t, daemonOut.String(), "Repair incomplete: 3 failed, 3 remaining.")
}

func TestRunDirectBuildPrintsCommittedTargetsAfterScanFailure(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "vectors.db")
	ix, err := vector.Open(ctx, path, false, 8192)
	require.NoError(t, err)
	defer ix.Close()
	gen := kitvec.Generation{Model: "fake-model", Dimensions: 4}
	const documentCount = 129
	src := fakePushUnitSource{units: make([]db.EmbeddableUnit, 0, documentCount)}
	for i := range documentCount {
		id := fmt.Sprintf("doc-%03d", i)
		src.units = append(src.units, db.EmbeddableUnit{
			SessionID: "session-1", Kind: "user", SourceUUID: id,
			Ordinal: i, OrdinalEnd: i, Content: id,
		})
	}
	_, err = ix.Build(ctx, src, fakePushEncoder(), gen, vector.BuildOptions{})
	require.NoError(t, err)

	raw, err := sql.Open(vectorTestDriverName, path)
	require.NoError(t, err)
	var ordinal int64
	require.NoError(t, raw.QueryRowContext(ctx,
		`SELECT ordinal FROM message_vectors_generations WHERE gen_key = ?`,
		gen.Fingerprint()).Scan(&ordinal))
	_, err = raw.ExecContext(ctx, `UPDATE message_vectors_v`+strconv.FormatInt(ordinal, 10)+` SET embedding = ?`,
		make([]byte, 4*4))
	require.NoError(t, err)
	_, err = raw.ExecContext(ctx, `
CREATE TRIGGER fail_second_repair_batch
BEFORE INSERT ON message_vectors_repair_queue
WHEN NEW.doc_key = 'u:session-1:doc-128'
BEGIN
    SELECT RAISE(ABORT, 'injected later repair batch failure');
END`)
	require.NoError(t, err)
	require.NoError(t, raw.Close())

	m := vector.NewManager(ix, src, vector.EncoderSet{
		Default: "default",
		ByName: map[string]vector.ManagedEncoder{
			"default": {Encode: func(context.Context, []string) ([][]float32, error) {
				return nil, errors.New("scan failure must stop before refill")
			}},
		},
	}, gen)
	var out bytes.Buffer
	err = runDirectBuild(ctx, &out, m, vector.BuildRequest{RepairInvalid: true})
	require.ErrorContains(t, err, "injected later repair batch failure")
	status := m.Status()
	require.NotNil(t, status.LastResult)
	assert.True(t, status.LastResult.Repair.Scanned)
	assert.False(t, status.LastResult.Repair.ScanComplete)
	assert.Equal(t, 128, status.LastResult.Repair.Documents)
	assert.Equal(t, 128, status.LastResult.Repair.Remaining)
	assert.True(t, status.LastResult.Repair.RemainingKnown)
	assert.Contains(t, out.String(), "Repair targets: 128 documents (128 chunks invalidated).")
	assert.Contains(t, out.String(), "Repair scan incomplete.")
	assert.Contains(t, out.String(), "Repair incomplete: 0 failed, 128 remaining.")

	mux := http.NewServeMux()
	mux.HandleFunc("/api/v1/embeddings/build", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusAccepted)
	})
	mux.HandleFunc("/api/v1/embeddings/status", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		assert.NoError(t, json.MarshalWrite(w, status))
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	var daemonOut bytes.Buffer
	err = buildViaDaemon(ctx, &daemonOut, embeddingsDaemonClient{baseURL: srv.URL},
		vector.BuildRequest{RepairInvalid: true})
	require.ErrorContains(t, err, "injected later repair batch failure")
	assert.Contains(t, daemonOut.String(), "Repair scan incomplete.")
	assert.Contains(t, daemonOut.String(), "Repair incomplete: 0 failed, 128 remaining.")
}

// TestEmbeddingsBuildDirectPrintsProgress shrinks the direct path's
// progress ticker and releases the embeddings stub after observing progress,
// asserting at least one progress line in
// the documented format is printed before the final summary.
func TestEmbeddingsBuildDirectPrintsProgress(t *testing.T) {
	orig := directBuildProgressInterval
	directBuildProgressInterval = 5 * time.Millisecond
	t.Cleanup(func() { directBuildProgressInterval = orig })

	progress := make(chan struct{})
	var observed sync.Once
	dataDir := testDataDir(t)
	stub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Input []string `json:"input"`
		}
		assert.NoError(t, json.UnmarshalRead(r.Body, &req))
		select {
		case <-progress:
		case <-r.Context().Done():
			return
		}

		data := make([]map[string]any, len(req.Input))
		for i := range req.Input {
			data[i] = map[string]any{"index": i, "embedding": []float32{1, 2, 3}}
		}
		w.Header().Set("Content-Type", "application/json")
		assert.NoError(t, json.MarshalWrite(w, map[string]any{"data": data}))
	}))
	defer stub.Close()
	writeEmbeddingsTestConfig(t, dataDir, stub.URL+"/v1")
	seedEmbeddableArchive(t, dataDir)

	cmd := newEmbeddingsBuildCommand()
	var out bytes.Buffer
	cmd.SetOut(observedOutput{Writer: &out, observe: func(p []byte) {
		if bytes.Contains(p, []byte("progress: scanning archive")) {
			observed.Do(func() { close(progress) })
		}
	}})
	cmd.SetArgs(nil)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	require.NoError(t, cmd.ExecuteContext(ctx))

	// The scan-phase line is the deterministic progress signal here: the
	// build reports "scanning" until the stub's first encode call is released by observing that line. A chunk-counter line may or may not appear
	// depending on how quickly the build finishes after that first report.
	assert.Contains(t, out.String(),
		"progress: scanning archive for changed documents...",
		"a running build must print at least one progress line")
	assert.Contains(t, out.String(), "Embedded 2 documents (2 chunks), skipped 0, stale 0")
}

// TestPrintBuildProgressPhases pins per-phase progress rendering: the scan
// phase (and an empty phase from a daemon predating the scanning report)
// prints the scan line instead of a misleading "0/0 chunks", while the
// embedding phase prints chunk counters.
func TestPrintBuildProgressPhases(t *testing.T) {
	tests := []struct {
		name  string
		phase string
		done  int64
		total int64
		want  string
	}{
		{
			name: "scanning phase", phase: "scanning",
			want: "progress: scanning archive for changed documents...\n",
		},
		{
			name: "empty phase without totals treated as scanning", phase: "",
			want: "progress: scanning archive for changed documents...\n",
		},
		{
			name: "embedding phase with zero chunks", phase: "embedding",
			want: "progress: 0/0 chunks (0.0%)\n",
		},
		{
			name: "embedding phase with counters", phase: "embedding",
			done: 587, total: 6004,
			want: "progress: 587/6004 chunks (9.8%)\n",
		},
		{
			name: "totals without phase still print counters", phase: "",
			done: 1, total: 4,
			want: "progress: 1/4 chunks (25.0%)\n",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var out bytes.Buffer
			printBuildProgress(&out, tt.phase, tt.done, tt.total)
			assert.Equal(t, tt.want, out.String())
		})
	}
}

// TestBuildProgressPrinterDeduplicates pins that unchanged status between
// polls prints nothing: a long scan renders one scan line, not one per poll,
// and a stalled chunk counter is not repeated.
func TestBuildProgressPrinterDeduplicates(t *testing.T) {
	var out bytes.Buffer
	var p buildProgressPrinter
	p.print(&out, "scanning", 0, 0)
	p.print(&out, "scanning", 0, 0)
	p.print(&out, "scanning", 0, 0)
	p.print(&out, "embedding", 10, 40)
	p.print(&out, "embedding", 10, 40)
	p.print(&out, "embedding", 17, 40)
	assert.Equal(t,
		"progress: scanning archive for changed documents...\n"+
			"progress: 10/40 chunks (25.0%)\n"+
			"progress: 17/40 chunks (42.5%)\n",
		out.String())
}

// TestEmbeddingsBuildDirectConcurrentFlockFails asserts a second direct
// build invocation, run while another process (simulated by acquiring the
// lock in the test) holds vectors.write.lock, fails immediately with the
// write-lock-held error rather than racing the first build.
func TestEmbeddingsBuildDirectConcurrentFlockFails(t *testing.T) {
	dataDir := testDataDir(t)
	stub := newEmbeddingsStubServer(t, 3)
	defer stub.Close()
	writeEmbeddingsTestConfig(t, dataDir, stub.URL+"/v1")
	seedEmbeddableArchive(t, dataDir)

	held, err := tryAcquireNamedLock(dataDir, vectorsWriteLockFile)
	require.NoError(t, err)
	defer held.Close()

	cmd := newEmbeddingsBuildCommand()
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetArgs(nil)

	err = cmd.Execute()
	require.Error(t, err)
	assert.Contains(t, err.Error(), "held by another process")
	assert.Contains(t, err.Error(), vectorsWriteLockFile)
}

// TestEmbeddingsBuildFullRebuildPromptsAndAborts asserts --full-rebuild
// without --yes prints the exact confirmation prompt with the true
// embeddable-unit count (the seeded user message and the assistant run are
// one document each), and a "no" answer aborts without building.
func TestEmbeddingsBuildFullRebuildPromptsAndAborts(t *testing.T) {
	dataDir := testDataDir(t)
	stub := newEmbeddingsStubServer(t, 3)
	defer stub.Close()
	writeEmbeddingsTestConfig(t, dataDir, stub.URL+"/v1")
	seedEmbeddableArchive(t, dataDir)

	cmd := newEmbeddingsBuildCommand()
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetIn(strings.NewReader("n\n"))
	cmd.SetArgs([]string{"--full-rebuild"})
	require.NoError(t, cmd.Execute())

	assert.Contains(t, out.String(), "This re-embeds all 2 documents. Continue?")
	assert.Contains(t, out.String(), "Aborted.")
	assert.NotContains(t, out.String(), "Embedded")
}

// TestEmbeddingsBuildFullRebuildYesSkipsPrompt asserts --yes skips the
// confirmation prompt entirely and proceeds straight to the build.
func TestEmbeddingsBuildFullRebuildYesSkipsPrompt(t *testing.T) {
	dataDir := testDataDir(t)
	stub := newEmbeddingsStubServer(t, 3)
	defer stub.Close()
	writeEmbeddingsTestConfig(t, dataDir, stub.URL+"/v1")
	seedEmbeddableArchive(t, dataDir)

	cmd := newEmbeddingsBuildCommand()
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetArgs([]string{"--full-rebuild", "--yes"})
	require.NoError(t, cmd.Execute())

	assert.NotContains(t, out.String(), "Continue?")
	assert.Contains(t, out.String(), "Embedded 2 documents (2 chunks), skipped 0, stale 0")
}

// TestEmbeddingsBuildDirectExcludesAutomatedByDefault asserts the direct
// build path's default scope (no config include_automated, no
// --include-automated flag) never embeds an automated session's messages.
func TestEmbeddingsBuildDirectExcludesAutomatedByDefault(t *testing.T) {
	dataDir := testDataDir(t)
	stub := newEmbeddingsStubServer(t, 3)
	defer stub.Close()
	writeEmbeddingsTestConfig(t, dataDir, stub.URL+"/v1")
	seedEmbeddableArchiveWithAutomated(t, dataDir)

	cmd := newEmbeddingsBuildCommand()
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetArgs(nil)
	require.NoError(t, cmd.Execute())

	assert.Contains(t, out.String(), "Embedded 2 documents (2 chunks), skipped 0, stale 0",
		"the automated session's message must not be embedded by default")
}

// TestEmbeddingsBuildDirectIncludeAutomatedFlagOverridesConfig asserts
// --include-automated forces the automated session's message into the build
// even though [vector].include_automated defaults to false.
func TestEmbeddingsBuildDirectIncludeAutomatedFlagOverridesConfig(t *testing.T) {
	dataDir := testDataDir(t)
	stub := newEmbeddingsStubServer(t, 3)
	defer stub.Close()
	writeEmbeddingsTestConfig(t, dataDir, stub.URL+"/v1")
	seedEmbeddableArchiveWithAutomated(t, dataDir)

	cmd := newEmbeddingsBuildCommand()
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetArgs([]string{"--include-automated"})
	require.NoError(t, cmd.Execute())

	assert.Contains(t, out.String(), "Embedded 3 documents (3 chunks), skipped 0, stale 0",
		"--include-automated must embed the automated session's message too")
}

// TestEmbeddingsBuildDirectIncludeAutomatedConfigDefault asserts
// [vector].include_automated = true embeds automated sessions without
// needing the --include-automated flag on every build.
func TestEmbeddingsBuildDirectIncludeAutomatedConfigDefault(t *testing.T) {
	dataDir := testDataDir(t)
	stub := newEmbeddingsStubServer(t, 3)
	defer stub.Close()
	writeTestConfig(t, dataDir, fmt.Sprintf(`
[vector]
enabled = true
include_automated = true

[vector.embeddings]
model = "test-model"
dimension = 3
max_input_chars = 1000

[vector.embeddings.servers.local]
endpoint = %q
batch_size = 10
timeout = "5s"
max_retries = 1
`, stub.URL+"/v1"))
	seedEmbeddableArchiveWithAutomated(t, dataDir)

	cmd := newEmbeddingsBuildCommand()
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetArgs(nil)
	require.NoError(t, cmd.Execute())

	assert.Contains(t, out.String(), "Embedded 3 documents (3 chunks), skipped 0, stale 0")
}

// TestEmbeddingsBuildDirectIncludeAutomatedFlagFalseOverridesConfigTrue
// asserts --include-automated=false narrows the scope back down for this one
// build even when [vector].include_automated defaults to true: the parsed
// flag value must win, not just "the flag was passed forces true".
func TestEmbeddingsBuildDirectIncludeAutomatedFlagFalseOverridesConfigTrue(t *testing.T) {
	dataDir := testDataDir(t)
	stub := newEmbeddingsStubServer(t, 3)
	defer stub.Close()
	writeTestConfig(t, dataDir, fmt.Sprintf(`
[vector]
enabled = true
include_automated = true

[vector.embeddings]
model = "test-model"
dimension = 3
max_input_chars = 1000

[vector.embeddings.servers.local]
endpoint = %q
batch_size = 10
timeout = "5s"
max_retries = 1
`, stub.URL+"/v1"))
	seedEmbeddableArchiveWithAutomated(t, dataDir)

	cmd := newEmbeddingsBuildCommand()
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetArgs([]string{"--include-automated=false"})
	require.NoError(t, cmd.Execute())

	assert.Contains(t, out.String(), "Embedded 2 documents (2 chunks), skipped 0, stale 0",
		"--include-automated=false must exclude the automated session's message "+
			"even though the config default is true")
}

// TestEmbeddingsBuildIncludeAutomatedFlagThreadsToDaemonRequest drives the
// daemon build path and asserts --include-automated forces
// BuildRequest.IncludeAutomated to true in the request body, overriding the
// (default false) config value for this one build.
func TestEmbeddingsBuildIncludeAutomatedFlagThreadsToDaemonRequest(t *testing.T) {
	dataDir := testDataDir(t)
	writeEmbeddingsTestConfig(t, dataDir, "http://127.0.0.1:1")

	var gotIncludeAutomated atomic.Bool
	startEmbeddingsTestDaemon(t, dataDir, map[string]http.HandlerFunc{
		"POST /api/v1/embeddings/build": func(w http.ResponseWriter, r *http.Request) {
			var req vector.BuildRequest
			assert.NoError(t, json.UnmarshalRead(r.Body, &req))
			gotIncludeAutomated.Store(req.IncludeAutomated)
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusAccepted)
			_ = json.MarshalWrite(w, map[string]bool{"started": true})
		},
		"GET /api/v1/embeddings/status": func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_ = json.MarshalWrite(w, vector.BuildStatus{Running: false})
		},
	})

	cmd := newEmbeddingsBuildCommand()
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetArgs([]string{"--include-automated"})
	require.NoError(t, cmd.Execute())

	assert.True(t, gotIncludeAutomated.Load(), "--include-automated must pass through to the daemon")
}

func TestRecallEmbeddingsBuildNormalizesIncludeAutomatedForDaemon(t *testing.T) {
	dataDir := testDataDir(t)
	writeEmbeddingsTestConfig(t, dataDir, "http://127.0.0.1:1")

	var gotIncludeAutomated atomic.Bool
	startEmbeddingsTestDaemon(t, dataDir, map[string]http.HandlerFunc{
		"POST /api/v1/embeddings/build": func(w http.ResponseWriter, r *http.Request) {
			var req vector.BuildRequest
			assert.NoError(t, json.UnmarshalRead(r.Body, &req))
			gotIncludeAutomated.Store(req.IncludeAutomated)
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusAccepted)
			_ = json.MarshalWrite(w, map[string]bool{"started": true})
		},
		"GET /api/v1/embeddings/status": func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_ = json.MarshalWrite(w, vector.BuildStatus{Running: false})
		},
	})

	cmd := newEmbeddingsBuildCommand()
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetArgs([]string{"--store", "recall", "--include-automated"})
	require.NoError(t, cmd.Execute())

	assert.False(t, gotIncludeAutomated.Load(),
		"Recall has no automated-session scope and must normalize it")
}

// TestEmbeddingsBuildDaemonRequestDefaultsToConfigScope asserts that without
// --include-automated, the daemon request body still carries the resolved
// config value explicitly (true here), rather than silently falling back to
// the zero value the daemon's own (possibly different) config would use.
func TestEmbeddingsBuildDaemonRequestDefaultsToConfigScope(t *testing.T) {
	dataDir := testDataDir(t)
	writeTestConfig(t, dataDir, `
[vector]
enabled = true
include_automated = true

[vector.embeddings]
model = "test-model"
dimension = 3
max_input_chars = 1000

[vector.embeddings.servers.local]
endpoint = "http://127.0.0.1:1"
batch_size = 10
timeout = "5s"
max_retries = 1
`)

	var gotIncludeAutomated atomic.Bool
	startEmbeddingsTestDaemon(t, dataDir, map[string]http.HandlerFunc{
		"POST /api/v1/embeddings/build": func(w http.ResponseWriter, r *http.Request) {
			var req vector.BuildRequest
			assert.NoError(t, json.UnmarshalRead(r.Body, &req))
			gotIncludeAutomated.Store(req.IncludeAutomated)
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusAccepted)
			_ = json.MarshalWrite(w, map[string]bool{"started": true})
		},
		"GET /api/v1/embeddings/status": func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_ = json.MarshalWrite(w, vector.BuildStatus{Running: false})
		},
	})

	cmd := newEmbeddingsBuildCommand()
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetArgs(nil)
	require.NoError(t, cmd.Execute())

	assert.True(t, gotIncludeAutomated.Load(),
		"the CLI must resolve its local config's include_automated=true and send it explicitly")
}

// TestEmbeddingsRetireDirectRoundTrip builds an active generation directly,
// asserts retiring it without --force is refused with the manager's exact
// message, and that --force performs the retirement and prints the success
// line.
func TestEmbeddingsRetireDirectRoundTrip(t *testing.T) {
	dataDir := testDataDir(t)
	writeEmbeddingsTestConfig(t, dataDir, "http://127.0.0.1:1")

	cfg, err := config.LoadMinimal()
	require.NoError(t, err)
	ctx := t.Context()
	ix, err := vector.Open(ctx, cfg.Vector.ResolvedDBPath(cfg.DataDir), false,
		cfg.Vector.Embeddings.MaxInputChars)
	require.NoError(t, err)
	_, err = ix.EnsureGeneration(ctx, vectorGeneration(cfg.Vector.Embeddings), sqlitevec.StateActive)
	require.NoError(t, err)
	require.NoError(t, ix.Close())

	retireCmd := newEmbeddingsRetireCommand()
	var out bytes.Buffer
	retireCmd.SetOut(&out)
	retireCmd.SetArgs([]string{"1"})
	err = retireCmd.Execute()
	require.Error(t, err)
	assert.Contains(t, err.Error(), "is active")
	assert.Contains(t, err.Error(), "use --force")

	forceCmd := newEmbeddingsRetireCommand()
	var forceOut bytes.Buffer
	forceCmd.SetOut(&forceOut)
	forceCmd.SetArgs([]string{"1", "--force"})
	require.NoError(t, forceCmd.Execute())
	assert.Equal(t, "Generation 1 retired.\n", forceOut.String())
}

// TestEmbeddingsActivateDirectRefusalThenForce builds generation 1
// end-to-end (active, 2 docs embedded), registers a second never-filled
// building generation with Missing = 2, and asserts the direct path
// surfaces Manager.Activate's refusal wording verbatim without --force,
// then succeeds with --force.
func TestEmbeddingsActivateDirectRefusalThenForce(t *testing.T) {
	dataDir := testDataDir(t)
	stub := newEmbeddingsStubServer(t, 3)
	defer stub.Close()
	writeEmbeddingsTestConfig(t, dataDir, stub.URL+"/v1")
	seedEmbeddableArchive(t, dataDir)

	buildCmd := newEmbeddingsBuildCommand()
	var buildOut bytes.Buffer
	buildCmd.SetOut(&buildOut)
	buildCmd.SetArgs(nil)
	require.NoError(t, buildCmd.Execute())

	cfg, err := config.LoadMinimal()
	require.NoError(t, err)
	ctx := t.Context()
	ix, err := vector.Open(ctx, cfg.Vector.ResolvedDBPath(cfg.DataDir), false,
		cfg.Vector.Embeddings.MaxInputChars)
	require.NoError(t, err)
	otherGen := kitvec.Generation{Model: "other-model", Dimensions: 3}
	_, err = ix.EnsureGeneration(ctx, otherGen, sqlitevec.StateBuilding)
	require.NoError(t, err)
	require.NoError(t, ix.Close())

	activateCmd := newEmbeddingsActivateCommand()
	var out bytes.Buffer
	activateCmd.SetOut(&out)
	activateCmd.SetArgs([]string{"2"})
	err = activateCmd.Execute()
	require.Error(t, err)
	assert.Equal(t, "generation 2 still has 2 documents needing embedding; use --force",
		err.Error(), "the manager's refusal message must surface verbatim")

	forceCmd := newEmbeddingsActivateCommand()
	var forceOut bytes.Buffer
	forceCmd.SetOut(&forceOut)
	forceCmd.SetArgs([]string{"2", "--force"})
	require.NoError(t, forceCmd.Execute())
	assert.Equal(t, "Generation 2 activated.\n", forceOut.String())
}

// TestEmbeddingsActivateInvalidIDReturnsError asserts a non-numeric
// argument is rejected before any config or I/O work happens.
func TestEmbeddingsActivateInvalidIDReturnsError(t *testing.T) {
	testDataDir(t)
	cmd := newEmbeddingsActivateCommand()
	cmd.SetArgs([]string{"not-a-number"})
	err := cmd.Execute()
	require.Error(t, err)
	assert.Contains(t, err.Error(), "invalid generation id")
}

func TestResolveEmbeddingsDaemonClientReportsIncompatibleDaemon(t *testing.T) {
	dataDir := runtimeTestDir(t)
	writeLiveRuntime(t, dataDir, false,
		withRuntimeVersion("old"),
		withRuntimeAPIVersion(daemonAPIVersion-1),
	)
	require.True(t, IsLocalDaemonActive(t.Context(), dataDir))
	require.Nil(t, FindDaemonRuntime(t.Context(), dataDir))

	_, err := resolveEmbeddingsDaemonClient(t.Context(), config.Config{DataDir: dataDir})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "daemon API version")
	assert.Contains(t, err.Error(), "restart the daemon after upgrading AgentsView")
}

func TestResolveEmbeddingsDaemonClientPrefersIncompatibleWritableDaemonError(
	t *testing.T,
) {
	dataDir := runtimeTestDir(t)
	readOnlyEndpoint, _ := writeLiveRuntime(t, dataDir, true)

	writablePID := startSleepProcess(t)
	writableEndpoint := newPingDaemonWithPID(t, writablePID)
	writablePath, err := writeRuntimeRecordForTest(dataDir, daemonRuntimeRecord(
		writableEndpoint.Host, writableEndpoint.Port,
		withRuntimePID(writablePID),
		withRuntimeVersion("old"),
		withRuntimeAPIVersion(daemonAPIVersion-1),
	))
	require.NoError(t, err)
	t.Cleanup(func() { _ = os.Remove(writablePath) })

	compatible := FindDaemonRuntime(t.Context(), dataDir)
	require.NotNil(t, compatible)
	require.True(t, compatible.ReadOnly)
	assert.Equal(t, readOnlyEndpoint.Port, compatible.Port)

	_, err = resolveEmbeddingsDaemonClient(t.Context(), config.Config{DataDir: dataDir})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "daemon API version")
	assert.Contains(t, err.Error(), "restart the daemon after upgrading AgentsView")
}

// startEmbeddingsTestDaemon starts an httptest server that answers the kit
// daemon ping (so FindDaemonRuntime's probe succeeds) plus the given
// embeddings endpoint handlers, writes a live writable runtime record for
// it into dataDir (so IsLocalDaemonActive reports true), and registers
// cleanup. Handlers are keyed by "METHOD /path".
func startEmbeddingsTestDaemon(
	t *testing.T, dataDir string, handlers map[string]http.HandlerFunc,
) {
	t.Helper()
	mux := http.NewServeMux()
	mux.Handle("GET /api/ping", daemon.NewPingHandler(daemon.PingHandlerOptions{
		Service: daemonService,
		Version: "test",
	}))
	if _, ok := handlers["POST /api/v1/embeddings/switch-drain"]; !ok {
		mux.HandleFunc("POST /api/v1/embeddings/switch-drain", func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, "event: ready\ndata: true\n\n")
			w.(http.Flusher).Flush()
			<-r.Context().Done()
		})
	}
	for pattern, h := range handlers {
		mux.HandleFunc(pattern, h)
	}
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	endpoint := serverEndpoint(t, srv)
	writeDaemonRuntimeForTest(t, dataDir, endpoint.Host, endpoint.Port, "test", false)
}

// TestEmbeddingsListDispatchesToDaemon drives the real `embeddings list`
// command with a live writable daemon runtime record present, asserting
// the command routes through the daemon's /generations endpoint (never
// touching vectors.db, which does not exist) and renders its response.
func TestEmbeddingsListDispatchesToDaemon(t *testing.T) {
	dataDir := testDataDir(t)
	writeEmbeddingsTestConfig(t, dataDir, "http://127.0.0.1:1")

	var listCalled atomic.Bool
	startEmbeddingsTestDaemon(t, dataDir, map[string]http.HandlerFunc{
		"GET /api/v1/embeddings/generations": func(w http.ResponseWriter, r *http.Request) {
			listCalled.Store(true)
			w.Header().Set("Content-Type", "application/json")
			_ = json.MarshalWrite(w, map[string]any{
				"generations": []vector.GenerationInfo{{
					ID: 1, State: "active", Model: "daemon-model", Dimension: 3,
					Fingerprint: "abcdef0123456789", Embedded: 7, SearchEndpoint: "https://example.com/v1",
				}},
			})
		},
	})

	cmd := newEmbeddingsListCommand()
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetArgs([]string{"--format", "json"})
	require.NoError(t, cmd.Execute())

	assert.True(t, listCalled.Load(), "list must route through the daemon endpoint")
	assert.Contains(t, out.String(), "daemon-model")
	assert.Contains(t, out.String(), `"search_endpoint":"https://example.com/v1"`)
	cmd = newEmbeddingsListCommand()
	out.Reset()
	cmd.SetOut(&out)
	require.NoError(t, cmd.Execute())
	assert.Contains(t, out.String(), "abcdef012345")
	assert.NoFileExists(t, filepath.Join(dataDir, "vectors.db"),
		"daemon-dispatched list must not open vectors.db directly")
}

// TestEmbeddingsBuildDispatchesToDaemon drives the real `embeddings build`
// command with a live writable daemon runtime record present: the daemon
// accepts the build (202) and immediately reports a completed run, so the
// poll terminates after one status call and prints the final summary.
func TestEmbeddingsBuildDispatchesToDaemon(t *testing.T) {
	dataDir := testDataDir(t)
	writeEmbeddingsTestConfig(t, dataDir, "http://127.0.0.1:1")

	var buildCalled, statusCalled atomic.Bool
	startEmbeddingsTestDaemon(t, dataDir, map[string]http.HandlerFunc{
		"POST /api/v1/embeddings/build": func(w http.ResponseWriter, r *http.Request) {
			buildCalled.Store(true)
			var req vector.BuildRequest
			assert.NoError(t, json.UnmarshalRead(r.Body, &req))
			assert.False(t, req.Backstop)
			assert.True(t, req.RepairInvalid,
				"--repair-invalid must pass through to the daemon")
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusAccepted)
			_ = json.MarshalWrite(w, map[string]bool{"started": true})
		},
		"GET /api/v1/embeddings/status": func(w http.ResponseWriter, r *http.Request) {
			statusCalled.Store(true)
			w.Header().Set("Content-Type", "application/json")
			_ = json.MarshalWrite(w, vector.BuildStatus{
				Running: false,
				LastResult: &vector.BuildResult{
					Activated: true,
					Repair: vector.RepairStats{
						Scanned: true, ScanComplete: true, RemainingKnown: true,
						Documents: 2, Chunks: 3,
					},
					Fill: kitvec.FillStats{Documents: 5, Chunks: 6},
				},
			})
		},
	})

	cmd := newEmbeddingsBuildCommand()
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetArgs([]string{"--repair-invalid"})
	require.NoError(t, cmd.Execute())

	assert.True(t, buildCalled.Load(), "build must route through the daemon endpoint")
	assert.True(t, statusCalled.Load(), "build must poll the daemon status endpoint")
	assert.Contains(t, out.String(), "Embedded 5 documents (6 chunks), skipped 0, stale 0")
	assert.Contains(t, out.String(), "Repair targets: 2 documents (3 chunks invalidated).")
	assert.Contains(t, out.String(), "Generation activated.")
	assert.NoFileExists(t, filepath.Join(dataDir, "vectors.db"),
		"daemon-dispatched build must not open vectors.db directly")
}

func TestEmbeddingsSwitch(t *testing.T) {
	for _, tc := range []struct {
		name, conflictStore, failedStore                       string
		recall, running, setupBusy, failedBefore, manualRecall bool
		wantEvents                                             []string
	}{
		{name: "waits and rebuilds recall", recall: true, running: true, wantEvents: []string{"status:messages", "status:messages", "status:messages", "status:recall", "restart", "build:messages", "build:recall", "status:messages", "status:recall"}},
		{name: "waits for setup", setupBusy: true, wantEvents: []string{"status:messages", "status:messages", "status:messages", "status:recall", "restart", "build:messages", "status:messages"}},
		{name: "waits for manual recall", manualRecall: true, wantEvents: []string{"status:messages", "status:recall", "status:recall", "status:recall", "restart", "build:messages", "status:messages"}},
		{name: "ignores previous errors", failedBefore: true, wantEvents: []string{"status:messages", "status:recall", "restart", "build:messages", "status:messages"}},
		{name: "starts recall before retrying messages", recall: true, conflictStore: "messages", wantEvents: []string{"status:messages", "status:recall", "restart", "build:messages", "build:recall", "status:messages", "build:messages", "status:recall", "status:messages"}},
		{name: "retries a recall build", recall: true, conflictStore: "recall", wantEvents: []string{"status:messages", "status:recall", "restart", "build:messages", "build:recall", "status:recall", "build:recall", "status:messages", "status:recall"}},
		{name: "observes recall after messages fail", recall: true, failedStore: "messages", wantEvents: []string{"status:messages", "status:recall", "restart", "build:messages", "build:recall", "status:messages", "status:recall"}},
		{name: "reports recall failure", recall: true, failedStore: "recall", wantEvents: []string{"status:messages", "status:recall", "restart", "build:messages", "build:recall", "status:messages", "status:recall"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			setTestHome(t, t.TempDir())
			dataDir := testDataDir(t)
			writeTestConfig(t, dataDir, fmt.Sprintf(`
[vector]
enabled = true
include_automated = true

[vector.embeddings]
model = "old-model"
dimension = 3
max_input_chars = 1000
default_server = "old"

[vector.embeddings.servers.old]
endpoint = "http://127.0.0.1:1/v1"

[vector.embeddings.servers.removed]
endpoint = "http://127.0.0.1:2/v1"
api_key_file = "/missing-old-key"

[vector.embed]
recall = %t
`, tc.recall))
			endpoint := newEmbeddingsStubServer(t, 3).URL + "/v1"

			oldPollInterval, oldRestart := embeddingsPollInterval, restartEmbeddingsDaemon
			embeddingsPollInterval = time.Millisecond
			t.Cleanup(func() {
				embeddingsPollInterval = oldPollInterval
				restartEmbeddingsDaemon = oldRestart
			})

			var events []string
			statusReads := map[string]int{}
			var requests []vector.BuildRequest
			conflicted := false
			startEmbeddingsTestDaemon(t, dataDir, map[string]http.HandlerFunc{
				"GET /api/v1/embeddings/status": func(w http.ResponseWriter, r *http.Request) {
					store := r.URL.Query().Get("store")
					if store == "" {
						store = "messages"
					}
					statusReads[store]++
					events = append(events, "status:"+store)
					running := tc.running && len(requests) == 0 &&
						store == "messages" && statusReads[store] <= 2
					running = running || (tc.manualRecall && len(requests) == 0 && store == "recall" && statusReads[store] <= 2)
					w.Header().Set("Content-Type", "application/json")
					status := vector.BuildStatus{Running: running, Phase: "embed", Done: 1, Total: 2}
					if tc.setupBusy && len(requests) == 0 && store == "messages" && statusReads[store] <= 2 {
						status.Setup = &vector.SetupStatus{Busy: true}
					}
					if tc.failedBefore && len(requests) == 0 {
						status.LastError = "previous build failed"
						status.Setup = &vector.SetupStatus{Action: "turn-on", Error: "previous setup failed"}
					}
					if len(requests) > 0 && store == tc.failedStore {
						status.LastError = "build failed"
					}
					_ = json.MarshalWrite(w, status)
				},
				"POST /api/v1/embeddings/build": func(w http.ResponseWriter, r *http.Request) {
					var req vector.BuildRequest
					if !assert.NoError(t, json.UnmarshalRead(r.Body, &req)) {
						w.WriteHeader(http.StatusBadRequest)
						return
					}
					requests = append(requests, req)
					events = append(events, "build:"+req.Store)
					w.Header().Set("Content-Type", "application/json")
					if req.Store == tc.conflictStore && !conflicted {
						conflicted = true
						w.WriteHeader(http.StatusConflict)
						io.WriteString(w, `{"message":"a build is already running"}`)
						return
					}
					w.WriteHeader(http.StatusAccepted)
					io.WriteString(w, `{"started":true}`)
				},
			})

			restartEmbeddingsDaemon = func(context.Context, io.Writer) error {
				events = append(events, "restart")
				cfg, err := config.LoadReadOnly()
				require.NoError(t, err)
				assert.True(t, cfg.Vector.Enabled)
				assert.Equal(t, "new-model", cfg.Vector.Embeddings.Model)
				assert.Equal(t, endpoint, cfg.Vector.Embeddings.Servers["default"].Endpoint)
				return nil
			}

			cmd := newRootCommand()
			cmd.SetContext(t.Context())
			cmd.SetIn(strings.NewReader(""))
			var out strings.Builder
			cmd.SetOut(&out)
			cmd.SetArgs([]string{
				"index", "embeddings", "switch", endpoint,
				"--model", "new-model", "--dimension", "3",
			})
			err := cmd.Execute()
			if tc.failedStore != "" {
				require.ErrorContains(t, err, "building "+tc.failedStore+" embeddings: build failed")
			} else {
				require.NoError(t, err)
			}

			assert.Equal(t, tc.wantEvents, events)
			require.NotEmpty(t, requests)
			assert.Equal(t, "messages", requests[0].Store)
			assert.True(t, requests[0].IncludeAutomated)
			count := strings.Count(out.String(), "Waiting for the current embedding build or setup to finish")
			if tc.running || tc.setupBusy || tc.manualRecall {
				assert.Equal(t, 1, count)
			} else {
				assert.Zero(t, count)
			}
		})
	}
}

func TestEmbeddingsSwitchKitResetRecipe(t *testing.T) {
	setTestHome(t, t.TempDir())
	dataDir := testDataDir(t)
	writeTestConfig(t, dataDir, "[vector]\nenabled = true\n[vector.embeddings]\nmodel = 'gemini-embedding-2'\ndimension = 3\nquery_prefix = 'stale: '\ninput_suffix = 'suffix'\n[vector.embeddings.servers.old]\nendpoint = 'http://127.0.0.1:1/v1'\n")
	var inputs []embedclient.Input
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "/embed", r.URL.Path)
		var request struct {
			Inputs []embedclient.Input `json:"inputs"`
		}
		if !assert.NoError(t, json.UnmarshalRead(r.Body, &request)) {
			return
		}
		inputs = append(inputs, request.Inputs...)
		writeEmbeddingsResponse(t, w, len(request.Inputs), 3)
	}))
	t.Cleanup(server.Close)
	oldRestart := restartEmbeddingsDaemon
	t.Cleanup(func() { restartEmbeddingsDaemon = oldRestart })
	restartEmbeddingsDaemon = func(context.Context, io.Writer) error { return errors.New("stop after save") }
	cmd := newRootCommand()
	cmd.SetContext(t.Context())
	cmd.SetArgs([]string{"index", "embeddings", "switch", server.URL, "--model", "gemini-embedding-2", "--dimension", "3", "--api", "kit", "--reset-recipe"})
	require.ErrorContains(t, cmd.Execute(), "stop after save")
	cfg, err := config.LoadReadOnly()
	require.NoError(t, err)
	assert.Equal(t, "kit", cfg.Vector.Embeddings.Servers["default"].API)
	assert.NotEqual(t, "stale: ", cfg.Vector.Embeddings.QueryPrefix)
	assert.Empty(t, cfg.Vector.Embeddings.InputSuffix)
	document, err := newVectorEncoder(cfg.Vector.Embeddings, "", embedconfig.RoleDocument, false)
	require.NoError(t, err)
	_, err = document.Encode(t.Context(), []string{"hello"})
	require.NoError(t, err)
	require.Len(t, inputs, 2)
	assert.Equal(t, embedconfig.RoleQuery, inputs[0].Role)
	assert.True(t, strings.HasPrefix(inputs[0].Text, "task: search result | query: "))
	assert.Equal(t, embedclient.Input{Role: embedconfig.RoleDocument, Text: "title: none | text: hello"}, inputs[1])
}

func TestEmbeddingsSwitchRestartFailurePreservesConfig(t *testing.T) {
	setTestHome(t, t.TempDir())
	dataDir := testDataDir(t)
	writeEmbeddingsTestConfig(t, dataDir, "http://127.0.0.1:1/v1")
	endpoint := newEmbeddingsStubServer(t, 3).URL + "/v1"
	oldRestart := restartEmbeddingsDaemon
	t.Cleanup(func() { restartEmbeddingsDaemon = oldRestart })
	restartErr := errors.New("restart unavailable")
	restartEmbeddingsDaemon = func(context.Context, io.Writer) error { return restartErr }
	err := runEmbeddingsSwitch(t.Context(), io.Discard, endpoint, "new-model", 3, "", "", false)
	require.ErrorIs(t, err, restartErr)
	require.ErrorContains(t, err, "embedding server saved")
	require.ErrorContains(t, err, "rerun 'agentsview index embeddings switch'")
	cfg, err := config.LoadReadOnly()
	require.NoError(t, err)
	assert.Equal(t, "new-model", cfg.Vector.Embeddings.Model)
	assert.Equal(t, endpoint, cfg.Vector.Embeddings.Servers["default"].Endpoint)
}

func TestEmbeddingsSwitchMigratesLegacyConfigBeforeSaving(t *testing.T) {
	setTestHome(t, t.TempDir())
	dataDir := testDataDir(t)
	legacy := fmt.Sprintf(`{
	"codex_sessions_dirs": ["/legacy/codex"],
	"vector": {
		"enabled": true,
		"embeddings": {
			"model": "test-model",
			"dimension": 3,
			"max_input_chars": 1000,
			"servers": {
				"local": {
					"endpoint": %q,
					"batch_size": 10,
					"timeout": "5s",
					"max_retries": 1
				}
			}
		}
	}
}`, "http://127.0.0.1:1/v1")
	jsonPath := filepath.Join(dataDir, "config.json")
	require.NoError(t, os.WriteFile(jsonPath, []byte(legacy), 0o600))
	endpoint := newEmbeddingsStubServer(t, 3).URL + "/v1"
	oldRestart := restartEmbeddingsDaemon
	t.Cleanup(func() { restartEmbeddingsDaemon = oldRestart })
	restartErr := errors.New("restart unavailable")
	restartEmbeddingsDaemon = func(context.Context, io.Writer) error { return restartErr }

	err := runEmbeddingsSwitch(t.Context(), io.Discard, endpoint, "new-model", 3, "", "", false)
	require.ErrorIs(t, err, restartErr)
	require.FileExists(t, filepath.Join(dataDir, "config.toml"))
	require.FileExists(t, jsonPath+".bak")

	cfg, err := config.LoadReadOnly()
	require.NoError(t, err)
	legacyDir, err := filepath.Abs("/legacy/codex")
	require.NoError(t, err)
	assert.Equal(t, []string{legacyDir}, cfg.AgentDirs["codex"])
	assert.Equal(t, "new-model", cfg.Vector.Embeddings.Model)
	assert.Equal(t, endpoint, cfg.Vector.Embeddings.Servers["default"].Endpoint)
}

func TestEmbeddingsSwitchLegacyRequestedDimensions(t *testing.T) {
	for _, reject := range []bool{false, true} {
		t.Run(strconv.FormatBool(reject), func(t *testing.T) {
			setTestHome(t, t.TempDir())
			dataDir := testDataDir(t)
			legacy := `{"vector":{"enabled":true,"embeddings":{"model":"test-model","dimension":3,"request_dimensions":true,"input_suffix":"suffix","servers":{"local":{"endpoint":"http://127.0.0.1:1/v1","timeout":"5s"}}}}}`
			path := filepath.Join(dataDir, "config.json")
			require.NoError(t, os.WriteFile(path, []byte(legacy), 0o600))
			var dimensions int
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var req struct {
					Dimensions int `json:"dimensions"`
				}
				assert.NoError(t, json.UnmarshalRead(r.Body, &req))
				dimensions = req.Dimensions
				if reject {
					http.Error(w, "unavailable", http.StatusBadRequest)
					return
				}
				if req.Dimensions == 3 {
					writeEmbeddingsResponse(t, w, 1, 3)
				} else {
					writeEmbeddingsResponse(t, w, 1, 5)
				}
			}))
			t.Cleanup(server.Close)
			oldRestart := restartEmbeddingsDaemon
			t.Cleanup(func() { restartEmbeddingsDaemon = oldRestart })
			restartErr := errors.New("restart unavailable")
			restartEmbeddingsDaemon = func(context.Context, io.Writer) error { return restartErr }
			err := runEmbeddingsSwitch(t.Context(), io.Discard, server.URL+"/v1", "test-model", 3, "", "", false)
			assert.Equal(t, 3, dimensions)
			if reject {
				require.ErrorContains(t, err, "testing embedding server")
				data, readErr := os.ReadFile(path)
				require.NoError(t, readErr)
				assert.Equal(t, legacy, string(data))
				assert.NoFileExists(t, filepath.Join(dataDir, "config.toml"))
				return
			}
			require.ErrorIs(t, err, restartErr)
			cfg, loadErr := config.LoadReadOnly()
			require.NoError(t, loadErr)
			assert.True(t, cfg.Vector.Embeddings.RequestDimensions)
			assert.Equal(t, "suffix", cfg.Vector.Embeddings.InputSuffix)
			assert.Equal(t, "5s", cfg.Vector.Embeddings.Servers["default"].Timeout)
		})
	}
}

func TestEmbeddingsSwitchFindsDaemonWhileWaitingForLock(t *testing.T) {
	setTestHome(t, t.TempDir())
	dataDir := testDataDir(t)
	writeEmbeddingsTestConfig(t, dataDir, "http://127.0.0.1:1/v1")
	endpoint := newEmbeddingsStubServer(t, 3).URL + "/v1"
	held, err := tryAcquireNamedLock(dataDir, vectorsWriteLockFile)
	require.NoError(t, err)
	t.Cleanup(func() { _ = held.Close() })

	restartErr := errors.New("restart stopped by test")
	oldRestart := restartEmbeddingsDaemon
	restartEmbeddingsDaemon = func(context.Context, io.Writer) error { return restartErr }
	t.Cleanup(func() { restartEmbeddingsDaemon = oldRestart })
	ctx, cancel := context.WithCancel(t.Context())
	t.Cleanup(cancel)
	waiting := make(chan struct{})
	result := make(chan error, 1)
	go func() {
		result <- runEmbeddingsSwitch(ctx, &embeddingsSwitchSignalWriter{firstWrite: waiting}, endpoint, "new-model", 3, "", "", false)
	}()
	select {
	case <-waiting:
	case <-time.After(5 * time.Second):
		cancel()
		<-result
		require.FailNow(t, "switch did not wait for the lock")
	}

	draining := make(chan struct{})
	drained := make(chan struct{})
	startEmbeddingsTestDaemon(t, dataDir, map[string]http.HandlerFunc{
		"POST /api/v1/embeddings/switch-drain": func(w http.ResponseWriter, r *http.Request) {
			close(draining)
			lock, err := waitForEmbeddingsWriteLock(r.Context(), io.Discard, dataDir, nil)
			if err != nil {
				return
			}
			defer lock.Close()
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, "event: ready\ndata: true\n\n")
			w.(http.Flusher).Flush()
			close(drained)
			<-r.Context().Done()
		},
	})
	select {
	case <-draining:
	case <-time.After(5 * time.Second):
		cancel()
		<-result
		require.FailNow(t, "switch did not find the daemon while it held the lock")
	}
	select {
	case <-result:
		require.FailNow(t, "switch finished before the direct build released its lock")
	default:
	}
	cfg, err := config.LoadReadOnly()
	require.NoError(t, err)
	assert.Equal(t, "test-model", cfg.Vector.Embeddings.Model)
	require.NoError(t, held.Close())
	select {
	case <-drained:
	case <-time.After(5 * time.Second):
		cancel()
		<-result
		require.FailNow(t, "daemon drain did not acquire the lock after the direct build finished")
	}
	require.ErrorIs(t, <-result, restartErr)
	cfg, err = config.LoadReadOnly()
	require.NoError(t, err)
	assert.Equal(t, "new-model", cfg.Vector.Embeddings.Model)
}

func TestEmbeddingsSwitchWaitsForDirectBuildBeforeSaving(t *testing.T) {
	setTestHome(t, t.TempDir())
	dataDir := testDataDir(t)
	writeEmbeddingsTestConfig(t, dataDir, "http://127.0.0.1:1/v1")
	endpoint := newEmbeddingsStubServer(t, 3).URL + "/v1"
	held, err := tryAcquireNamedLock(dataDir, vectorsWriteLockFile)
	require.NoError(t, err)
	defer func() { _ = held.Close() }()

	restartErr := errors.New("restart stopped by test")
	restartLockAvailable := make(chan bool, 1)
	oldRestart := restartEmbeddingsDaemon
	restartEmbeddingsDaemon = func(context.Context, io.Writer) error {
		lock, err := tryAcquireNamedLock(dataDir, vectorsWriteLockFile)
		if err == nil {
			_ = lock.Close()
		}
		restartLockAvailable <- err == nil
		return restartErr
	}
	t.Cleanup(func() { restartEmbeddingsDaemon = oldRestart })

	waiting := make(chan struct{})
	out := &embeddingsSwitchSignalWriter{firstWrite: waiting}
	result := make(chan error, 1)
	go func() {
		result <- runEmbeddingsSwitch(t.Context(), out, endpoint, "new-model", 3, "", "", false)
	}()
	select {
	case <-waiting:
	case <-time.After(5 * time.Second):
		require.FailNow(t, "switch did not report waiting for the direct build")
	}

	cfg, err := config.LoadReadOnly()
	require.NoError(t, err)
	assert.Equal(t, "test-model", cfg.Vector.Embeddings.Model)
	assert.Equal(t, "http://127.0.0.1:1/v1", cfg.Vector.Embeddings.Servers["local"].Endpoint)

	select {
	case <-restartLockAvailable:
		require.FailNow(t, "switch restarted the daemon while the direct build held the lock")
	default:
	}
	require.NoError(t, held.Close())
	require.ErrorIs(t, <-result, restartErr)
	select {
	case available := <-restartLockAvailable:
		assert.True(t, available, "switch must release the lock before daemon startup")
	case <-time.After(5 * time.Second):
		require.FailNow(t, "switch did not restart the daemon")
	}
	cfg, err = config.LoadReadOnly()
	require.NoError(t, err)
	assert.Equal(t, "new-model", cfg.Vector.Embeddings.Model)
}

type embeddingsSwitchSignalWriter struct {
	once       sync.Once
	firstWrite chan struct{}
}

func (w *embeddingsSwitchSignalWriter) Write(p []byte) (int, error) {
	w.once.Do(func() { close(w.firstWrite) })
	return len(p), nil
}

func TestWaitForEmbeddingsWriteLockHonorsCancellation(t *testing.T) {
	dataDir := t.TempDir()
	held, err := tryAcquireNamedLock(dataDir, vectorsWriteLockFile)
	require.NoError(t, err)
	defer func() { _ = held.Close() }()

	ctx, cancel := context.WithCancel(t.Context())
	waiting := make(chan struct{})
	result := make(chan error, 1)
	reported := false
	go func() {
		_, err := waitForEmbeddingsWriteLock(
			ctx, &embeddingsSwitchSignalWriter{firstWrite: waiting}, dataDir, &reported,
		)
		result <- err
	}()
	select {
	case <-waiting:
	case <-time.After(5 * time.Second):
		require.FailNow(t, "lock wait did not report the active build")
	}
	cancel()
	require.ErrorIs(t, <-result, context.Canceled)
}

func TestEmbeddingsSwitchFailureBeforeSavePreservesConfig(t *testing.T) {
	for _, tc := range []struct {
		name                string
		dimension           int
		statusError, cancel bool
	}{
		{name: "wrong vector dimension", dimension: 2},
		{name: "status error", dimension: 3, statusError: true},
		{name: "canceled wait", dimension: 3, cancel: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			setTestHome(t, t.TempDir())
			dataDir := testDataDir(t)
			writeEmbeddingsTestConfig(t, dataDir, "http://127.0.0.1:1/v1")
			path := filepath.Join(dataDir, "config.toml")
			before, err := os.ReadFile(path)
			require.NoError(t, err)
			endpoint := newEmbeddingsStubServer(t, tc.dimension).URL + "/v1"
			ctx, stop := context.WithCancel(t.Context())
			defer stop()
			if tc.statusError || tc.cancel {
				startEmbeddingsTestDaemon(t, dataDir, map[string]http.HandlerFunc{
					"GET /api/v1/embeddings/status": func(w http.ResponseWriter, _ *http.Request) {
						if tc.cancel {
							stop()
							w.Header().Set("Content-Type", "application/json")
							_, _ = io.WriteString(w, `{"running":true}`)
						} else {
							http.Error(w, "status failed", http.StatusInternalServerError)
						}
					},
				})
			}
			oldRestart := restartEmbeddingsDaemon
			restarted := false
			restartEmbeddingsDaemon = func(context.Context, io.Writer) error {
				restarted = true
				return nil
			}
			t.Cleanup(func() { restartEmbeddingsDaemon = oldRestart })
			err = runEmbeddingsSwitch(ctx, io.Discard, endpoint, "test-model", 3, "", "", false)
			require.Error(t, err)
			if tc.cancel {
				require.ErrorIs(t, err, context.Canceled)
				assert.NotContains(t, err.Error(), "testing embedding server")
			}
			assert.False(t, restarted)
			after, err := os.ReadFile(path)
			require.NoError(t, err)
			assert.Equal(t, before, after)
		})
	}
}

func TestEmbeddingsSwitchStartsStoppedDaemon(t *testing.T) {
	setTestHome(t, t.TempDir())
	dataDir := testDataDir(t)
	writeTestConfig(t, dataDir, "[vector]\nenabled = false\n[vector.embed]\nrecall = true\n")
	endpoint := newEmbeddingsStubServer(t, 3).URL + "/v1"
	var stores []string
	oldRestart := restartEmbeddingsDaemon
	restartEmbeddingsDaemon = func(context.Context, io.Writer) error {
		startEmbeddingsTestDaemon(t, dataDir, map[string]http.HandlerFunc{
			"GET /api/v1/embeddings/status": func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(w, `{"running":false}`)
			},
			"POST /api/v1/embeddings/build": func(w http.ResponseWriter, r *http.Request) {
				var req vector.BuildRequest
				if !assert.NoError(t, json.UnmarshalRead(r.Body, &req)) {
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				stores = append(stores, req.Store)
				w.WriteHeader(http.StatusAccepted)
			},
		})
		return nil
	}
	t.Cleanup(func() { restartEmbeddingsDaemon = oldRestart })
	require.NoError(t, runEmbeddingsSwitch(t.Context(), io.Discard, endpoint, "new-model", 3, "", "", false))
	assert.Equal(t, []string{"messages", "recall"}, stores)
}

func TestEmbeddingsSwitchWaitsForDeferredStartupAfterRestart(t *testing.T) {
	t.Run("retries build after deferred startup completes", func(t *testing.T) {
		setTestHome(t, t.TempDir())
		dataDir := testDataDir(t)
		writeTestConfig(t, dataDir, "[vector]\nenabled = false\n[vector.embed]\nrecall = true\n")
		endpoint := newEmbeddingsStubServer(t, 3).URL + "/v1"

		origPoll := embeddingsPollInterval
		embeddingsPollInterval = time.Millisecond
		t.Cleanup(func() { embeddingsPollInterval = origPoll })

		var statusCalls atomic.Int32
		var ready atomic.Bool
		var mu sync.Mutex
		var stores []string
		oldRestart := restartEmbeddingsDaemon
		restartEmbeddingsDaemon = func(context.Context, io.Writer) error {
			startEmbeddingsTestDaemon(t, dataDir, map[string]http.HandlerFunc{
				"GET /api/v1/embeddings/status": func(w http.ResponseWriter, _ *http.Request) {
					n := statusCalls.Add(1)
					w.Header().Set("Content-Type", "application/json")
					if n == 1 {
						_, _ = io.WriteString(w, `{"running":false,"setup":{"enabled":true,"busy":true}}`)
						return
					}
					ready.Store(true)
					_, _ = io.WriteString(w, `{"running":false,"setup":{"enabled":true,"busy":false}}`)
				},
				"POST /api/v1/embeddings/build": func(w http.ResponseWriter, r *http.Request) {
					if !ready.Load() {
						http.Error(w, "search by meaning is still starting; try again in a few seconds", http.StatusNotImplemented)
						return
					}
					var req vector.BuildRequest
					if !assert.NoError(t, json.UnmarshalRead(r.Body, &req)) {
						w.WriteHeader(http.StatusBadRequest)
						return
					}
					mu.Lock()
					stores = append(stores, req.Store)
					mu.Unlock()
					w.WriteHeader(http.StatusAccepted)
				},
			})
			return nil
		}
		t.Cleanup(func() { restartEmbeddingsDaemon = oldRestart })

		var out bytes.Buffer
		require.NoError(t, runEmbeddingsSwitch(t.Context(), &out, endpoint, "new-model", 3, "", "", false))
		assert.Equal(t, []string{"messages", "recall"}, stores)
		assert.GreaterOrEqual(t, statusCalls.Load(), int32(2))
		assert.Contains(t, out.String(), "Waiting for the current embedding build or setup to finish")
	})

	t.Run("surfaces deferred startup failure instead of 501", func(t *testing.T) {
		setTestHome(t, t.TempDir())
		dataDir := testDataDir(t)
		writeTestConfig(t, dataDir, "[vector]\nenabled = false\n")
		endpoint := newEmbeddingsStubServer(t, 3).URL + "/v1"

		origPoll := embeddingsPollInterval
		embeddingsPollInterval = time.Millisecond
		t.Cleanup(func() { embeddingsPollInterval = origPoll })

		oldRestart := restartEmbeddingsDaemon
		restartEmbeddingsDaemon = func(context.Context, io.Writer) error {
			startEmbeddingsTestDaemon(t, dataDir, map[string]http.HandlerFunc{
				"GET /api/v1/embeddings/status": func(w http.ResponseWriter, _ *http.Request) {
					w.Header().Set("Content-Type", "application/json")
					_, _ = io.WriteString(w, `{"running":false,"setup":{"enabled":true,"busy":false,"error":"vector index failed to open"}}`)
				},
				"POST /api/v1/embeddings/build": func(w http.ResponseWriter, _ *http.Request) {
					http.Error(w, "search by meaning could not start", http.StatusNotImplemented)
				},
			})
			return nil
		}
		t.Cleanup(func() { restartEmbeddingsDaemon = oldRestart })

		err := runEmbeddingsSwitch(t.Context(), io.Discard, endpoint, "new-model", 3, "", "", false)
		require.Error(t, err)
		require.ErrorContains(t, err, "embedding server saved")
		require.ErrorContains(t, err, "vector index failed to open")
		require.ErrorContains(t, err, "agentsview index embeddings switch")
	})
}

func TestEmbeddingsSwitchRelativeKey(t *testing.T) {
	home := testutil.PrivateTempDir(t)
	require.NoError(t, os.Chmod(home, 0o700))
	setTestHome(t, home)
	dataDir := testDataDir(t)
	writeEmbeddingsTestConfig(t, dataDir, "http://127.0.0.1:1/v1")
	var requests int
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests++
		assert.Equal(t, "Bearer test-key", r.Header.Get("Authorization"))
		writeEmbeddingsResponse(t, w, 1, 3)
	}))
	t.Cleanup(server.Close)
	endpoint := server.URL + "/v1"
	dir := testutil.PrivateTempDir(t)
	require.NoError(t, os.Chmod(dir, 0o700))
	dir, err := filepath.EvalSymlinks(dir)
	require.NoError(t, err)
	key := filepath.Join(dir, "key")
	file, err := safefileio.CreatePrivateFile(key)
	require.NoError(t, err)
	_, err = file.WriteString("test-key")
	require.NoError(t, err)
	require.NoError(t, file.Close())
	t.Chdir(dir)
	startEmbeddingsTestDaemon(t, dataDir, map[string]http.HandlerFunc{
		"GET /api/v1/embeddings/status": func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"running":false}`)
		},
		"POST /api/v1/embeddings/build": func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusAccepted)
		},
	})
	oldRestart := restartEmbeddingsDaemon
	restartEmbeddingsDaemon = func(context.Context, io.Writer) error { return nil }
	t.Cleanup(func() { restartEmbeddingsDaemon = oldRestart })
	require.NoError(t, runEmbeddingsSwitch(t.Context(), io.Discard, endpoint, "new-model", 3, "key", "", false))
	cfg, err := config.LoadReadOnly()
	require.NoError(t, err)
	assert.Equal(t, key, cfg.Vector.Embeddings.Servers["default"].APIKeyFile)

	file, err = safefileio.CreatePrivateFile(filepath.Join(home, "key"))
	require.NoError(t, err)
	_, err = file.WriteString("test-key")
	require.NoError(t, err)
	require.NoError(t, file.Close())
	require.NoError(t, runEmbeddingsSwitch(t.Context(), io.Discard, endpoint, "new-model", 3, "~/key", "", false))
	cfg, err = config.LoadReadOnly()
	require.NoError(t, err)
	assert.Equal(t, "~/key", cfg.Vector.Embeddings.Servers["default"].APIKeyFile)
	assert.Equal(t, 2, requests)
}

func TestEmbeddingsBuildRejectsBackstopWithRepair(t *testing.T) {
	cmd := newEmbeddingsBuildCommand()
	require.NoError(t, cmd.Flags().Set("backstop", "true"))
	require.NoError(t, cmd.Flags().Set("repair-invalid", "true"))

	err := cmd.ValidateFlagGroups()
	require.Error(t, err)
	assert.ErrorContains(t, err, "if any flags in the group")
}

func TestEmbeddingsDaemonClientOriginOmitsBasePath(t *testing.T) {
	var gotPath, gotOrigin string
	ts := httptest.NewServer(http.HandlerFunc(func(
		w http.ResponseWriter, r *http.Request,
	) {
		gotPath = r.URL.Path
		gotOrigin = r.Header.Get("Origin")
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusAccepted)
		_, _ = w.Write([]byte(`{}`))
	}))
	t.Cleanup(ts.Close)

	client := embeddingsDaemonClient{baseURL: ts.URL + "/viewer"}
	err := client.startBuild(t.Context(), vector.BuildRequest{})

	require.NoError(t, err)
	assert.Equal(t, "/viewer/api/v1/embeddings/build", gotPath)
	assert.Equal(t, ts.URL, gotOrigin)
}

func TestEmbeddingsBuildRejectsRepairWithFullRebuild(t *testing.T) {
	cmd := newEmbeddingsBuildCommand()
	cmd.SetArgs([]string{"--repair-invalid", "--full-rebuild", "--yes"})

	err := cmd.Execute()

	require.Error(t, err)
	assert.ErrorContains(t, err, "[full-rebuild repair-invalid]")
}

func TestPrintBuildSummaryReportsCleanRepairScan(t *testing.T) {
	var out bytes.Buffer
	printBuildSummary(&out, vector.BuildResult{
		Repair: vector.RepairStats{
			Scanned: true, ScanComplete: true, RemainingKnown: true,
		},
	})

	assert.Contains(t, out.String(), "Repair targets: 0 documents (0 chunks invalidated).")
}

func TestPrintBuildSummaryReportsUnknownRemainingCount(t *testing.T) {
	var out bytes.Buffer
	printBuildSummary(&out, vector.BuildResult{
		Repair: vector.RepairStats{
			Scanned: true, ScanComplete: false, Documents: 7, Remaining: 7,
		},
	})

	assert.Contains(t, out.String(), "Repair scan incomplete.")
	assert.Contains(t, out.String(), "Repair incomplete: 0 failed, remaining unknown.")
	assert.NotContains(t, out.String(), "7 remaining")
}

// TestEmbeddingsActivateDispatchesToDaemon drives the real `embeddings
// activate` command with a live writable daemon runtime record present,
// asserting the id and --force flag pass through to the daemon endpoint.
func TestEmbeddingsActivateDispatchesToDaemon(t *testing.T) {
	dataDir := testDataDir(t)
	writeEmbeddingsTestConfig(t, dataDir, "http://127.0.0.1:1")

	var gotForce atomic.Bool
	startEmbeddingsTestDaemon(t, dataDir, map[string]http.HandlerFunc{
		"POST /api/v1/embeddings/generations/3/activate": func(w http.ResponseWriter, r *http.Request) {
			var body struct {
				Force bool `json:"force"`
			}
			assert.NoError(t, json.UnmarshalRead(r.Body, &body))
			gotForce.Store(body.Force)
			w.WriteHeader(http.StatusNoContent)
		},
	})

	cmd := newEmbeddingsActivateCommand()
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetArgs([]string{"3", "--force"})
	require.NoError(t, cmd.Execute())

	assert.True(t, gotForce.Load(), "--force must pass through to the daemon")
	assert.Equal(t, "Generation 3 activated.\n", out.String())
}

// TestBuildViaDaemonConflictThenPolls drives buildViaDaemon (the daemon
// build path's core logic) against a fake HTTP server that refuses the
// first build attempt with 409 and reports Running until the second status
// poll, asserting the CLI prints the "already running" notice and then the
// same final summary format the direct path uses.
func TestBuildViaDaemonConflictThenPolls(t *testing.T) {
	orig := embeddingsPollInterval
	embeddingsPollInterval = time.Millisecond
	t.Cleanup(func() { embeddingsPollInterval = orig })

	var statusCalls atomic.Int32
	mux := http.NewServeMux()
	mux.HandleFunc("/api/v1/embeddings/build", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusConflict)
		_ = json.MarshalWrite(w, map[string]string{
			"error": "an embeddings build is already running",
		})
	})
	mux.HandleFunc("/api/v1/embeddings/status", func(w http.ResponseWriter, r *http.Request) {
		n := statusCalls.Add(1)
		status := vector.BuildStatus{Running: n < 2}
		if n >= 2 {
			status.LastResult = &vector.BuildResult{
				Activated: true,
				Fill:      kitvec.FillStats{Documents: 3, Chunks: 3},
			}
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.MarshalWrite(w, status)
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	client := embeddingsDaemonClient{baseURL: srv.URL}
	var out bytes.Buffer
	err := buildViaDaemon(t.Context(), &out, client, vector.BuildRequest{})
	require.NoError(t, err)

	assert.Contains(t, out.String(), "a build is already running (daemon)")
	assert.Contains(t, out.String(), "Embedded 3 documents (3 chunks), skipped 0, stale 0")
	assert.Contains(t, out.String(), "Generation activated.")
	assert.GreaterOrEqual(t, statusCalls.Load(), int32(2))
}

// TestBuildViaDaemonAlwaysSendsIncludeAutomated pins the wire contract for
// CLI-initiated daemon builds: include_automated must be present in the
// request body even when false, because the daemon treats an omitted field
// as "use my configured scope" — omitting it would let a daemon configured
// with include_automated = true silently ignore an explicit
// --include-automated=false override.
func TestBuildViaDaemonAlwaysSendsIncludeAutomated(t *testing.T) {
	for _, includeAutomated := range []bool{false, true} {
		t.Run(fmt.Sprintf("include_automated=%t", includeAutomated), func(t *testing.T) {
			var body map[string]jsontext.Value
			mux := http.NewServeMux()
			mux.HandleFunc("/api/v1/embeddings/build", func(w http.ResponseWriter, r *http.Request) {
				assert.NoError(t, json.UnmarshalRead(r.Body, &body))
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusAccepted)
				_ = json.MarshalWrite(w, map[string]bool{"started": true})
			})
			mux.HandleFunc("/api/v1/embeddings/status", func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				_ = json.MarshalWrite(w, vector.BuildStatus{Running: false})
			})
			srv := httptest.NewServer(mux)
			defer srv.Close()

			client := embeddingsDaemonClient{baseURL: srv.URL}
			var out bytes.Buffer
			err := buildViaDaemon(t.Context(), &out, client,
				vector.BuildRequest{IncludeAutomated: includeAutomated})
			require.NoError(t, err)

			raw, present := body["include_automated"]
			require.True(t, present,
				"include_automated must always be sent; omitted means daemon-config scope")
			assert.Equal(t, strconv.FormatBool(includeAutomated), string(raw))
		})
	}
}

// TestBuildViaDaemonLastErrorReturnsNonZero asserts a stopped build with a
// non-empty LastError becomes the returned error, so the CLI exits
// non-zero, matching the direct path's error propagation.
func TestBuildViaDaemonLastErrorReturnsNonZero(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/api/v1/embeddings/build", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusAccepted)
		_ = json.MarshalWrite(w, map[string]bool{"started": true})
	})
	mux.HandleFunc("/api/v1/embeddings/status", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.MarshalWrite(w, vector.BuildStatus{
			Running:   false,
			LastError: "encoder rejected input",
			LastResult: &vector.BuildResult{
				Repair: vector.RepairStats{
					Scanned: true, ScanComplete: true, RemainingKnown: true,
					Documents: 2, Chunks: 3, Failed: 1, Remaining: 1,
				},
				Fill: kitvec.FillStats{Documents: 1, Chunks: 1},
			},
		})
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	client := embeddingsDaemonClient{baseURL: srv.URL}
	var out bytes.Buffer
	err := buildViaDaemon(t.Context(), &out, client, vector.BuildRequest{})
	require.Error(t, err)
	assert.Equal(t, "encoder rejected input", err.Error())
	assert.Contains(t, out.String(), "Repair targets: 2 documents (3 chunks invalidated).")
	assert.Contains(t, out.String(), "Repair incomplete: 1 failed, 1 remaining.")
	assert.Contains(t, out.String(), "Embedded 1 documents (1 chunks), skipped 0, stale 0")
}

// TestDirectListGenerationsVersionMismatchSurfacesRebuildRequired pins the
// `embeddings list` direct path's version gate: against a vectors.db written
// by an older mirror schema version it must surface the rebuild-required
// error instead of listing stale-shape generation data.
func TestDirectListGenerationsVersionMismatchSurfacesRebuildRequired(t *testing.T) {
	dataDir := t.TempDir()
	cfg := vectorTestConfig(dataDir)
	path := cfg.Vector.ResolvedDBPath(dataDir)

	seed, err := vector.Open(t.Context(), path, false, cfg.Vector.Embeddings.MaxInputChars)
	require.NoError(t, err)
	require.NoError(t, seed.Close())
	raw, err := sql.Open("sqlite3", path)
	require.NoError(t, err)
	_, err = raw.ExecContext(t.Context(), `UPDATE vector_meta SET value = '2' WHERE key = 'mirror_schema_version'`)
	require.NoError(t, err)
	require.NoError(t, raw.Close())

	_, err = directListGenerations(t.Context(), cfg, vector.MessageIndexSpec(), false)
	require.Error(t, err)
	require.ErrorIs(t, err, vector.ErrMirrorVersionMismatch,
		"a stale-shape vectors.db must not be listed as if it were current")
	assert.Contains(t, err.Error(), "embeddings build",
		"the error must carry the rebuild remediation")
}

func TestCountEmbeddingStoreUnitsRoles(t *testing.T) {
	dataDir := t.TempDir()
	database := dbtest.OpenTestDBAt(t, filepath.Join(dataDir, "sessions.db"))
	dbtest.SeedSessionWithMessages(t, database, "s", "project", []db.Message{dbtest.UserMsg("s", 0, "question"), dbtest.AsstMsg("s", 1, "answer")})
	require.NoError(t, database.Update(t.Context(), func(tx *sql.Tx) error {
		_, err := tx.ExecContext(t.Context(), `INSERT INTO recall_extract_generations (fingerprint, state, model, segmenter, params_json) VALUES ('extract-active', 'active', 'extract-model', 'turns-v1', '{}')`)
		return err
	}))
	_, err := database.InsertRecallEntry(t.Context(), db.RecallEntry{ID: "entry", Type: "fact", Scope: "project", Status: "accepted", Title: "Fact", Body: "A fact", SourceSessionID: "s", SourceRunID: "extract-active"})
	require.NoError(t, err)
	cfg := vectorTestConfig(dataDir)
	cfg.Vector.Roles = []string{"assistant"}
	count, err := countEmbeddingStoreUnits(t.Context(), cfg, false, vector.MessageIndexSpec().Name)
	require.NoError(t, err)
	assert.Equal(t, 1, count)
	count, err = countEmbeddingStoreUnits(t.Context(), cfg, false, vector.RecallIndexSpec().Name)
	require.NoError(t, err)
	assert.Equal(t, 1, count)
}

func TestVectorEncoderPrepareConcurrentFailures(t *testing.T) {
	for _, clearFirst := range []bool{false, true} {
		t.Run(strconv.FormatBool(clearFirst), func(t *testing.T) {
			var calls atomic.Int32
			started := make(chan struct{})
			release := make(chan struct{})
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				n := calls.Add(1)
				if n == 2 {
					close(started)
					<-release
				}
				if n == 1 || n == 3 {
					conn, _, err := w.(http.Hijacker).Hijack()
					if err == nil {
						_ = conn.Close()
					}
					return
				}
				_, _ = io.WriteString(w, `{"data":[{"index":0,"embedding":[1,2,3]}]}`)
			}))
			t.Cleanup(srv.Close)
			var releaseOnce sync.Once
			t.Cleanup(func() { releaseOnce.Do(func() { close(release) }) })
			cfg := config.VectorEmbeddingsConfig{Model: "test-model", Dimension: 3, Servers: map[string]config.VectorEmbeddingsServerConfig{
				"local": {Endpoint: srv.URL + "/v1", Timeout: "1s", MaxRetries: 1},
			}}
			enc, err := newVectorEncoder(cfg, "local", embedconfig.RoleDocument, false)
			require.NoError(t, err)
			_, err = enc.Encode(t.Context(), []string{"first"})
			require.Error(t, err)
			done := make(chan error, 1)
			go func() { done <- enc.Prepare(t.Context()) }()
			<-started
			_, err = enc.Encode(t.Context(), []string{"second"})
			require.Error(t, err)
			if clearFirst {
				require.NoError(t, enc.Prepare(t.Context()))
			}
			releaseOnce.Do(func() { close(release) })
			require.NoError(t, <-done)
			before := calls.Load()
			require.NoError(t, enc.Prepare(t.Context()))
			if clearFirst {
				assert.Equal(t, before, calls.Load())
			} else {
				assert.Greater(t, calls.Load(), before)
			}
		})
	}
}

func TestVectorManagerRemoteOutageSkipsScan(t *testing.T) {
	var down atomic.Bool
	down.Store(true)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if down.Load() {
			conn, _, err := w.(http.Hijacker).Hijack()
			if err == nil {
				_ = conn.Close()
			}
			return
		}
		var request struct {
			Input []string `json:"input"`
		}
		if assert.NoError(t, json.UnmarshalRead(r.Body, &request)) {
			writeEmbeddingsResponse(t, w, len(request.Input), 3)
		}
	}))
	t.Cleanup(srv.Close)
	cfg := config.VectorEmbeddingsConfig{Model: "test-model", Dimension: 3, DefaultServer: "local", Servers: map[string]config.VectorEmbeddingsServerConfig{
		"local": {Endpoint: srv.URL + "/v1", Timeout: "1s", MaxRetries: 1},
	}}
	encoders, err := vectorDocumentEncoderSet(cfg)
	require.NoError(t, err)
	archive := dbtest.OpenTestDB(t)
	for _, id := range []string{"one", "two", "three"} {
		dbtest.SeedSessionWithMessages(t, archive, id, "project", []db.Message{dbtest.UserMsg(id, 0, id)})
	}
	src := &countingEmbeddingSource{DB: archive}
	ix, err := vector.Open(t.Context(), filepath.Join(t.TempDir(), "vectors.db"), false, 1000)
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, ix.Close()) })
	m := vector.NewManager(ix, src, encoders, vectorGeneration(cfg))
	_, err = m.TryBuild(t.Context(), vector.BuildRequest{})
	require.Error(t, err)
	assert.Equal(t, 1, src.scans)
	_, err = m.TryBuild(t.Context(), vector.BuildRequest{})
	require.Error(t, err)
	assert.Equal(t, 1, src.scans)
	down.Store(false)
	_, err = m.TryBuild(t.Context(), vector.BuildRequest{})
	require.NoError(t, err)
	hits, err := ix.Search(t.Context(), encoders.ByName["local"].Encode, "query", 10)
	require.NoError(t, err)
	assert.Len(t, hits, 3)
}
