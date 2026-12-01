package main

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
)

type compactTestClock struct{ now time.Time }

func (c *compactTestClock) Now() time.Time { return c.now }

func TestCompactProgressPrinter(t *testing.T) {
	clock := &compactTestClock{now: time.Unix(1_700_000_000, 0)}
	var out bytes.Buffer
	printer := newCompactProgressPrinter(&out, clock.Now)
	printer.Print(db.CompactProgress{Phase: "pruning"})
	clock.now = clock.now.Add(time.Second)
	printer.Print(db.CompactProgress{Phase: "building", Bytes: 1 << 30, TotalBytes: 2 << 30})
	printer.Print(db.CompactProgress{Phase: "verifying"})
	assert.Equal(t, "[0s] Removing deleted-message records\n[1s] Writing compacted copy: 1.0 GB of about 2.0 GB\n[1s] Checking compacted copy\n", out.String())
}

func compactSSEServer(t *testing.T, body string) *httptest.Server {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Contains(t, r.Header.Get("Accept"), "text/event-stream")
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(server.Close)
	return server
}

func TestRequestDBCompactStream(t *testing.T) {
	server := compactSSEServer(t, "event: progress\ndata: {\"phase\":\"pruning\",\"bytes\":0,\"total_bytes\":0}\n\nevent: progress\ndata: {\"phase\":\"building\",\"bytes\":5,\"total_bytes\":10}\n\nevent: done\ndata: {\"reclaimed_bytes\":42,\"duration_millis\":7}\n\n")
	var phases []string
	result, err := requestDBCompact(t.Context(), transport{URL: server.URL}, "", db.CompactOptions{
		Progress: func(p db.CompactProgress) { phases = append(phases, p.Phase) },
	})
	require.NoError(t, err)
	assert.Equal(t, []string{"pruning", "building"}, phases)
	assert.Equal(t, int64(42), result.ReclaimedBytes)
	assert.Equal(t, int64(7), result.DurationMillis)
}
