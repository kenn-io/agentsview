package remotesync_test

import (
	"archive/tar"
	"bytes"
	"context"
	"io"
	"net"
	"net/http"
	"path/filepath"
	"testing"
	"time"

	"github.com/klauspost/compress/zstd"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/dbtest"
	"go.kenn.io/agentsview/internal/remotesync"
	"go.kenn.io/agentsview/internal/server"
)

type pacedListener struct {
	net.Listener
	stall bool
	done  <-chan struct{}
}

func (l pacedListener) Accept() (net.Conn, error) {
	c, err := l.Listener.Accept()
	if err != nil {
		return nil, err
	}
	return &pacedConn{Conn: c, stall: l.stall, done: l.done, header: make([]byte, 0)}, nil
}

type pacedConn struct {
	net.Conn
	stall     bool
	done      <-chan struct{}
	header    []byte
	bodyBytes int
}

func (c *pacedConn) Write(p []byte) (int, error) {
	written := 0
	for len(p) > 0 {
		if c.stall && c.bodyBytes >= 1 {
			<-c.done
			return written, net.ErrClosed
		}
		chunk := p[:min(len(p), 16)]
		if c.stall && c.header != nil {
			combined := append(append([]byte(nil), c.header...), chunk...)
			if end := bytes.Index(combined, []byte("\r\n\r\n")); end >= 0 {
				chunk = chunk[:min(len(chunk), end+5-len(c.header))]
			}
		}
		n, err := c.Conn.Write(chunk)
		if c.stall && n > 0 {
			if c.header != nil {
				c.header = append(c.header, p[:n]...)
				if end := bytes.Index(c.header, []byte("\r\n\r\n")); end >= 0 {
					c.bodyBytes = len(c.header) - end - 4
					c.header = nil
				}
			} else {
				c.bodyBytes += n
			}
		}
		written += n
		p = p[n:]
		if err != nil {
			return written, err
		}
		select {
		case <-time.After(50 * time.Millisecond):
		case <-c.done:
			return written, net.ErrClosed
		}
	}
	return written, nil
}

func TestRemoteSyncRealServerResponseIdle(t *testing.T) {
	for _, stall := range []bool{false, true} {
		name := "slow"
		if stall {
			name = "stalled"
		}
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			dbPath := filepath.Join(dir, "archive.db")
			database := dbtest.OpenTestDBAt(t, dbPath)
			srv := server.New(config.Config{Host: "127.0.0.1", DataDir: dir, DBPath: dbPath, AuthToken: "test-token"}, database, nil)
			listener, err := net.Listen("tcp", "127.0.0.1:0")
			require.NoError(t, err)
			done := make(chan struct{})
			stopped := make(chan error, 1)
			go func() { stopped <- srv.Serve(pacedListener{Listener: listener, stall: stall, done: done}) }()
			t.Cleanup(func() {
				close(done)
				ctx, cancel := context.WithTimeout(context.WithoutCancel(t.Context()), 5*time.Second)
				defer cancel()
				assert.NoError(t, srv.Shutdown(ctx))
				select {
				case err := <-stopped:
					assert.ErrorIs(t, err, http.ErrServerClosed)
				case <-ctx.Done():
					t.Error("server did not stop")
				}
			})
			const idle = 400 * time.Millisecond
			source := remotesync.HTTPSource{URL: "http://" + listener.Addr().String(), Token: "test-token", Client: remotesync.NewTestHTTPIdleClient(idle)} //nolint:kennlint // deadlinetest: response progress or silence controls the deadline
			started := time.Now()
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			stream, err := source.Archive(ctx, remotesync.ArchiveRequest{})
			if stall {
				require.NoError(t, err)
				defer stream.Body.Close()
				_, err = io.ReadAll(stream.Body)
				require.Error(t, err)
				require.NoError(t, ctx.Err())
				assert.GreaterOrEqual(t, time.Since(started), idle)
				assert.True(t, remotesync.IsHostUnavailable(err), "%v", err)
				return
			}
			require.NoError(t, err)
			defer stream.Body.Close()
			require.Equal(t, remotesync.ArchiveEncoding("zstd"), stream.Encoding)
			decoder, err := zstd.NewReader(stream.Body)
			require.NoError(t, err)
			defer decoder.Close()
			_, err = tar.NewReader(decoder).Next()
			require.ErrorIs(t, err, io.EOF)
			assert.Greater(t, time.Since(started), 2*idle)
		})
	}
}
