package main

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"go.kenn.io/agentsview/internal/testutil"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/cli/clitest"
	"go.kenn.io/agentsview/internal/cli/runtimetest"
	"go.kenn.io/agentsview/internal/cli/vectors"
	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/vector"
	"go.kenn.io/kit/embedclient"
	"go.kenn.io/kit/embedconfig"
)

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
			clitest.SetTestHome(t, t.TempDir())
			dataDir := clitest.DataDir(t)
			clitest.WriteTestConfig(t, dataDir, fmt.Sprintf(`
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
			endpoint := clitest.NewEmbeddingsStubServer(t, 3).URL + "/v1"

			oldPollInterval, oldRestart := vectors.EmbeddingsPollInterval, vectors.RestartEmbeddingsDaemon
			vectors.EmbeddingsPollInterval = time.Millisecond
			t.Cleanup(func() {
				vectors.EmbeddingsPollInterval = oldPollInterval
				vectors.RestartEmbeddingsDaemon = oldRestart
			})

			var events []string
			statusReads := map[string]int{}
			var requests []vector.BuildRequest
			conflicted := false
			runtimetest.StartEmbeddingsTestDaemon(t, dataDir, map[string]http.HandlerFunc{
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
					testutil.RespondJSON(t, w, status)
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

			vectors.RestartEmbeddingsDaemon = func(context.Context, io.Writer) error {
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
	clitest.SetTestHome(t, t.TempDir())
	dataDir := clitest.DataDir(t)
	clitest.WriteTestConfig(t, dataDir, "[vector]\nenabled = true\n[vector.embeddings]\nmodel = 'gemini-embedding-2'\ndimension = 3\nquery_prefix = 'stale: '\ninput_suffix = 'suffix'\n[vector.embeddings.servers.old]\nendpoint = 'http://127.0.0.1:1/v1'\n")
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
		clitest.WriteEmbeddingsResponse(t, w, len(request.Inputs), 3)
	}))
	t.Cleanup(server.Close)
	oldRestart := vectors.RestartEmbeddingsDaemon
	t.Cleanup(func() { vectors.RestartEmbeddingsDaemon = oldRestart })
	vectors.RestartEmbeddingsDaemon = func(context.Context, io.Writer) error { return errors.New("stop after save") }
	cmd := newRootCommand()
	cmd.SetContext(t.Context())
	cmd.SetArgs([]string{"index", "embeddings", "switch", server.URL, "--model", "gemini-embedding-2", "--dimension", "3", "--api", "kit", "--reset-recipe"})
	require.ErrorContains(t, cmd.Execute(), "stop after save")
	cfg, err := config.LoadReadOnly()
	require.NoError(t, err)
	assert.Equal(t, "kit", cfg.Vector.Embeddings.Servers["default"].API)
	assert.NotEqual(t, "stale: ", cfg.Vector.Embeddings.QueryPrefix)
	assert.Empty(t, cfg.Vector.Embeddings.InputSuffix)
	document, err := vectors.NewVectorEncoder(cfg.Vector.Embeddings, "", embedconfig.RoleDocument, false)
	require.NoError(t, err)
	_, err = document.Encode(t.Context(), []string{"hello"})
	require.NoError(t, err)
	require.Len(t, inputs, 2)
	assert.Equal(t, embedconfig.RoleQuery, inputs[0].Role)
	assert.True(t, strings.HasPrefix(inputs[0].Text, "task: search result | query: "))
	assert.Equal(t, embedclient.Input{Role: embedconfig.RoleDocument, Text: "title: none | text: hello"}, inputs[1])
}
