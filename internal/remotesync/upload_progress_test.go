package remotesync

import (
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestHTTPSourceIdleSlowReceiver(t *testing.T) {
	var progressHeader atomic.Bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		progressHeader.Store(r.Header.Get("X-AgentsView-Remote-Sync-Progress-Interval") != "")
		buf := make([]byte, 8)
		for {
			n, err := r.Body.Read(buf)
			if n > 0 {
				if progressHeader.Load() {
					w.WriteHeader(http.StatusProcessing)
				}
				time.Sleep(100 * time.Millisecond) //nolint:kennlint // sleeptest: exercise a slow receiver across the idle limit
			}
			if err != nil {
				break
			}
		}
		SetProtocolHeader(w.Header())
		_, _ = w.Write([]byte("archive"))
	}))
	defer server.Close()
	source := HTTPSource{URL: server.URL, Client: newHTTPClient(testHTTPIdle), idleTimeout: testHTTPIdle} //nolint:kennlint // deadlinetest: the server reads a request slowly
	stream, err := source.Archive(t.Context(), ArchiveRequest{DeltaFiles: []string{"/one/long/file/name", "/another/long/file/name"}})
	require.NoError(t, err)
	defer stream.Body.Close()
	body, err := io.ReadAll(stream.Body)
	require.NoError(t, err)
	assert.Equal(t, "archive", string(body))
	assert.True(t, progressHeader.Load())
}

func TestHTTPSourceIdleStalledReceiver(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		buf := make([]byte, 1)
		_, _ = r.Body.Read(buf)
		w.WriteHeader(http.StatusProcessing)
		select {
		case <-r.Context().Done():
		case <-time.After(2 * time.Second):
		}
	}))
	defer server.Close()
	source := HTTPSource{URL: server.URL, Client: newHTTPClient(testHTTPIdle), idleTimeout: testHTTPIdle} //nolint:kennlint // deadlinetest: the receiver stalls
	_, err := source.Archive(t.Context(), ArchiveRequest{DeltaFiles: []string{"/one/long/file/name"}})
	require.Error(t, err)
	assert.True(t, IsHostUnavailable(err), "error: %v", err)
}
