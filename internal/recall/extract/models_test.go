package extract

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestListModels(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "/v1/models", r.URL.Path)
		assert.Equal(t, "api-version=2024-02-01", r.URL.RawQuery)
		assert.Equal(t, "Bearer k", r.Header.Get("Authorization"))
		_, _ = w.Write([]byte(`{"data":[{"id":"b"},{"id":"a"}]}`))
	}))
	t.Cleanup(server.Close)

	client := &Client{BaseURL: server.URL + "/v1/?api-version=2024-02-01", APIKey: "k"}
	models, err := client.ListModels(t.Context())
	require.NoError(t, err)
	assert.Equal(t, []string{"a", "b"}, models)
}

func TestListModelsRefusesRedirectsAndMasksAddress(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/open/v1/models" {
			http.Redirect(w, r, "/elsewhere", http.StatusTemporaryRedirect)
			return
		}
		assert.Fail(t, "redirect was followed")
	}))
	t.Cleanup(server.Close)

	client := &Client{BaseURL: server.URL + "/open/v1?sig=sekret"}
	_, err := client.ListModels(t.Context())
	require.ErrorIs(t, err, errRedirectRefused)
	assert.NotContains(t, err.Error(), "sekret")
	assert.NotContains(t, err.Error(), "/open")
	assert.Contains(t, err.Error(), server.URL+"/REDACTED?sig=REDACTED")
}

func TestListModelsReportsRefusedKey(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
	}))
	t.Cleanup(server.Close)

	client := &Client{BaseURL: server.URL + "/v1", APIKey: "wrong"}
	_, err := client.ListModels(t.Context())
	require.ErrorIs(t, err, ErrModelServerRefusedKey)
}

func TestListModelsWithholdsMalformedRedirect(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Location", "http://example.test/%zzsecret-key")
		w.WriteHeader(http.StatusFound)
	}))
	t.Cleanup(server.Close)

	client := &Client{BaseURL: server.URL + "/v1", APIKey: "secret-key"}
	_, err := client.ListModels(t.Context())
	require.ErrorIs(t, err, ErrModelServerUnreachable)
	assert.NotContains(t, err.Error(), "secret-key")
}

func TestDistillClassifiesTransportFailure(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	server.Close()
	client := testClient(server.URL)
	_, _, err := client.DistillWithRecovery(t.Context(), "prompt", "text", 1)
	require.Error(t, err)
	assert.Equal(t, CallUnreachable, ClassifyCallFailure(err))
}
