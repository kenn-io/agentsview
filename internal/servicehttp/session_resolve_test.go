package servicehttp

import (
	"encoding/base64"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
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
	_, err := backend.ResolveLegacySessionID(t.Context(), strings.Repeat("a", 240))
	require.ErrorIs(t, err, service.ErrRawLookupUnsupported)
	assert.Zero(t, requests.Load())
}
