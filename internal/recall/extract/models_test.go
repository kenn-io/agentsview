package extract

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestListModels(t *testing.T) {
	for _, tc := range []struct {
		name, path, key string
		handler         http.HandlerFunc
		check           func(*testing.T, *httptest.Server, []string, error)
	}{
		{"models", "/v1/?api-version=2024-02-01", "k", func(w http.ResponseWriter, r *http.Request) {
			assert.Equal(t, "/v1/models", r.URL.Path)
			assert.Equal(t, "api-version=2024-02-01", r.URL.RawQuery)
			assert.Equal(t, "Bearer k", r.Header.Get("Authorization"))
			_, _ = w.Write([]byte(`{"data":[{"id":"b"},{"id":"a"}]}`))
		}, func(t *testing.T, _ *httptest.Server, models []string, err error) {
			t.Helper()
			require.NoError(t, err)
			assert.Equal(t, []string{"a", "b"}, models)
		}},
		{"redirect", "/open/v1?sig=sekret", "", func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/open/v1/models" {
				http.Redirect(w, r, "/elsewhere", http.StatusTemporaryRedirect)
				return
			}
			assert.Fail(t, "redirect was followed")
		}, func(t *testing.T, server *httptest.Server, _ []string, err error) {
			t.Helper()
			require.ErrorIs(t, err, errRedirectRefused)
			assert.NotContains(t, err.Error(), "sekret")
			assert.NotContains(t, err.Error(), "/open")
			assert.Contains(t, err.Error(), server.URL+"/REDACTED?sig=REDACTED")
		}},
		{"refused key", "/v1", "wrong", func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusUnauthorized)
		}, func(t *testing.T, _ *httptest.Server, _ []string, err error) {
			t.Helper()
			require.ErrorIs(t, err, ErrModelServerRefusedKey)
		}},
		{"malformed redirect", "/v1", "secret-key", func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Location", "http://example.test/%zzsecret-key")
			w.WriteHeader(http.StatusFound)
		}, func(t *testing.T, _ *httptest.Server, _ []string, err error) {
			t.Helper()
			require.ErrorIs(t, err, ErrModelServerUnreachable)
			assert.NotContains(t, err.Error(), "secret-key")
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(tc.handler)
			t.Cleanup(server.Close)
			client := &Client{BaseURL: server.URL + tc.path, APIKey: tc.key}
			models, err := client.ListModels(t.Context())
			tc.check(t, server, models, err)
		})
	}
}
