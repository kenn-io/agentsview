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

func TestResolveLegacySessionIDFallsBackForLongSignedID(t *testing.T) {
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
}
