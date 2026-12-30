package server_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/archivedb"
	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/server"
)

func TestHostedReadOnlyServerCapabilitiesAndGuards(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	dataDir := t.TempDir()
	dbPath := filepath.Join(dataDir, "sessions.db")
	w, err := archivedb.Wrap(db.Open(ctx, dbPath))
	require.NoError(t, err)
	require.NoError(t, w.Close())

	ro, err := archivedb.Wrap(db.OpenReadOnly(ctx, dbPath))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, ro.Close()) })

	restarted := false
	cfg := config.Config{
		Host:           "127.0.0.1",
		Port:           8080,
		DataDir:        dataDir,
		DBPath:         dbPath,
		ArchiveContent: config.ArchiveContentFull,
		RawSync:        config.RawSyncConfig{Hosted: true},
	}
	srv := server.New(
		cfg, ro, nil,
		server.WithDataDir(dataDir),
		server.WithEmbeddingsUnavailableReason(config.ErrHostedRawMode.Error()),
		server.WithDaemonRestart(func(context.Context, config.Config) error {
			restarted = true
			return nil
		}),
	)
	t.Cleanup(func() { require.NoError(t, srv.Shutdown(t.Context())) })
	handler := srv.Handler()

	newReq := func(method, path, body string) *http.Request {
		var rdr *strings.Reader
		if body != "" {
			rdr = strings.NewReader(body)
		} else {
			rdr = strings.NewReader("")
		}
		req := httptest.NewRequestWithContext(ctx, method, "http://127.0.0.1:8080"+path, rdr)
		req.RemoteAddr = "127.0.0.1:12345"
		if method != http.MethodGet {
			req.Header.Set("Origin", "http://127.0.0.1:8080")
		}
		if body != "" {
			req.Header.Set("Content-Type", "application/json")
		}
		return req
	}

	// Settings advertises restart_supported=true because a callback is installed,
	// and POST /api/v1/daemon/restart invokes it.
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, newReq(http.MethodGet, "/api/v1/settings", ""))
	require.Equal(t, http.StatusOK, rec.Code)
	assert.Contains(t, rec.Body.String(), `"restart_supported":true`)

	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, newReq(http.MethodPost, "/api/v1/daemon/restart", ""))
	require.Equal(t, http.StatusOK, rec.Code)
	assert.True(t, restarted)

	// Version must NOT advertise friction_can_enable on a read-only hosted server,
	// and PUT /api/v1/settings {"friction_enabled":true} must return 501.
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, newReq(http.MethodGet, "/api/v1/version", ""))
	require.Equal(t, http.StatusOK, rec.Code)
	version := decode[server.VersionInfo](t, rec)
	assert.True(t, version.ReadOnly)
	assert.False(t, version.FrictionCanEnable)

	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, newReq(http.MethodPut, "/api/v1/settings", `{"friction_enabled":true}`))
	assert.Equal(t, http.StatusNotImplemented, rec.Code)

	// Sync routes refuse hosted mode with 403 and ErrHostedRawMode.
	for _, path := range []string{"/api/v1/sync", "/api/v1/resync"} {
		rec = httptest.NewRecorder()
		handler.ServeHTTP(rec, newReq(http.MethodPost, path, ""))
		assert.Equal(t, http.StatusForbidden, rec.Code, path)
		assert.Contains(t, rec.Body.String(), config.ErrHostedRawMode.Error(), path)
	}

	// Sync status must not falsely advertise collection_off on a read-only hosted archive.
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, newReq(http.MethodGet, "/api/v1/sync/status", ""))
	require.Equal(t, http.StatusOK, rec.Code)
	assert.Contains(t, rec.Body.String(), `"collection_off":false`)

	// Data maintenance mutations reject read-only hosted archives with 501.
	for _, path := range []string{"/api/v1/data/strip-images", "/api/v1/data/migrate-images"} {
		rec = httptest.NewRecorder()
		handler.ServeHTTP(rec, newReq(http.MethodPost, path, `{"confirmed":true}`))
		assert.Equal(t, http.StatusNotImplemented, rec.Code, path)
	}

	// A read-only server without a restart callback still refuses restart with 501.
	noRestart := server.New(cfg, ro, nil, server.WithDataDir(dataDir))
	t.Cleanup(func() { require.NoError(t, noRestart.Shutdown(t.Context())) })
	rec = httptest.NewRecorder()
	noRestart.Handler().ServeHTTP(rec, newReq(http.MethodPost, "/api/v1/daemon/restart", ""))
	assert.Equal(t, http.StatusNotImplemented, rec.Code)
}
