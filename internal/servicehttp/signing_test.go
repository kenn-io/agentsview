package servicehttp

import (
	"crypto/rand"
	"encoding/base64"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/apiclient"
	"go.kenn.io/agentsview/internal/requestsign"
	"go.kenn.io/agentsview/internal/service"
	"go.kenn.io/agentsview/internal/testutil"
)

func signedReaderServer(t *testing.T, handler http.HandlerFunc) *httptest.Server {
	t.Helper()
	secret := make([]byte, 64)
	_, err := rand.Read(secret)
	require.NoError(t, err)
	dir := testutil.PrivateTempDir(t)
	keyFile := filepath.Join(dir, "key")
	testutil.WritePrivateFile(t, keyFile, base64.StdEncoding.EncodeToString(secret))
	state := filepath.Join(dir, "replay.db")
	require.NoError(t, requestsign.InitReplay(t.Context(), state))
	replay, err := requestsign.OpenReplay(t.Context(), state)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, replay.Close()) })
	ts := httptest.NewUnstartedServer(nil)
	t.Cleanup(ts.Close)
	verifier, err := requestsign.NewVerifier(requestsign.VerifyConfig{ExternalURL: "https://" + ts.Listener.Addr().String(), Replay: replay, Keys: func() (map[string]requestsign.Key, error) {
		return map[string]requestsign.Key{"reader": {ID: "reader", Secret: secret}}, nil
	}})
	require.NoError(t, err)
	ts.Config.Handler = verifier.Wrap(handler, nil, nil)
	ts.StartTLS()
	t.Setenv("AGENTSVIEW_SIGNING_URL", ts.URL)
	t.Setenv("AGENTSVIEW_SIGNING_KEY_ID", "reader")
	t.Setenv("AGENTSVIEW_SIGNING_KEY_FILE", keyFile)
	return ts
}

func TestSignedReaderDiscoversNonRecordingRecall(t *testing.T) {
	ts := signedReaderServer(t, func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "Bearer test", r.Header.Get("Authorization"))
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/v1/version":
			w.Header().Set("X-Agentsview-Recall-Queries", "non-recording")
			_, _ = w.Write([]byte(`{"api_version":4,"read_only":true}`))
		case "/api/v1/recall/query":
			_, _ = w.Write([]byte(`{"mode":"lexical","recall_entries":[],"session_matches":[]}`))
		default:
			assert.Failf(t, "unexpected request", "path: %s", r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	})
	api, err := apiclient.NewHTTPClient(ts.URL, "test", ts.Client())
	require.NoError(t, err)
	caps, err := probeHTTPServerCapabilities(t.Context(), api)
	require.NoError(t, err)
	require.True(t, caps.ReadOnly)
	backend := NewHTTPBackendForServer(ts.URL, "test", caps).(*httpBackend)
	backend.client = ts.Client()
	backend.longRunningClient = ts.Client()
	assert.True(t, service.SupportsRecallQueries(backend))
	assert.Empty(t, backend.sessionWebURL("claude:abc"), "signed machine listeners serve no browser UI")
	_, err = backend.QueryRecallEntries(t.Context(), service.RecallQuery{Query: "sample", Mode: "lexical"})
	require.NoError(t, err)
	_, err = backend.Sync(t.Context(), service.SyncInput{})
	require.Error(t, err, "read-only permission must remain independent of recall capability")
}
