package server

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"

	"github.com/stretchr/testify/assert"
)

// A remote caller's path names its own filesystem, not this server's, so
// resolution is refused before the server reads anything.
func TestResolveProjectRefusesNonLocalCallers(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name       string
		remoteAddr string
		xff        string
	}{
		{"remote address", "203.0.113.5:1234", ""},
		{"proxied loopback", "127.0.0.1:1234", "203.0.113.5"},
	}
	for _, tt := range cases {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			srv := testServer(t, 0)
			req := httptest.NewRequestWithContext(t.Context(), http.MethodGet,
				"/api/v1/projects/resolve?cwd="+url.QueryEscape(t.TempDir()), nil)
			req.RemoteAddr = tt.remoteAddr
			if tt.xff != "" {
				req.Header.Set("X-Forwarded-For", tt.xff)
			}
			w := httptest.NewRecorder()
			srv.Handler().ServeHTTP(w, req)
			assert.Equal(t, http.StatusForbidden, w.Code, "body: %s", w.Body.String())
		})
	}
}
