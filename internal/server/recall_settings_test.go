package server_test

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"

	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/testutil"
)

type recallSettingsBody struct {
	Enabled      bool   `json:"enabled"`
	Endpoint     string `json:"endpoint"`
	Model        string `json:"model"`
	APIKeySource string `json:"api_key_source"`
	Available    bool   `json:"available"`
}

type recallSettingsResponse struct {
	RecallExtract   recallSettingsBody `json:"recall_extract"`
	RestartRequired bool               `json:"restart_required"`
}

// recallModelServer lists model m, answers chat requests with finish reason
// reason, and records the Authorization header of its last request.
func recallModelServer(t *testing.T, reason string) (*httptest.Server, *atomic.Pointer[string]) {
	t.Helper()
	auth := new(atomic.Pointer[string])
	auth.Store(new(string))
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		authorization := r.Header.Get("Authorization")
		auth.Store(&authorization)
		if strings.HasSuffix(r.URL.Path, "/chat/completions") {
			_, _ = w.Write([]byte(`{"choices":[{"finish_reason":"` + reason +
				`","message":{"content":"{\"entries\":[]}"}}]}`))
			return
		}
		_, _ = w.Write([]byte(`{"data":[{"id":"m"}]}`))
	}))
	t.Cleanup(server.Close)
	return server, auth
}

func TestRecallSettingsSaveNeverReturnsKeyOrPath(t *testing.T) {
	t.Parallel()
	te := setup(t, func(c *config.Config) { c.DataDir = testutil.PrivateTempDir(t) })
	server, _ := recallModelServer(t, "stop")

	w := te.get(t, "/api/v1/settings")
	assertStatus(t, w, http.StatusOK)
	got := decode[recallSettingsResponse](t, w)
	assert.Equal(t, recallSettingsBody{APIKeySource: "none", Available: true}, got.RecallExtract)
	assert.False(t, got.RestartRequired)

	w = te.put(t, "/api/v1/settings",
		`{"recall_extract":{"enabled":true,"endpoint":"`+server.URL+`/secret-path/v1","model":"m","api_key":"sekret"}}`)
	assertStatus(t, w, http.StatusOK)
	assert.NotContains(t, w.Body.String(), "sekret")
	assert.NotContains(t, w.Body.String(), "secret-path")
	got = decode[recallSettingsResponse](t, w)
	assert.True(t, got.RecallExtract.Enabled)
	assert.Contains(t, got.RecallExtract.Endpoint, server.URL)
	assert.Equal(t, "m", got.RecallExtract.Model)
	assert.Equal(t, "saved", got.RecallExtract.APIKeySource)
	assert.True(t, got.RecallExtract.Available)
	assert.True(t, got.RestartRequired, "the running daemon still has the old setup")

	w = te.put(t, "/api/v1/settings", `{"recall_extract":{"enabled":false}}`)
	assertStatus(t, w, http.StatusOK)
	assert.NotContains(t, w.Body.String(), "sekret")
	assert.NotContains(t, w.Body.String(), "secret-path")
	got = decode[recallSettingsResponse](t, w)
	assert.False(t, got.RecallExtract.Enabled)
	assert.Contains(t, got.RecallExtract.Endpoint, server.URL)
	assert.Equal(t, "m", got.RecallExtract.Model)
	assert.Equal(t, "saved", got.RecallExtract.APIKeySource)
	assert.True(t, got.RecallExtract.Available)
}

func TestRecallSettingsRefusedWhenNotWritable(t *testing.T) {
	t.Parallel()
	server, _ := recallModelServer(t, "stop")
	tests := []struct {
		name  string
		setup func(t *testing.T) *testEnv
		// unavailable reports that settings mark Recall unavailable.
		unavailable bool
	}{
		{"read-only mirror", setupPGMode, false},
		{"usage-only archive", func(t *testing.T) *testEnv {
			t.Helper()
			return setup(t, func(c *config.Config) {
				c.ArchiveContent = config.ArchiveContentUsage
			})
		}, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			te := tt.setup(t)
			if tt.unavailable {
				w := te.get(t, "/api/v1/settings")
				assertStatus(t, w, http.StatusOK)
				assert.False(t, decode[recallSettingsResponse](t, w).RecallExtract.Available)
			}
			w := te.put(t, "/api/v1/settings",
				`{"recall_extract":{"enabled":true,"endpoint":"`+server.URL+`/v1","model":"m"}}`)
			assertStatus(t, w, http.StatusNotImplemented)
			w = te.post(t, "/api/v1/config/recall/test", `{"endpoint":"`+server.URL+`/v1"}`)
			assertStatus(t, w, http.StatusNotImplemented)
		})
	}
}

func TestRecallTestListsModelsWithTypedKey(t *testing.T) {
	t.Parallel()
	te := setup(t)
	server, auth := recallModelServer(t, "stop")

	w := te.post(t, "/api/v1/config/recall/test",
		`{"endpoint":"`+server.URL+`/v1","api_key":"typed"}`)
	assertStatus(t, w, http.StatusOK)
	assert.JSONEq(t, `{"models":["m"]}`, w.Body.String())
	assert.Equal(t, "Bearer typed", *auth.Load())
}

func TestRecallTestReportsModelListFailures(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name   string
		status int
		want   string
	}{
		{"rate limited", http.StatusTooManyRequests, "The model server is busy or slow. Try Test again."},
		{"unavailable", http.StatusServiceUnavailable, "The model server is busy or slow. Try Test again."},
		{"unauthorized", http.StatusUnauthorized, "The model server needs an API key."},
		{"unsupported", http.StatusNotFound, "This address doesn't list models."},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			te := setup(t)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(tc.status)
			}))
			t.Cleanup(server.Close)
			w := te.post(t, "/api/v1/config/recall/test", `{"endpoint":"`+server.URL+`/v1"}`)
			assertStatus(t, w, http.StatusBadGateway)
			assert.Contains(t, w.Body.String(), tc.want)
		})
	}
}

func TestRecallTestSendsSavedKeyOnlyToSavedAddress(t *testing.T) {
	t.Parallel()
	te := setup(t, func(c *config.Config) { c.DataDir = testutil.PrivateTempDir(t) })
	saved, savedAuth := recallModelServer(t, "stop")
	other, otherAuth := recallModelServer(t, "stop")
	assertStatus(t, te.put(t, "/api/v1/settings",
		`{"recall_extract":{"enabled":true,"endpoint":"`+saved.URL+`/v1","model":"m","api_key":"saved-key"}}`), http.StatusOK)

	w := te.post(t, "/api/v1/config/recall/test", `{"endpoint":"`+other.URL+`/v1"}`)
	assertStatus(t, w, http.StatusOK)
	assert.Empty(t, *otherAuth.Load(), "a saved key must not follow a typed address")

	w = te.post(t, "/api/v1/config/recall/test", `{}`)
	assertStatus(t, w, http.StatusOK)
	assert.Equal(t, "Bearer saved-key", *savedAuth.Load())
}

func TestRecallTestReportsModelResults(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name   string
		status int
		body   string
		want   string
	}{
		{"works", http.StatusOK, `{"choices":[{"finish_reason":"stop","message":{"content":"{\"entries\":[]}"}}]}`, ""},
		{"cut off", http.StatusOK, `{"choices":[{"finish_reason":"length","message":{"content":"{\"entries\":[]}"}}]}`, "The answer exceeded the output budget. Increase [recall.extract].max_tokens or choose another model."},
		{"rate limited", http.StatusTooManyRequests, "", "The model server is busy or slow. Try Test again."},
		{"unreachable", 0, "", "Can't reach the model server. Check the address and that the server is running."},
		{"rejected", http.StatusBadRequest, `{"error":{"message":"not a chat model"}}`, "m can't write Recall entries. Pick another model."},
		{"redirect", http.StatusTemporaryRedirect, "", "The model server redirected the request. Enter its final base address."},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			te := setup(t)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				if tc.status == http.StatusTemporaryRedirect {
					w.Header().Set("Location", "https://example.test/secret-destination")
				}
				w.WriteHeader(tc.status)
				_, _ = w.Write([]byte(tc.body))
			}))
			if tc.status == 0 {
				server.Close()
			} else {
				t.Cleanup(server.Close)
			}
			w := te.post(t, "/api/v1/config/recall/test", `{"endpoint":"`+server.URL+`/v1","model":"m"}`)
			if tc.want == "" {
				assertStatus(t, w, http.StatusOK)
			} else {
				assertStatus(t, w, http.StatusBadGateway)
				assert.Contains(t, w.Body.String(), tc.want)
				assert.NotContains(t, w.Body.String(), "HTTP ")
				assert.NotContains(t, w.Body.String(), "not a chat model")
				assert.NotContains(t, w.Body.String(), "secret-destination")
			}
		})
	}
}

func TestRecallSettingsRejectedSaveLeavesSettingsUnchanged(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ name, body string }{
		{"missing endpoint", `{"recall_extract":{"enabled":true,"model":"m"}}`},
		{"mixed settings", `{"chart_palette":"matplotlib","recall_extract":{"enabled":true,"endpoint":"http://localhost:11434/v1","model":"m"}}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			te := setup(t)
			w := te.put(t, "/api/v1/settings", tc.body)
			assertStatus(t, w, http.StatusBadRequest)
			w = te.get(t, "/api/v1/settings")
			got := decode[recallSettingsResponse](t, w)
			assert.False(t, got.RecallExtract.Enabled)
			assert.False(t, got.RestartRequired)
			assert.NotContains(t, w.Body.String(), `"chart_palette":"matplotlib"`)
		})
	}
}
