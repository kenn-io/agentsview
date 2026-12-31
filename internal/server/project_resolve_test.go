package server

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/dbtest"
	"go.kenn.io/agentsview/internal/service"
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
			// An allowed Host gets the request past DNS-rebinding protection,
			// so the 403 must come from the resolver's own locality check.
			req.Host = "127.0.0.1:0"
			req.RemoteAddr = tt.remoteAddr
			if tt.xff != "" {
				req.Header.Set("X-Forwarded-For", tt.xff)
			}
			w := httptest.NewRecorder()
			srv.Handler().ServeHTTP(w, req)
			assert.Equal(t, http.StatusForbidden, w.Code, "body: %s", w.Body.String())
			assert.Contains(t, w.Body.String(), "project resolution is only permitted from localhost")
		})
	}
}

// serve --no-sync runs without a sync engine, but sessions it already holds
// were classified with this machine's mapping rules, so resolution must apply
// them too.
func TestResolveProjectAppliesMappingRulesWithoutSyncEngine(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	database := dbtest.OpenTestDBAt(t, filepath.Join(dir, "test.db"))
	const machine = "0123456789abcdef0123456789abcdef"
	_, err := database.CreateWorktreeProjectMapping(t.Context(), db.WorktreeProjectMapping{
		Machine: machine, PathPrefix: dir, Layout: db.WorktreeMappingLayoutExplicit,
		Project: "mapped", Enabled: true,
	})
	require.NoError(t, err)
	srv := New(config.Config{Host: "127.0.0.1", DataDir: dir, InstallationID: machine}, database, nil)

	resolution, err := service.ResolveProject(t.Context(), srv.sessions, dir)
	require.NoError(t, err)
	assert.Equal(t, "mapped", resolution.Project)
	assert.Equal(t, service.ProjectSourceMappingRule, resolution.Source)
}
