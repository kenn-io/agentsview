package main

import (
	"bufio"
	"bytes"
	"errors"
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

type compactTestStep struct {
	advance  time.Duration
	progress db.CompactProgress
}

func TestCompactProgressPrinter(t *testing.T) {
	const gib = int64(1 << 30)
	pause := compactTestStep{progress: db.CompactProgress{Phase: "pausing"}}
	tests := []struct {
		name     string
		terminal bool
		steps    []compactTestStep
		err      error
		want     string
	}{
		{
			name: "pipe throttles byte updates to 15 seconds",
			steps: []compactTestStep{
				{advance: 2 * time.Second, progress: db.CompactProgress{Phase: "pausing"}},
				{progress: db.CompactProgress{Phase: "building", Bytes: 0, TotalBytes: 10 * gib}},
				{advance: 14 * time.Second, progress: db.CompactProgress{Phase: "building", Bytes: 3 * gib, TotalBytes: 10 * gib}},
				{advance: time.Second, progress: db.CompactProgress{Phase: "building", Bytes: 4 * gib, TotalBytes: 10 * gib}},
				{advance: time.Second, progress: db.CompactProgress{Phase: "building", Bytes: 10 * gib, TotalBytes: 10 * gib}},
				{progress: db.CompactProgress{Phase: "verifying"}},
				{advance: time.Second, progress: db.CompactProgress{Phase: "hashing", Bytes: 5 * gib, TotalBytes: 5 * gib}},
				{advance: time.Second},
			},
			want: "Saving paused at 2s\n" +
				"Writing compacted copy: 2s, 0 B of about 10.0 GB\n" +
				"Writing compacted copy: 17s, 4.0 GB of about 10.0 GB\n" +
				"Checking compacted copy: 18s\n" +
				"Computing checksum: 19s, 5.0 GB of 5.0 GB\n" +
				"Saving resumed at 20s\n",
		},
		{
			name:     "terminal updates bytes in place",
			terminal: true,
			steps: []compactTestStep{
				pause,
				{advance: time.Second, progress: db.CompactProgress{Phase: "building", Bytes: 1 * gib, TotalBytes: 2 * gib}},
				{advance: time.Second, progress: db.CompactProgress{Phase: "building", Bytes: 2 * gib, TotalBytes: 2 * gib}},
				{progress: db.CompactProgress{Phase: "verifying"}},
			},
			want: "Saving paused at 0s\n" +
				"\rWriting compacted copy: 1s, 1.0 GB of about 2.0 GB\x1b[K" +
				"\rWriting compacted copy: 2s, 2.0 GB of about 2.0 GB\x1b[K\n" +
				"Checking compacted copy: 2s\n" +
				"Saving resumed at 2s\n",
		},
		{
			name: "recoverable failure resumes saving",
			steps: []compactTestStep{
				pause,
				{advance: 3 * time.Second, progress: db.CompactProgress{Phase: "aborted"}},
			},
			err:  errors.New("not enough space"),
			want: "Saving paused at 0s\nSaving resumed at 3s\n",
		},
		{
			name:  "unrecoverable failure keeps saving paused",
			steps: []compactTestStep{pause, {progress: db.CompactProgress{Phase: "installing", Bytes: 1, TotalBytes: 2}}},
			err:   errors.New("restore original archive after failed install"),
			want: "Saving paused at 0s\n" +
				"Replacing archive: 0s, 1 B of 2 B\n" +
				"Saving remains paused until agentsview restarts\n",
		},
		{
			name:  "lost daemon stream leaves the outcome unknown",
			steps: []compactTestStep{pause},
			err:   fmt.Errorf("%w: unexpected EOF", errCompactStreamLost),
			want:  "Saving paused at 0s\nSaving may still be paused; restarting agentsview resumes it\n",
		},
		{
			name: "refused before pausing prints nothing",
			err:  errors.New("another archive maintenance operation is already running"),
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			clock := &compactTestClock{now: time.Unix(1_700_000_000, 0)}
			var out bytes.Buffer
			printer := newCompactProgressPrinter(&out, tt.terminal, clock.Now)
			for _, step := range tt.steps {
				clock.now = clock.now.Add(step.advance)
				if step.progress.Phase != "" {
					printer.Print(step.progress)
				}
			}
			printer.Finish(tt.err)
			assert.Equal(t, tt.want, out.String())
		})
	}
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
