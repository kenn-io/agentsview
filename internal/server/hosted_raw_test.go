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
	for _, path := range []string{"/api/v1/sync", "/api/v1/sessions/sync", "/api/v1/embeddings/build"} {
		t.Run(path, func(t *testing.T) {
			body := map[string]any{}
			if path == "/api/v1/sessions/sync" {
				body["id"] = "fixture"
			}
			response := serveJSON(t, srv.Handler(), http.MethodPost, path, body)
			require.Equal(t, http.StatusForbidden, response.Code, response.Body.String())
			require.Contains(t, response.Body.String(), "[raw_sync] hosted")
		})
	}
}
