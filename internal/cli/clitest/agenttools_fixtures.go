package clitest

import (
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"go.kenn.io/agentsview/internal/cli/runtimestate"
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
