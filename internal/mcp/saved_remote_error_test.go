package mcp

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/servicehttp"
)

// TestSavedRemoteToolErrorHidesPathAndBody calls a real tool against a saved
// (same-origin) HTTP backend whose hub fails, and checks the text the MCP
// client receives.
func TestSavedRemoteToolErrorHidesPathAndBody(t *testing.T) {
	t.Setenv("AGENTSVIEW_SIGNING_URL", "")
	hub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte(`{"error":"private-response"}`))
	}))
	t.Cleanup(hub.Close)
	svc := servicehttp.NewHTTPBackend(hub.URL+"/private-path-secret", "", false, "", servicehttp.WithSameOrigin())
	server, client := newInMemoryPair(t, newServer(ServeOptions{Service: svc}))
	t.Cleanup(func() {
		require.NoError(t, client.Close())
		require.NoError(t, server.Wait())
	})
	result, err := client.CallTool(t.Context(), callParams(ToolListSessions, map[string]any{}))
	require.NoError(t, err)
	require.True(t, result.IsError)
	var text strings.Builder
	for _, content := range result.Content {
		if item, ok := content.(*mcp.TextContent); ok {
			text.WriteString(item.Text)
		}
	}
	assert.Contains(t, text.String(), "HTTP 500")
	assert.NotContains(t, text.String(), "private-path-secret")
	assert.NotContains(t, text.String(), "private-response")
}
