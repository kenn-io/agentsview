package servicehttp

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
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
		wantID      string
	}{
		{name: "old server", status: http.StatusOK, body: `{"ids":[]}`, unsupported: true},
		{name: "old server without route", status: http.StatusNotFound, unsupported: true},
		{name: "server error", status: http.StatusInternalServerError},
		{name: "candidate order", status: http.StatusOK, body: `{"ids":["codex:abc"],"candidate_order":true}`, wantID: "codex:abc"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(tc.status)
				_, _ = w.Write([]byte(tc.body))
			}))
			t.Cleanup(server.Close)
			backend := NewHTTPBackend(server.URL, "", false, "").(*httpBackend)
			backend.apiVersion = 46
			id, err := backend.ResolveLegacySessionID(t.Context(), "abc")
			if tc.wantID != "" {
				require.NoError(t, err)
				assert.Equal(t, tc.wantID, id)
			} else if tc.unsupported {
				require.ErrorIs(t, err, service.ErrRawLookupUnsupported)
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
		backend.apiVersion = 46
		backend.client = server.Client()
		require.True(t, backend.signed)
		candidateCount := len(parser.SessionIDCandidates("a"))
		require.Positive(t, candidateCount)
		rawLength := requestsign.MaxHeaderBytes / (2 * candidateCount)
		require.Positive(t, rawLength)
		var raw, uri string
		for {
			raw = strings.Repeat("a", rawLength)
			candidates, err := json.Marshal(parser.SessionIDCandidates(raw))
			require.NoError(t, err)
			query := url.Values{"partial": {raw}, "candidates": {string(candidates)}}
			uri = "/api/v1/session-ids/resolve?" + query.Encode()
			if len(uri) <= requestsign.MaxHeaderBytes/2 {
				rawLength++
			} else if len(uri) >= requestsign.MaxHeaderBytes {
				rawLength--
			}
			if len(uri) > requestsign.MaxHeaderBytes/2 && len(uri) < requestsign.MaxHeaderBytes {
				break
			}
			require.Positive(t, rawLength)
		}
		require.Greater(t, len(uri), requestsign.MaxHeaderBytes/2)
		require.Less(t, len(uri), requestsign.MaxHeaderBytes)
		_, err := backend.ResolveLegacySessionID(t.Context(), raw)
		require.ErrorIs(t, err, service.ErrRawLookupUnsupported)
		assert.Zero(t, requests.Load())
	})
}

func TestResolveLegacySessionIDVersionGate(t *testing.T) {
	for _, tc := range []struct {
		name            string
		known, reported int
		wantPaths       []string
		unsupported     bool
	}{
		{name: "known old", known: 45, wantPaths: []string{}, unsupported: true},
		{name: "unknown old", reported: 29, wantPaths: []string{"/api/v1/version"}, unsupported: true},
		{name: "unknown current", reported: 46, wantPaths: []string{"/api/v1/version", "/api/v1/session-ids/resolve"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var paths []string
			ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				paths = append(paths, r.URL.Path)
				w.Header().Set("Content-Type", "application/json")
				if r.URL.Path == "/api/v1/version" {
					_, _ = fmt.Fprintf(w, `{"api_version":%d}`, tc.reported)
					return
				}
				_, _ = w.Write([]byte(`{"ids":["codex:abc"],"candidate_order":true}`))
			}))
			t.Cleanup(ts.Close)
			backend := NewHTTPBackendForServer(ts.URL, "", HTTPServerCapabilities{APIVersion: tc.known}).(*httpBackend)
			id, err := backend.ResolveLegacySessionID(t.Context(), "abc")
			if tc.unsupported {
				require.ErrorIs(t, err, service.ErrRawLookupUnsupported)
			} else {
				require.NoError(t, err)
				assert.Equal(t, "codex:abc", id)
			}
			assert.Equal(t, tc.wantPaths, append([]string{}, paths...))
		})
	}
}
