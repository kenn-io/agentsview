package daemonctl

import (
	"encoding/json/v2"
	"io"
	"net"
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/cli/runtimestate"
)

func startupGet(t *testing.T, url, accept string) (int, string) {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, url, nil)
	require.NoError(t, err)
	req.Header.Set("Accept", accept)
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	return resp.StatusCode, string(body)
}

func TestServeStartupPageNamesTheStepThenHandsOverThePort(t *testing.T) {
	t.Parallel()
	listener, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { _ = listener.Close() })
	url := "http://" + listener.Addr().String()

	began := time.Date(2026, 1, 2, 3, 0, 0, 0, time.UTC)
	progress := runtimestate.NewStartupStateWriter(t.TempDir(), func() time.Time { return began })
	progress.SetPhaseDetail("opening database", "updating database indexes")
	stop := ServeStartupPage(t.Context(), listener, progress,
		func() time.Time { return began.Add(72 * time.Second) })
	t.Cleanup(stop)

	status, body := startupGet(t, url+"/api/v1/sync/status", "application/json")
	assert.Equal(t, http.StatusServiceUnavailable, status)
	var got map[string]any
	require.NoError(t, json.Unmarshal([]byte(body), &got))
	assert.Equal(t, map[string]any{
		"code":            "daemon_starting",
		"error":           "AgentsView is starting: Updating database indexes",
		"step":            "Updating database indexes",
		"elapsed_seconds": float64(72),
	}, got)

	status, body = startupGet(t, url+"/sessions/abc", "text/html,application/xhtml+xml")
	assert.Equal(t, http.StatusServiceUnavailable, status)
	assert.Contains(t, body, `<span id="step" role="status">Updating database indexes</span>`)

	stop()
	app := &http.Server{
		Handler:           http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "app") }),
		ReadHeaderTimeout: time.Minute,
	}
	served := make(chan error, 1)
	go func() { served <- app.Serve(listener) }()
	t.Cleanup(func() {
		_ = app.Close()
		assert.ErrorIs(t, <-served, http.ErrServerClosed)
	})
	status, body = startupGet(t, url, "text/html")
	assert.Equal(t, http.StatusOK, status)
	assert.Equal(t, "app", body)
}
