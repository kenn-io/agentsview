package servicehttp

import (
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/requestsign"
	"go.kenn.io/agentsview/internal/service"
)

func TestResolveLegacySessionID(t *testing.T) {
	for _, tc := range []struct {
		name        string
		status      int
		body        string
		unsupported bool
	}{
		{name: "old server", status: http.StatusOK, body: `{"ids":[]}`, unsupported: true},
		{name: "old server without route", status: http.StatusNotFound, unsupported: true},
		{name: "server error", status: http.StatusInternalServerError},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var upgraded atomic.Bool
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				if upgraded.Load() {
					w.Header().Set("Content-Type", "application/json")
					_, _ = w.Write([]byte(`{"ids":["codex:abc"],"candidate_order":true}`))
					return
				}
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(tc.status)
				_, _ = w.Write([]byte(tc.body))
			}))
			t.Cleanup(server.Close)
			backend := NewHTTPBackend(server.URL, "", false, "").(*httpBackend)
			_, err := backend.ResolveLegacySessionID(t.Context(), "abc")
			if tc.unsupported {
				require.ErrorIs(t, err, service.ErrRawLookupUnsupported)
				upgraded.Store(true)
				id, err := backend.ResolveLegacySessionID(t.Context(), "abc")
				require.NoError(t, err)
				assert.Equal(t, "codex:abc", id)
			} else {
				require.Error(t, err)
				assert.NotErrorIs(t, err, service.ErrRawLookupUnsupported)
			}
		})
	}
	t.Run("long signed ID", func(t *testing.T) {
		var requests atomic.Int32
		server := httptest.NewTLSServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
			requests.Add(1)
		}))
		t.Cleanup(server.Close)
		keyFile := filepath.Join(t.TempDir(), "key")
		secret := base64.StdEncoding.EncodeToString([]byte(strings.Repeat("s", 64)))
		require.NoError(t, os.WriteFile(keyFile, []byte(secret), 0o600))
		t.Setenv("AGENTSVIEW_SIGNING_URL", server.URL)
		t.Setenv("AGENTSVIEW_SIGNING_KEY_ID", "reader")
		t.Setenv("AGENTSVIEW_SIGNING_KEY_FILE", keyFile)

		backend := NewHTTPBackend(server.URL, "test", false, "").(*httpBackend)
		backend.client = server.Client()
		require.True(t, backend.signed)
		raw := strings.Repeat("a", 130)
		candidates, err := json.Marshal(parser.SessionIDCandidates(raw))
		require.NoError(t, err)
		query := url.Values{"partial": {raw}, "candidates": {string(candidates)}}
		uri := "/api/v1/session-ids/resolve?" + query.Encode()
		require.Greater(t, len(uri), requestsign.MaxHeaderBytes/2)
		require.Less(t, len(uri), requestsign.MaxHeaderBytes)
		_, err = backend.ResolveLegacySessionID(t.Context(), raw)
		require.ErrorIs(t, err, service.ErrRawLookupUnsupported)
		assert.Zero(t, requests.Load())
	})
}
