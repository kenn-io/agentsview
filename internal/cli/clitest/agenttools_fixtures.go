package clitest

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"go.kenn.io/agentsview/internal/cli/runtimestate"
	"go.kenn.io/kit/agenthook"
	"go.kenn.io/kit/agentsetup"
	"go.kenn.io/kit/daemon"
)

// NewMCPCacheDaemon serves routes and counts ping probes. Only daemon
// discovery pings, so the count shows whether a call reused its selection.
func NewMCPCacheDaemon(
	t *testing.T, routes map[string]http.HandlerFunc,
) (host string, port int, pings *atomic.Int32) {
	t.Helper()
	pings = new(atomic.Int32)
	ping := daemon.NewPingHandler(daemon.PingHandlerOptions{Service: runtimestate.DaemonService, Version: "test"})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/ping" {
			pings.Add(1)
			ping.ServeHTTP(w, r)
			return
		}
		handler, ok := routes[r.URL.Path]
		if !assert.True(t, ok, "unexpected request path %s", r.URL.Path) {
			http.NotFound(w, r)
			return
		}
		handler(w, r)
	}))
	t.Cleanup(server.Close)
	host, port = SplitTestServerURL(t, server.URL)
	return host, port, pings
}

// SetDoctorMemoryEnvironment gives the test an empty home and clears every
// agentsview and PostgreSQL variable of the shell. setupHooks is
// &agenttools.SetupHooks.
func SetDoctorMemoryEnvironment(
	t *testing.T, home string,
	setupHooks *func(string, agenthook.InstallOptions) agentsetup.Item,
) {
	t.Helper()
	SetTestHome(t, home)
	t.Setenv("PATH", t.TempDir())
	// Start with no shell settings for setup to add to the Codex entry.
	for _, item := range os.Environ() {
		name, _, _ := strings.Cut(item, "=")
		if strings.HasPrefix(name, "AGENTSVIEW_") || strings.HasPrefix(name, "PG") {
			t.Setenv(name, "")
		}
	}
	for _, name := range []string{
		"AGENT_VIEWER_DATA_DIR",
		"PLUGIN_ROOT",
		"CLAUDE_PLUGIN_ROOT",
		"CLAUDE_CONFIG_DIR",
		"CODEX_HOME",
	} {
		t.Setenv(name, "")
	}
	// Codex reports a new hook untrusted until the user reviews it, so tests
	// of other setup rows stand in a ready hook. Hook tests restore kit's.
	Swap(t, setupHooks, func(string, agenthook.InstallOptions) agentsetup.Item {
		return agentsetup.Item{
			Name: "hooks",
			Check: func(context.Context) (agentsetup.Status, error) {
				return agentsetup.Status{State: agentsetup.StateOK}, nil
			},
			Install: func(context.Context) error { return nil },
		}
	})
}
