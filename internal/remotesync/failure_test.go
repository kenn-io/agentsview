package remotesync

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"syscall"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type fakeTimeoutError struct{}

func (fakeTimeoutError) Error() string   { return "i/o timeout" }
func (fakeTimeoutError) Timeout() bool   { return true }
func (fakeTimeoutError) Temporary() bool { return true }

func TestFailureSummary(t *testing.T) {
	dialRefused := fmt.Errorf(
		"Get %q: %w",
		"http://devbox1.tailnet.ts.net:8080/api/v1/remote-sync/targets",
		&net.OpError{
			Op:  "dial",
			Net: "tcp",
			Err: &os.SyscallError{
				Syscall: "connect",
				Err:     syscall.ECONNREFUSED,
			},
		},
	)

	tests := []struct {
		name string
		err  error
		want string
	}{
		{
			name: "incomplete processing",
			err:  incompleteImportError{},
			want: "remote import processing incomplete; some sessions were not imported",
		},
		{
			name: "incomplete processing and cleanup failure",
			err:  &PreparedCleanupError{cause: os.ErrPermission, primary: incompleteImportError{}},
			want: "remote import processing incomplete; some sessions were not imported; remote sync cleanup failed",
		},
		{
			name: "malformed targets",
			err:  &invalidTargetsError{err: io.ErrUnexpectedEOF},
			want: "remote sync failed: invalid targets response from the remote daemon",
		},
		{
			name: "network permission is not a local archive failure",
			err:  &net.OpError{Op: "dial", Net: "tcp", Err: syscall.EPERM},
			want: "remote sync failed",
		},
		{
			name: "cleanup preserves protocol failure",
			err:  &PreparedCleanupError{cause: errors.Join(&StatusError{Code: http.StatusUpgradeRequired}, os.ErrPermission), primary: &StatusError{Code: http.StatusUpgradeRequired}},
			want: "HTTP remote sync failed: collector and remote daemon use incompatible remote-sync protocol versions; upgrade agentsview on both hosts; remote sync cleanup failed",
		},
		{
			name: "nil error",
			err:  nil,
			want: "remote sync failed",
		},
		{
			name: "cleanup failure",
			err:  &PreparedCleanupError{cause: os.ErrPermission},
			want: "remote sync cleanup failed",
		},
		{
			name: "pending cleanup takes precedence over retained status",
			err: &PendingCleanupError{Err: &StatusError{
				Code: 403, Detail: "private retained response",
			}},
			want: "remote sync blocked: cleanup from an earlier sync " +
				"still owns resources",
		},
		{
			name: "unauthorized status",
			err: fmt.Errorf("fetch targets: %w", &StatusError{
				Code:   401,
				Status: "401 Unauthorized",
				Detail: "invalid bearer token abc123",
			}),
			want: "HTTP remote sync failed: remote daemon rejected " +
				"the sync token (401 Unauthorized); the token for " +
				"this host in [[remote_hosts]] must match the remote " +
				"daemon's auth_token",
		},
		{
			name: "forbidden status",
			err: &StatusError{
				Code: 403, Status: "403 Forbidden",
			},
			want: "HTTP remote sync failed: remote daemon rejected " +
				"the sync token (403 Forbidden); the token for " +
				"this host in [[remote_hosts]] must match the remote " +
				"daemon's auth_token",
		},
		{
			name: "not found status",
			err: &StatusError{
				Code: 404, Status: "404 Not Found",
			},
			want: "HTTP remote sync failed: remote daemon has no " +
				"remote-sync endpoints (404 Not Found); upgrade " +
				"agentsview on the remote host",
		},
		{
			name: "server error status",
			err: &StatusError{
				Code:   500,
				Status: "500 Internal Server Error",
			},
			want: "HTTP remote sync failed: remote daemon returned " +
				"500 Internal Server Error",
		},
		{
			name: "protocol upgrade required",
			err:  &StatusError{Code: http.StatusUpgradeRequired},
			want: "HTTP remote sync failed: collector and remote daemon use " +
				"incompatible remote-sync protocol versions; upgrade " +
				"agentsview on both hosts",
		},
		{
			name: "remote-controlled reason phrase is ignored",
			err: &StatusError{
				Code:   401,
				Status: "401 go-away token=abc123 leaked",
			},
			want: "HTTP remote sync failed: remote daemon rejected " +
				"the sync token (401 Unauthorized); the token for " +
				"this host in [[remote_hosts]] must match the remote " +
				"daemon's auth_token",
		},
		{
			name: "unknown status code renders numerically",
			err: &StatusError{
				Code:   599,
				Status: "599 Vendor Specific Nonsense",
			},
			want: "HTTP remote sync failed: remote daemon returned 599",
		},
		{
			name: "incompatible protocol",
			err:  &IncompatibleProtocolError{Got: "missing", Want: "1"},
			want: "HTTP remote sync failed: collector and remote daemon use " +
				"incompatible remote-sync protocol versions; upgrade " +
				"agentsview on both hosts",
		},
		{
			name: "connection refused",
			err:  dialRefused,
			want: "HTTP remote sync failed: connection refused; " +
				"check that the remote daemon is running and bound " +
				"to a reachable address (serve --host 0.0.0.0 or " +
				"host in its config.toml), and that the url port " +
				"matches",
		},
		{
			name: "dns failure",
			err: fmt.Errorf("Get \"http://nope:8080\": %w",
				&net.DNSError{
					Err: "no such host", Name: "nope",
				}),
			want: "HTTP remote sync failed: cannot resolve the " +
				"remote host name; check the url in this " +
				"[[remote_hosts]] entry",
		},
		{
			name: "network timeout",
			err: fmt.Errorf("Get \"http://devbox:8080\": %w",
				fakeTimeoutError{}),
			want: "HTTP remote sync failed: connection timed out; " +
				"check that the remote host is reachable and the " +
				"url is correct",
		},
		{
			name: "context deadline",
			err:  fmt.Errorf("fetch: %w", context.DeadlineExceeded),
			want: "HTTP remote sync failed: connection timed out; " +
				"check that the remote host is reachable and the " +
				"url is correct",
		},
		{
			name: "permission denied",
			err:  os.ErrPermission,
			want: "remote sync failed: permission denied writing the local archive",
		},
		{
			name: "disk full",
			err:  syscall.ENOSPC,
			want: "remote sync failed: disk is full",
		},
		{
			name: "unknown error stays generic",
			err: errors.New(
				"Get \"http://stored.example\": bearer secret-token rejected",
			),
			want: "remote sync failed",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := FailureSummary(tt.err)
			assert.Equal(t, tt.want, got)
			assert.NotContains(t, got, "tailnet.ts.net",
				"summaries must not leak the remote URL")
			assert.NotContains(t, got, "abc123",
				"summaries must not leak response bodies")
			assert.NotContains(t, got, "secret-token",
				"summaries must not leak raw error text")
		})
	}
}

func TestIsHostUnavailable(t *testing.T) {
	wrappedNetworkError := func(op string, err error) error {
		return fmt.Errorf("fetch manifest: %w", &net.OpError{
			Op:  op,
			Net: "tcp",
			Err: &os.SyscallError{Syscall: op, Err: err},
		})
	}

	tests := []struct {
		name string
		err  error
		want bool
	}{
		{name: "timeout", err: fakeTimeoutError{}, want: true},
		{name: "connection refused", err: syscall.ECONNREFUSED, want: true},
		{
			name: "wrapped connection reset",
			err:  wrappedNetworkError("read", syscall.ECONNRESET),
			want: true,
		},
		{
			name: "wrapped connection aborted",
			err:  wrappedNetworkError("read", syscall.ECONNABORTED),
			want: true,
		},
		{
			name: "wrapped broken pipe",
			err:  wrappedNetworkError("write", syscall.EPIPE),
			want: true,
		},
		{name: "host unreachable", err: syscall.EHOSTUNREACH, want: true},
		{name: "network unreachable", err: syscall.ENETUNREACH, want: true},
		{name: "deadline exceeded", err: context.DeadlineExceeded, want: true},
		{name: "request canceled", err: context.Canceled, want: false},
		{
			name: "host name unavailable",
			err:  &net.DNSError{Err: "no such host", Name: "offline.invalid", IsNotFound: true},
			want: true,
		},
		{
			name: "wrapped DNS failure",
			err: &url.Error{Op: "Get", URL: "http://offline.invalid", Err: &net.OpError{
				Op: "dial", Net: "tcp", Err: &net.DNSError{
					Err: "server misbehaving", Name: "offline.invalid", IsTemporary: true,
				},
			}},
			want: true,
		},
		{
			name: "protocol decode EOF",
			err:  fmt.Errorf("decode remote manifest: %w", io.EOF),
			want: false,
		},
		{
			name: "protocol decode unexpected EOF",
			err:  fmt.Errorf("decode remote manifest: %w", io.ErrUnexpectedEOF),
			want: false,
		},
		{
			name: "HTTP response headers truncated",
			err: &url.Error{
				Op: "Get", URL: "http://127.0.0.1", Err: io.ErrUnexpectedEOF,
			},
			want: true,
		},
		{name: "timeout with retained cleanup", err: &cleanupRetryTestError{
			cause: syscall.ETIMEDOUT,
		}, want: false},
		{name: "bad token", err: &StatusError{Code: 401}, want: false},
		{name: "DNS failure with retained cleanup", err: &cleanupRetryTestError{
			cause: &net.DNSError{Err: "no such host"},
		}, want: false},
		{name: "import failure", err: errors.New("persist mirror"), want: false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, IsHostUnavailable(tt.err))
		})
	}
}

// A remote whose daemon is not listening refuses the connection. Each
// platform reports that with its own socket error; Windows uses a WSA code.
func TestIsHostUnavailableWhenRemoteRefusesConnection(t *testing.T) {
	listener, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	require.NoError(t, err)
	addr := listener.Addr().String()
	require.NoError(t, listener.Close())

	_, err = (HTTPSource{URL: "http://" + addr}).Targets(t.Context())
	require.Error(t, err)
	assert.True(t, IsHostUnavailable(err))
	assert.Contains(t, FailureSummary(err), "connection refused")
}

func TestIsHostUnavailableWhenHTTPServerClosesBeforeHeaders(t *testing.T) {
	serverResult := make(chan error, 1)
	server := httptest.NewServer(http.HandlerFunc(func(
		writer http.ResponseWriter, _ *http.Request,
	) {
		hijacker, ok := writer.(http.Hijacker)
		if !ok {
			serverResult <- errors.New("response writer cannot hijack")
			return
		}
		conn, _, err := hijacker.Hijack()
		if err != nil {
			serverResult <- err
			return
		}
		serverResult <- conn.Close()
	}))
	t.Cleanup(server.Close)

	_, err := (HTTPSource{URL: server.URL, Client: server.Client()}).Targets(
		t.Context(),
	)
	require.NoError(t, <-serverResult)
	require.Error(t, err)
	assert.True(t, IsHostUnavailable(err))
}

func TestIsHostUnavailableWhenHTTPArchiveBodyIsTruncated(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(
		writer http.ResponseWriter, _ *http.Request,
	) {
		SetProtocolHeader(writer.Header())
		writer.Header().Set("Content-Length", "20")
		_, _ = writer.Write([]byte("short"))
	}))
	t.Cleanup(server.Close)

	root, err := (RemoteSync{
		Source: HTTPSource{URL: server.URL, Client: server.Client()},
	}).downloadAndExtract(t.Context(), TargetSet{})
	assert.Empty(t, root)
	require.ErrorIs(t, err, io.ErrUnexpectedEOF)
	assert.True(t, IsHostUnavailable(err))
}

func TestIsHostUnavailableWhenHTTPJSONBodyIsTruncated(t *testing.T) {
	tests := []struct {
		name  string
		fetch func(context.Context, HTTPSource) error
	}{
		{
			name: "targets",
			fetch: func(ctx context.Context, source HTTPSource) error {
				_, err := source.Targets(ctx)
				return err
			},
		},
		{
			name: "manifest",
			fetch: func(ctx context.Context, source HTTPSource) error {
				_, err := source.Manifest(ctx, TargetSet{}, func(ManifestEntry) error { return nil })
				return err
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(
				writer http.ResponseWriter, _ *http.Request,
			) {
				SetProtocolHeader(writer.Header())
				writer.Header().Set("Content-Length", "20")
				_, _ = writer.Write([]byte(`{"dirs":`))
			}))
			t.Cleanup(server.Close)

			err := tt.fetch(
				t.Context(), HTTPSource{URL: server.URL, Client: server.Client()},
			)
			require.ErrorIs(t, err, io.ErrUnexpectedEOF)
			assert.True(t, IsHostUnavailable(err))
		})
	}
}

func TestIsHostUnavailableKeepsCompleteMalformedJSONActionable(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(
		writer http.ResponseWriter, _ *http.Request,
	) {
		SetProtocolHeader(writer.Header())
		_, _ = writer.Write([]byte(`{"dirs":`))
	}))
	t.Cleanup(server.Close)

	_, err := (HTTPSource{URL: server.URL, Client: server.Client()}).Targets(
		t.Context(),
	)
	require.ErrorIs(t, err, io.ErrUnexpectedEOF)
	assert.False(t, IsHostUnavailable(err))
}

func TestIsHostUnavailableWhenHTTPManifestGzipHeaderIsTruncated(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(
		writer http.ResponseWriter, _ *http.Request,
	) {
		SetProtocolHeader(writer.Header())
		writer.Header().Set("Content-Encoding", "gzip")
		writer.Header().Set("Content-Length", "20")
		_, _ = writer.Write([]byte{0x1f, 0x8b})
	}))
	t.Cleanup(server.Close)

	_, err := (HTTPSource{URL: server.URL, Client: server.Client()}).Manifest(
		t.Context(), TargetSet{}, func(ManifestEntry) error { return nil },
	)
	require.ErrorIs(t, err, io.ErrUnexpectedEOF)
	assert.True(t, IsHostUnavailable(err))
}

type fakeTransportError struct {
	unavailable bool
	summary     string
	refused     bool
}

func (e *fakeTransportError) Error() string         { return "fake transport failure" }
func (e *fakeTransportError) HostUnavailable() bool { return e.unavailable }
func (e *fakeTransportError) FailureSummary() string {
	return e.summary
}
func (e *fakeTransportError) RemoteRefused() bool { return e.refused }

func TestTransportErrorHooks(t *testing.T) {
	tests := []struct {
		name            string
		err             error
		wantUnavailable bool
		wantSummary     string
		wantRefusal     bool
	}{
		{
			name:            "unavailable transport",
			err:             &fakeTransportError{unavailable: true, summary: "transport down"},
			wantUnavailable: true,
			wantSummary:     "transport down",
		},
		{
			name:        "reachable transport that failed",
			err:         &fakeTransportError{summary: "transport failed"},
			wantSummary: "transport failed",
		},
		{
			name:        "refusing transport",
			err:         &fakeTransportError{summary: "transport refused", refused: true},
			wantSummary: "transport refused",
			wantRefusal: true,
		},
		{
			name: "wrapped transport error",
			err: fmt.Errorf("fetch: %w", &fakeTransportError{
				unavailable: true, summary: "wrapped summary", refused: true,
			}),
			wantUnavailable: true,
			wantSummary:     "wrapped summary",
			wantRefusal:     true,
		},
		{
			name: "transport error inside a host error",
			err: &HostError{Host: "devbox", Operation: "manifest", Err: &fakeTransportError{
				summary: "host summary", refused: true,
			}},
			wantSummary: "host summary",
			wantRefusal: true,
		},
		{
			name:        "http 501 is a refusal",
			err:         &StatusError{Code: 501},
			wantSummary: "HTTP remote sync failed: remote daemon returned 501 Not Implemented",
			wantRefusal: true,
		},
		{
			name:        "http 500",
			err:         &StatusError{Code: 500},
			wantSummary: "HTTP remote sync failed: remote daemon returned 500 Internal Server Error",
		},
		{
			name:        "plain error is not a refusal",
			err:         errors.New("boom"),
			wantSummary: "remote sync failed",
		},
		{
			name: "pending cleanup outranks transport hooks",
			err: &PendingCleanupError{Err: &fakeTransportError{
				unavailable: true, summary: "transport down",
			}},
			wantSummary: "remote sync blocked: cleanup from an earlier sync " +
				"still owns resources",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.wantUnavailable, IsHostUnavailable(tt.err))
			assert.Equal(t, tt.wantSummary, FailureSummary(tt.err))
			assert.Equal(t, tt.wantRefusal, isRemoteRefusal(tt.err))
		})
	}
}
