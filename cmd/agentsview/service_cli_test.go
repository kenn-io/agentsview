package main

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/cli/agenttools"
	"go.kenn.io/agentsview/internal/cli/clitest"
	"go.kenn.io/agentsview/internal/cli/daemonctl"
	"go.kenn.io/agentsview/internal/cli/daemontest"
	"go.kenn.io/agentsview/internal/cli/query"
	"go.kenn.io/agentsview/internal/cli/runtimestate"
	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/service"
)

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
		{"CLI", query.NewService},
		{"sync", query.SyncService},
		{"MCP", func(ctx context.Context, cfg config.Config, _ daemonctl.Transport) (service.SessionService, func(), error) {
			return agenttools.NewMCPDaemonService(cfg), func() {}, nil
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
