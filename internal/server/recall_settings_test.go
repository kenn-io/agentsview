package server_test

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"

	"go.kenn.io/agentsview/internal/config"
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
func recallModelServer(t *testing.T, reason string) (*httptest.Server, *string) {
	t.Helper()
	auth := new(string)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		*auth = r.Header.Get("Authorization")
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
	te := setup(t)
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
	assert.Equal(t, recallSettingsBody{
		Enabled: true, Endpoint: server.URL + "/…", Model: "m",
		APIKeySource: "saved", Available: true,
	}, got.RecallExtract)
	assert.True(t, got.RestartRequired, "the running daemon still has the old setup")

	w = te.put(t, "/api/v1/settings", `{"recall_extract":{"enabled":false}}`)
	assertStatus(t, w, http.StatusOK)
	assert.NotContains(t, w.Body.String(), "sekret")
	assert.NotContains(t, w.Body.String(), "secret-path")
	got = decode[recallSettingsResponse](t, w)
	assert.Equal(t, recallSettingsBody{Endpoint: server.URL + "/…", Model: "m", APIKeySource: "saved", Available: true}, got.RecallExtract)
}

func TestRecallSettingsRejectsInvalidInput(t *testing.T) {
	t.Parallel()
	te := setup(t)
	for name, body := range map[string]string{
		"no address": `{"enabled":true,"model":"m"}`,
		"not a url":  `{"enabled":true,"endpoint":"localhost","model":"m"}`,
	} {
		w := te.put(t, "/api/v1/settings", `{"recall_extract":`+body+`}`)
		assert.Equal(t, http.StatusBadRequest, w.Code, name)
	}
	got := decode[recallSettingsResponse](t, te.get(t, "/api/v1/settings"))
	assert.False(t, got.RecallExtract.Enabled)
	assert.False(t, got.RestartRequired)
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
	assert.Equal(t, "Bearer typed", *auth)
}

func TestRecallTestSendsSavedKeyOnlyToSavedAddress(t *testing.T) {
	t.Parallel()
	te := setup(t)
	saved, savedAuth := recallModelServer(t, "stop")
	other, otherAuth := recallModelServer(t, "stop")
	assertStatus(t, te.put(t, "/api/v1/settings",
		`{"recall_extract":{"enabled":true,"endpoint":"`+saved.URL+`/v1","model":"m","api_key":"saved-key"}}`), http.StatusOK)

	w := te.post(t, "/api/v1/config/recall/test", `{"endpoint":"`+other.URL+`/v1"}`)
	assertStatus(t, w, http.StatusOK)
	assert.Empty(t, *otherAuth, "a saved key must not follow a typed address")

	w = te.post(t, "/api/v1/config/recall/test", `{}`)
	assertStatus(t, w, http.StatusOK)
	assert.Equal(t, "Bearer saved-key", *savedAuth)
}

func TestRecallTestChecksModelCanFinishAnAnswer(t *testing.T) {
	t.Parallel()
	te := setup(t)
	works, _ := recallModelServer(t, "stop")
	cutOff, _ := recallModelServer(t, "length")

	w := te.post(t, "/api/v1/config/recall/test",
		`{"endpoint":"`+works.URL+`/v1","model":"m"}`)
	assertStatus(t, w, http.StatusOK)

	w = te.post(t, "/api/v1/config/recall/test",
		`{"endpoint":"`+cutOff.URL+`/v1","model":"m"}`)
	assertStatus(t, w, http.StatusBadGateway)
	assert.Contains(t, w.Body.String(), "This model can't finish an answer. Pick another.")
}

func TestRecallTestExplainsBusyModelServer(t *testing.T) {
	t.Parallel()
	te := setup(t)
	for _, status := range []int{http.StatusTooManyRequests, http.StatusServiceUnavailable} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(status)
			}))
			t.Cleanup(server.Close)
			w := te.post(t, "/api/v1/config/recall/test", `{"endpoint":"`+server.URL+`/v1","model":"m"}`)
			assertStatus(t, w, http.StatusBadGateway)
			assert.Contains(t, w.Body.String(), "The model server is busy or slow. Try Test again.")
		})
	}
}

func TestRecallTestMasksAddressInErrors(t *testing.T) {
	t.Parallel()
	te := setup(t)
	dead := httptest.NewServer(http.NotFoundHandler())
	url := dead.URL
	dead.Close()

	w := te.post(t, "/api/v1/config/recall/test",
		`{"endpoint":"`+url+`/token-in-path/v1?api_key=sekret"}`)
	assertStatus(t, w, http.StatusBadGateway)
	assert.NotContains(t, w.Body.String(), "token-in-path")
	assert.NotContains(t, w.Body.String(), "sekret")
	assert.Contains(t, w.Body.String(),
		"Can't reach the model server. Check the address and that the server is running.")
	assert.NotContains(t, w.Body.String(), "connection refused")
}

func TestRecallTestExplainsRejectedModelPlainly(t *testing.T) {
	t.Parallel()
	te := setup(t)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"error":{"message":"\"embedder\" does not support chat"}}`))
	}))
	t.Cleanup(server.Close)

	w := te.post(t, "/api/v1/config/recall/test",
		`{"endpoint":"`+server.URL+`/v1","model":"embedder"}`)
	assertStatus(t, w, http.StatusBadGateway)
	assert.Contains(t, w.Body.String(), "embedder can't write Recall entries. Pick another model.")
	assert.NotContains(t, w.Body.String(), "HTTP 400")
	assert.NotContains(t, w.Body.String(), "does not support chat")
}

func TestRecallSettingsSaveAloneOrNotAtAll(t *testing.T) {
	t.Parallel()
	te := setup(t)
	server, _ := recallModelServer(t, "stop")
	w := te.put(t, "/api/v1/settings",
		`{"chart_palette":"matplotlib","recall_extract":{"enabled":true,"endpoint":"`+server.URL+`/v1","model":"m"}}`)
	assertStatus(t, w, http.StatusBadRequest)

	w = te.get(t, "/api/v1/settings")
	assert.False(t, decode[recallSettingsResponse](t, w).RecallExtract.Enabled)
	assert.NotContains(t, w.Body.String(), `"chart_palette":"matplotlib"`)
}
