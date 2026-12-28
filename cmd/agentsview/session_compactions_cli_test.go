package main

import (
	"fmt"
	"net/http"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/cli/agenttools"
	"go.kenn.io/agentsview/internal/cli/clitest"
	"go.kenn.io/agentsview/internal/cli/daemontest"
	"go.kenn.io/agentsview/internal/cli/runtimetest"
	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/service"
)

func TestCompactionLabelsRequireDaemonSupport(t *testing.T) {
	dir := runtimetest.RuntimeTestDir(t)
	daemontest.ForbidStartBackgroundServeForTransport(t, "use the running daemon")
	host, port, _ := clitest.NewMCPCacheDaemon(t, map[string]http.HandlerFunc{
		"/api/v1/version": func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprintf(w, `{"api_version":%d}`, service.SessionAnnotationsAPIVersion-1)
		},
	})
	runtimetest.WriteDaemonRuntime(t, dir, host, port, "test", false)
	svc := agenttools.NewMCPDaemonService(config.Config{DataDir: dir})
	_, err := service.CompactionSummaries(t.Context(), svc, service.CompactionSummariesRequest{
		ActiveSince: "2024-06-01T00:00:00Z", ExcludeLabels: []string{"skip"},
	})
	require.ErrorContains(t, err, "does not support session labels")
}
