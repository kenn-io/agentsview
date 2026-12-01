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
	const paused = "event: progress\ndata: {\"phase\":\"paused\",\"bytes\":0,\"total_bytes\":0}\n\n"
	tests := []struct {
		name       string
		body       string
		wantPhases []string
		wantError  bool
		dropped    bool
		wantLost   bool
		wantResult int64
	}{
		{
			name: "progress then done",
			body: paused +
				"event: progress\ndata: {\"phase\":\"building\",\"bytes\":5,\"total_bytes\":10}\n\n" +
				"event: done\ndata: {\"reclaimed_bytes\":42,\"duration_millis\":7}\n\n",
			wantPhases: []string{"paused", "building"},
			wantResult: 42,
		},
		{
			name: "progress then error",
			body: paused +
				"event: error\ndata: {\"error\":\"insufficient space\",\"status\":500}\n\n",
			wantPhases: []string{"paused"},
			wantError:  true,
		},
		{
			name: "connection dropped mid-stream", dropped: true, wantPhases: []string{"paused"}, wantError: true, wantLost: true,
		},
		{
			name:       "stream without done leaves the outcome unknown",
			body:       paused,
			wantPhases: []string{"paused"},
			wantError:  true,
			wantLost:   true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var server *httptest.Server
			if tt.dropped {
				server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
					conn, buf, err := http.NewResponseController(w).Hijack()
					if !assert.NoError(t, err) {
						return
					}
					defer conn.Close()
					writeTruncatedSSE(buf)
				}))
				t.Cleanup(server.Close)
			} else {
				server = compactSSEServer(t, tt.body)
			}
			var phases []string
			result, err := requestDBCompact(t.Context(), transport{URL: server.URL}, "", db.CompactOptions{
				Progress: func(p db.CompactProgress) { phases = append(phases, p.Phase) },
			})
			assert.Equal(t, tt.wantPhases, phases)
			if tt.wantError {
				require.Error(t, err)
				if tt.wantLost {
					require.ErrorIs(t, err, errCompactStreamLost)
				} else {
					require.NotErrorIs(t, err, errCompactStreamLost)
				}
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.wantResult, result.ReclaimedBytes)
			assert.Equal(t, int64(7), result.DurationMillis)
		})
	}
}

// writeTruncatedSSE promises more body than it sends, so the client sees the
// connection drop mid-stream.
func writeTruncatedSSE(buf *bufio.ReadWriter) {
	event := "event: progress\ndata: {\"phase\":\"paused\",\"bytes\":0,\"total_bytes\":0}\n\n"
	_, _ = buf.WriteString(strings.Join([]string{
		"HTTP/1.1 200 OK",
		"Content-Type: text/event-stream",
		fmt.Sprintf("Content-Length: %d", len(event)+100),
		"", event,
	}, "\r\n"))
	_ = buf.Flush()
}
