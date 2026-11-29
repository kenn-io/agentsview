package server

import (
	"net/http"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestHostedRawHTTPWorkRefused(t *testing.T) {
	f := newSyncRouteFixture(t)
	cfg := f.srv.cfg
	cfg.RawSync.Hosted = true
	srv := New(cfg, f.db, nil)
	response := serveJSON(t, srv.Handler(), http.MethodPost, "/api/v1/sync", map[string]any{})
	require.Equal(t, http.StatusForbidden, response.Code, response.Body.String())
	require.Contains(t, response.Body.String(), "[raw_sync] hosted")
}
