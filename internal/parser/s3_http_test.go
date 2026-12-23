package parser

import (
	"context"
	"io"
	"net/http"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type s3HTTPClientFunc func(*http.Request) (*http.Response, error)

func (f s3HTTPClientFunc) Do(req *http.Request) (*http.Response, error) { return f(req) }

// s3TimedBody returns one byte after each delay, then waits for the request to
// be cancelled, as a real response body does.
type s3TimedBody struct {
	ctx    context.Context //nolint:containedctx // Stands in for a response body bound to its request.
	delays []time.Duration
}

func (b *s3TimedBody) Read(p []byte) (int, error) {
	if len(b.delays) == 0 {
		return 0, io.EOF
	}
	delay := b.delays[0]
	b.delays = b.delays[1:]
	select {
	case <-time.After(delay):
		p[0] = 'x'
		return 1, nil
	case <-b.ctx.Done():
		return 0, b.ctx.Err()
	}
}

func (*s3TimedBody) Close() error { return nil }

func TestS3IdleClientBoundsSilenceNotTransferTime(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name        string
		headerDelay time.Duration
		bodyDelays  []time.Duration
		readPause   time.Duration
		wantBytes   int
		wantIdle    bool
	}{
		{name: "steady transfer longer than the limit", bodyDelays: []time.Duration{50 * time.Second, 50 * time.Second, 50 * time.Second}, wantBytes: 3},
		{name: "slow reader", bodyDelays: []time.Duration{time.Second, time.Second}, readPause: time.Hour, wantBytes: 2},
		{name: "no response headers", headerDelay: time.Hour, wantIdle: true},
		{name: "body goes silent", bodyDelays: []time.Duration{time.Second, time.Hour}, wantBytes: 1, wantIdle: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				client := s3IdleClient{idle: time.Minute, base: s3HTTPClientFunc(func(req *http.Request) (*http.Response, error) {
					select {
					case <-time.After(tt.headerDelay):
					case <-req.Context().Done():
						return nil, req.Context().Err()
					}
					return &http.Response{Body: &s3TimedBody{ctx: req.Context(), delays: tt.bodyDelays}}, nil
				})}
				req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "http://s3.example.com/bucket/key", nil)
				require.NoError(t, err)

				var got int
				resp, err := client.Do(req)
				if err == nil {
					defer resp.Body.Close()
					buf := make([]byte, 1)
					for err == nil {
						var n int
						n, err = resp.Body.Read(buf)
						got += n
						time.Sleep(tt.readPause)
					}
				}

				assert.Equal(t, tt.wantBytes, got)
				if tt.wantIdle {
					assert.ErrorContains(t, err, "S3 endpoint sent no data for 1m0s")
				} else {
					assert.ErrorIs(t, err, io.EOF)
				}
			})
		})
	}
}

func TestS3IdleClientReportsCallerCancellation(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(t.Context())
	client := s3IdleClient{idle: time.Minute, base: s3HTTPClientFunc(func(req *http.Request) (*http.Response, error) {
		cancel()
		<-req.Context().Done()
		return nil, req.Context().Err()
	})}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://s3.example.com/bucket/key", nil)
	require.NoError(t, err)
	resp, err := client.Do(req)
	if resp != nil {
		defer resp.Body.Close()
	}
	assert.ErrorIs(t, err, context.Canceled)
}
