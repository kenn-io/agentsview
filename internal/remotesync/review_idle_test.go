package remotesync

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

type slowUploadConn struct{ net.Conn }

func (c slowUploadConn) Write(p []byte) (int, error) {
	time.Sleep(25 * time.Millisecond)
	return c.Conn.Write(p)
}
func TestSilentRemoteDuringSlowUpload(t *testing.T) {
	srv := newCurrentProtocolServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _, _ = io.Copy(io.Discard, r.Body); <-r.Context().Done() }))
	defer srv.Close()
	idle := 100 * time.Millisecond
	client := newHTTPClient(idle) //nolint:kennlint // deadlinetest: the remote reads the upload without responding
	client.Transport.(idleTransport).transport.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
		c, err := (&net.Dialer{}).DialContext(ctx, network, addr)
		if err != nil {
			return nil, err
		}
		return &idleConn{Conn: slowUploadConn{c}, idle: idle}, nil
	}
	files := make([]string, 30000)
	for i := range files {
		files[i] = fmt.Sprintf("/session/%05d/", i) + strings.Repeat("a", 95)
	}
	source := HTTPSource{URL: srv.URL, Client: client}
	start := time.Now()
	_, err := source.Archive(t.Context(), ArchiveRequest{DeltaFiles: files})
	elapsed := time.Since(start)
	var netErr net.Error
	require.ErrorAs(t, err, &netErr)
	require.True(t, netErr.Timeout(), "%v", err)
	require.Less(t, elapsed, 3*idle, "silent remote retained the request for %s", elapsed)
}
