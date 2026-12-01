package main

import (
	"bufio"
	"bytes"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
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
	printer.Print(db.CompactProgress{Phase: "paused"})
	clock.now = clock.now.Add(time.Second)
	printer.Print(db.CompactProgress{Phase: "building", Bytes: 1 << 30, TotalBytes: 2 << 30})
	printer.Print(db.CompactProgress{Phase: "resumed"})
	assert.Equal(t, "[0s] Archive writes paused\n[1s] Writing compacted copy: 1.0 GB of about 2.0 GB\n[1s] Archive writes resumed\n", out.String())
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
	const pausing = "event: progress\ndata: {\"phase\":\"pausing\",\"bytes\":0,\"total_bytes\":0}\n\n"
	tests := []struct {
		name       string
		body       string
		wantPhases []string
		wantErr    string
		wantLost   bool
		wantResult int64
	}{
		{
			name: "progress then done",
			body: pausing +
				"event: progress\ndata: {\"phase\":\"hashing\",\"bytes\":5,\"total_bytes\":10}\n\n" +
				"event: done\ndata: {\"reclaimed_bytes\":42,\"duration_ms\":7}\n\n",
			wantPhases: []string{"pausing", "hashing"},
			wantResult: 42,
		},
		{
			name: "aborted then error",
			body: pausing +
				"event: progress\ndata: {\"phase\":\"aborted\",\"bytes\":0,\"total_bytes\":0}\n\n" +
				"event: error\ndata: {\"error\":\"insufficient space\"}\n\n",
			wantPhases: []string{"pausing", "aborted"},
			wantErr:    "insufficient space",
		},
		{
			name:       "stream without done leaves the outcome unknown",
			body:       pausing,
			wantPhases: []string{"pausing"},
			wantErr:    "missing done event",
			wantLost:   true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			server := compactSSEServer(t, tt.body)
			var phases []string
			result, err := requestDBCompact(t.Context(), transport{URL: server.URL}, "", db.CompactOptions{
				Progress: func(p db.CompactProgress) { phases = append(phases, p.Phase) },
			})
			assert.Equal(t, tt.wantPhases, phases)
			if tt.wantErr != "" {
				require.ErrorContains(t, err, tt.wantErr)
				if tt.wantLost {
					require.ErrorIs(t, err, errCompactStreamLost)
				} else {
					require.NotErrorIs(t, err, errCompactStreamLost)
				}
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.wantResult, result.ReclaimedBytes)
		})
	}
}

func TestRequestDBCompactStreamLost(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		conn, buf, err := http.NewResponseController(w).Hijack()
		if !assert.NoError(t, err) {
			return
		}
		defer conn.Close()
		writeTruncatedSSE(buf)
	}))
	t.Cleanup(server.Close)

	_, err := requestDBCompact(t.Context(), transport{URL: server.URL}, "", db.CompactOptions{})

	require.ErrorIs(t, err, errCompactStreamLost)
}

// writeTruncatedSSE promises more body than it sends, so the client sees the
// connection drop mid-stream.
func writeTruncatedSSE(buf *bufio.ReadWriter) {
	event := "event: progress\ndata: {\"phase\":\"pausing\"}\n\n"
	_, _ = buf.WriteString(strings.Join([]string{
		"HTTP/1.1 200 OK",
		"Content-Type: text/event-stream",
		fmt.Sprintf("Content-Length: %d", len(event)+100),
		"", event,
	}, "\r\n"))
	_ = buf.Flush()
}
