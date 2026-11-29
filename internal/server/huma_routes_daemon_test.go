package server

import (
	"context"
	"encoding/json/v2"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/kit/atomicfile"
)

func TestDaemonPersistenceDisablesShutdownAndPreservesSyncIdle(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		stopped, suspended, published := false, false, false
		tracker := NewIdleTracker(2*time.Second, func() { stopped = true })
		tracker.SetSyncIdle(time.Second, func() { suspended = true })
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		go tracker.Run(ctx)
		s := New(config.Config{PublicURL: "http://localhost", PublicOrigins: []string{"http://localhost"}}, nil, nil, WithIdleTracker(tracker), WithDaemonPersistence(func() error { published = true; return nil }))
		req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "http://localhost/api/v1/daemon/persist", nil)
		req.Header.Set("Origin", "http://localhost")
		req.RemoteAddr = "127.0.0.1:1234"
		w := httptest.NewRecorder()
		s.Handler().ServeHTTP(w, req)
		require.Equal(t, http.StatusOK, w.Code, w.Body.String())
		assert.True(t, published)
		time.Sleep(5 * time.Second)
		synctest.Wait()
		assert.False(t, stopped)
		assert.True(t, suspended)
	})
}

func TestDaemonPersistencePublicationFailureKeepsIdleExit(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		stopped := false
		tracker := NewIdleTracker(time.Second, func() { stopped = true })
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		go tracker.Run(ctx)
		s := New(config.Config{PublicURL: "http://localhost", PublicOrigins: []string{"http://localhost"}}, nil, nil, WithIdleTracker(tracker), WithDaemonPersistence(func() error { return errors.New("publication failed") }))
		req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "http://localhost/api/v1/daemon/persist", nil)
		req.Header.Set("Origin", "http://localhost")
		req.RemoteAddr = "127.0.0.1:1234"
		w := httptest.NewRecorder()
		s.Handler().ServeHTTP(w, req)
		require.Equal(t, http.StatusInternalServerError, w.Code, w.Body.String())
		time.Sleep(2 * time.Second)
		synctest.Wait()
		assert.True(t, stopped)
	})
}

func TestDaemonPersistenceUnavailableWithoutPublisher(t *testing.T) {
	s := New(config.Config{PublicURL: "http://localhost", PublicOrigins: []string{"http://localhost"}}, nil, nil)
	req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "http://localhost/api/v1/daemon/persist", nil)
	req.Header.Set("Origin", "http://localhost")
	req.RemoteAddr = "127.0.0.1:1234"
	w := httptest.NewRecorder()
	s.Handler().ServeHTTP(w, req)
	assert.Equal(t, http.StatusNotImplemented, w.Code, w.Body.String())
}

func TestDaemonPersistenceDuringArchiveRebuild(t *testing.T) {
	f := newSyncRouteFixture(t, withStaleDB())
	published := false
	f.srv.persistDaemon = func() error { published = true; return nil }
	require.NoError(t, f.db.CloseWriter())
	res := serveJSON(t, f.handler, http.MethodPost, "/api/v1/daemon/persist", nil)
	require.Equal(t, http.StatusOK, res.Code, res.Body.String())
	assert.True(t, published)
}

func TestDaemonRestart(t *testing.T) {
	f := newSyncRouteFixture(t, withStaleDB())
	settingsFor := func(handler http.Handler) bool {
		t.Helper()
		res := serveJSON(t, handler, http.MethodGet, "/api/v1/settings", nil)
		require.Equal(t, http.StatusOK, res.Code, res.Body.String())
		var body struct {
			RestartSupported bool `json:"restart_supported"`
		}
		require.NoError(t, json.Unmarshal(res.Body.Bytes(), &body))
		return body.RestartSupported
	}
	settings := func() bool { t.Helper(); return settingsFor(f.handler) }
	assert.False(t, settings())
	res := serveJSON(t, f.handler, http.MethodPost, "/api/v1/daemon/restart", nil)
	require.Equal(t, http.StatusNotImplemented, res.Code, res.Body.String())
	assert.Contains(t, res.Body.String(), "Restart AgentsView the way you started it")

	f.srv.mu.Lock()
	f.srv.cfg.Host = "example"
	f.srv.mu.Unlock()
	called := false
	f.srv.restartDaemon = func(ctx context.Context, cfg config.Config) error {
		called = true
		assert.Equal(t, "example", cfg.Host)
		assert.NoError(t, ctx.Err())
		return nil
	}
	assert.True(t, settings())
	// Restart must remain available when the archive writer is closed.
	require.NoError(t, f.db.CloseWriter())
	res = serveJSON(t, f.handler, http.MethodPost, "/api/v1/daemon/restart", nil)
	require.Equal(t, http.StatusOK, res.Code, res.Body.String())
	assert.True(t, called)

	f.srv.restartDaemon = func(context.Context, config.Config) error { return errors.New("launch failed") }
	res = serveJSON(t, f.handler, http.MethodPost, "/api/v1/daemon/restart", nil)
	assert.Equal(t, http.StatusInternalServerError, res.Code, res.Body.String())

	// Restart support follows the installed callback, not the archive mode: a
	// read-only archive (a hosted workstation) restarts when one is installed
	// and, as a replica server with none, stays unsupported. Both cases stay.
	// "with callback" alone fails a !ReadOnly() gate, and "without callback" is
	// the only one that fails a `|| ReadOnly()` support condition, since the
	// earlier no-callback checks run on a writable archive.
	path := filepath.Join(t.TempDir(), "sessions.db")
	writable, err := db.OpenIsolated(t.Context(), path)
	require.NoError(t, err)
	require.NoError(t, writable.Close())
	readonly, err := db.OpenReadOnly(t.Context(), path)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, readonly.Close()) })
	require.True(t, readonly.ReadOnly())
	for _, installed := range []bool{false, true} {
		name := map[bool]string{false: "without callback", true: "with callback"}[installed]
		restarted := false
		var opts []Option
		if installed {
			opts = append(opts, WithDaemonRestart(func(_ context.Context, cfg config.Config) error {
				restarted = true
				assert.Equal(t, "127.0.0.1", cfg.Host)
				return nil
			}))
		}
		handler := New(config.Config{Host: "127.0.0.1"}, readonly, nil, opts...).Handler()
		assert.Equal(t, installed, settingsFor(handler), name)
		res = serveJSON(t, handler, http.MethodPost, "/api/v1/daemon/restart", nil)
		if installed {
			assert.Equal(t, http.StatusOK, res.Code, "%s: %s", name, res.Body.String())
			assert.Contains(t, res.Body.String(), `"restarting":true`, name)
		} else {
			assert.Equal(t, http.StatusNotImplemented, res.Code, "%s: %s", name, res.Body.String())
		}
		assert.Equal(t, installed, restarted, name)
	}
}

func TestDaemonPersistencePublishedWriteFailureKeepsDaemonRunning(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		stopped := false
		tracker := NewIdleTracker(time.Second, func() { stopped = true })
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		go tracker.Run(ctx)
		publicationErr := errors.Join(atomicfile.ErrNotDurable, errors.New("directory fsync failed"))
		s := New(config.Config{PublicURL: "http://localhost", PublicOrigins: []string{"http://localhost"}}, nil, nil, WithIdleTracker(tracker), WithDaemonPersistence(func() error { return publicationErr }))
		req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "http://localhost/api/v1/daemon/persist", nil)
		req.Header.Set("Origin", "http://localhost")
		req.RemoteAddr = "127.0.0.1:1234"
		w := httptest.NewRecorder()
		s.Handler().ServeHTTP(w, req)
		require.Equal(t, http.StatusInternalServerError, w.Code, w.Body.String())
		assert.Contains(t, w.Body.String(), "directory fsync failed")
		time.Sleep(5 * time.Second)
		synctest.Wait()
		assert.False(t, stopped, "the visible persistent lifetime must match live shutdown behavior")
	})
}
