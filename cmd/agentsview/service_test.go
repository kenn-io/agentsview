package main

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/cli/clitest"
	"go.kenn.io/agentsview/internal/cli/daemonctl"
	"go.kenn.io/agentsview/internal/cli/daemontest"
	"go.kenn.io/agentsview/internal/cli/runtimestate"
	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/managedcaddy"
	"go.kenn.io/agentsview/internal/service"
)

// TestNewService_DirectMode verifies that newService opens the
// local SQLite DB and returns a direct-backed service when the
// transport is direct mode. The cleanup function must close the
// DB.
func TestNewService_DirectMode(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "sessions.db")
	seed, err := db.Open(t.Context(), dbPath)
	require.NoError(t, err)
	seed.Close()
	cfg := config.Config{DBPath: dbPath}

	svc, cleanup, err := newService(t.Context(), cfg, daemonctl.Transport{Mode: daemonctl.TransportDirect})
	require.NoError(t, err)
	require.NotNil(t, svc)
	require.NotNil(t, cleanup)
	cleanup()
}

// TestNewService_DirectReadOnly verifies that the DirectReadOnly branch
// opens the DB and returns a read-only service.
func TestNewService_DirectReadOnly(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "sessions.db")
	seed, err := db.Open(t.Context(), dbPath)
	require.NoError(t, err)
	seed.Close()
	cfg := config.Config{DBPath: dbPath}

	svc, cleanup, err := newService(t.Context(), cfg, daemonctl.Transport{
		Mode:           daemonctl.TransportDirect,
		DirectReadOnly: true,
	})
	require.NoError(t, err)
	require.NotNil(t, svc)
	require.NotNil(t, cleanup)
	cleanup()
}

func TestNewService_DirectIncompatibleRefusesWithoutOpeningDB(t *testing.T) {
	t.Parallel()
	dbPath := filepath.Join(t.TempDir(), "missing.db")
	cfg := config.Config{DBPath: dbPath}

	svc, cleanup, err := newService(t.Context(), cfg, daemonctl.Transport{
		Mode:               daemonctl.TransportDirect,
		DirectReadOnly:     true,
		DirectIncompatible: true,
		DirectReason:       "daemon data version 52 is incompatible with client data version 57",
	})

	require.Error(t, err)
	assert.Nil(t, svc)
	assert.Nil(t, cleanup)
	assert.Contains(t, err.Error(), "daemon data version 52 is incompatible")
	assert.Contains(t, err.Error(), "agentsview daemon restart")
	assert.NoFileExists(t, dbPath)
}

func TestNewService_DirectModeMissingDBDoesNotCreate(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "sessions.db")
	cfg := config.Config{DBPath: dbPath}

	svc, cleanup, err := newService(t.Context(), cfg, daemonctl.Transport{Mode: daemonctl.TransportDirect})
	require.Error(t, err)
	assert.Nil(t, svc)
	assert.Nil(t, cleanup)
	assert.NoFileExists(t, dbPath)
}

func TestServicesUseRunningDaemonBrowserURL(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "/base/api/v1/sessions/codex:session:42", r.URL.Path)
		fmt.Fprint(w, `{"id":"codex:session:42"}`)
	}))
	defer server.Close()
	host, port := clitest.SplitTestServerURL(t, server.URL)
	dir := t.TempDir()
	path, err := runtimestate.WriteDaemonRuntimeWithAuthAndNoSync(nil, dir, host, port, "test", "https://viewer.example/base", false, false, false, nil)
	require.NoError(t, err)
	rt := runtimestate.DaemonRuntimeFromRecord(clitest.ReadRuntimeRecord(t, path))
	tr := daemonctl.TransportFromRuntime(rt)
	// A separate client's config may predate startup or change after it.
	cfg := config.Config{DataDir: t.TempDir(), PublicURL: "https://stale.example"}
	daemontest.StubStartBackgroundServeForTransport(t, func(context.Context, *config.Config, time.Duration, bool) (*runtimestate.DaemonRuntime, error) {
		return rt, nil
	})
	for _, tc := range []struct {
		name  string
		build func(context.Context, config.Config, daemonctl.Transport) (service.SessionService, func(), error)
	}{
		{"CLI", newService},
		{"sync", syncService},
		{"MCP", func(ctx context.Context, cfg config.Config, _ daemonctl.Transport) (service.SessionService, func(), error) {
			return newMCPDaemonService(cfg), func() {}, nil
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			svc, cleanup, err := tc.build(t.Context(), cfg, tr)
			require.NoError(t, err)
			defer cleanup()
			detail, err := svc.Get(t.Context(), "codex:session:42")
			require.NoError(t, err)
			assert.Equal(t, "https://viewer.example/base/sessions/codex/session:42", detail.WebURL)
		})
	}
}

func TestServicePreservesIPv6BrowserURL(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "/api/v1/sessions/codex:session:42", r.URL.Path)
		fmt.Fprint(w, `{"id":"codex:session:42"}`)
	}))
	defer server.Close()
	browser := managedcaddy.BrowserURLWithPlatform(config.Config{Host: "::1", Port: 8080}, nil, nil)
	svc, cleanup, err := newService(t.Context(), config.Config{}, daemonctl.Transport{
		Mode: daemonctl.TransportHTTP, URL: server.URL, BrowserURL: browser,
	})
	require.NoError(t, err)
	defer cleanup()
	detail, err := svc.Get(t.Context(), "codex:session:42")
	require.NoError(t, err)
	assert.Equal(t, "http://[::1]:8080/sessions/codex/session:42", detail.WebURL)
}

func TestNewServiceDocbankConfigured(t *testing.T) {
	for _, tc := range []struct {
		mode    string
		invalid bool
	}{{"direct", false}, {"pg", false}, {"direct", true}, {"pg", true}} {
		mode := tc.mode
		t.Run(fmt.Sprintf("%s/invalid=%t", mode, tc.invalid), func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, "sessions.db")
			seed, err := db.Open(t.Context(), path)
			require.NoError(t, err)
			defer seed.Close()
			require.NoError(t, seed.UpsertSession(t.Context(), db.Session{ID: "session-a", Agent: "codex", Project: "example"}))
			require.NoError(t, seed.InsertMessages(t.Context(), []db.Message{{SessionID: "session-a", Ordinal: 2, Role: "assistant", Content: `![image](asset://ba7816bf8f01cfea414140de5dae2223b00361a396177a9cb410ff61f20015ad.png)`}}))
			t.Setenv("DOCBANK_TEST_KEY", "test-key")
			requests := 0
			stub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				requests++
				_, _ = w.Write([]byte(`{"items":[],"total":0}`))
			}))
			defer stub.Close()
			cfg := config.Config{DBPath: path}
			cfg.Integrations.Docbank = config.DocbankIntegration{URL: stub.URL, APIKeyEnv: "DOCBANK_TEST_KEY"}
			if tc.invalid {
				// Validation rejects a query string; the key must not reach the stub.
				cfg.Integrations.Docbank.URL += "?token=1"
			}
			var svc service.SessionService
			var cleanup func()
			if mode == "pg" {
				stubPGReadStore(t, seed)
				svc, cleanup, err = newPGReadService(t.Context(), cfg, config.PGConfig{}, false)
			} else {
				svc, cleanup, err = newService(t.Context(), cfg, daemonctl.Transport{Mode: daemonctl.TransportDirect})
			}
			require.NoError(t, err)
			defer cleanup()
			out, err := service.FileReferences(t.Context(), svc, "session-a")
			require.NoError(t, err)
			if tc.invalid {
				assert.Zero(t, requests)
				assert.Equal(t, "disabled", out.Integration)
				return
			}
			assert.Equal(t, 1, requests)
		})
	}
}
