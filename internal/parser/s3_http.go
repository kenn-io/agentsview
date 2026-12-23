package parser

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	awshttp "github.com/aws/aws-sdk-go-v2/aws/transport/http"
)

// s3IdleTimeout bounds silence, not transfer time: a large object may stream
// for as long as bytes keep arriving. A sync pass holds the sync lock while it
// reads objects, so an endpoint that stops answering would otherwise block
// every later pass.
const s3IdleTimeout = time.Minute

// s3IdleError reports a request that received nothing for the idle timeout.
// It is a timeout, so the SDK retries it like any other network timeout.
type s3IdleError struct{ idle time.Duration }

func (e *s3IdleError) Error() string {
	return fmt.Sprintf("S3 endpoint sent no data for %s", e.idle)
}
func (e *s3IdleError) Timeout() bool   { return true }
func (e *s3IdleError) Temporary() bool { return true }

// s3IdleClient cancels a request while it waits longer than idle for the
// response headers or for the next bytes of the body.
type s3IdleClient struct {
	base aws.HTTPClient
	idle time.Duration
}

func newS3HTTPClient() aws.HTTPClient {
	return s3IdleClient{base: awshttp.NewBuildableClient(), idle: s3IdleTimeout}
}

func (c s3IdleClient) Do(req *http.Request) (*http.Response, error) {
	ctx, cancel := context.WithCancelCause(req.Context())
	timer := time.AfterFunc(c.idle, func() { cancel(&s3IdleError{idle: c.idle}) })
	resp, err := c.base.Do(req.WithContext(ctx))
	timer.Stop()
	if err != nil {
		err = s3IdleCause(ctx, err)
		cancel(nil)
		return resp, err
	}
	resp.Body = &s3IdleBody{ReadCloser: resp.Body, ctx: ctx, cancel: cancel, timer: timer, idle: c.idle}
	return resp, nil
}

// s3IdleBody runs the timer only during a Read, so time the caller spends
// between reads does not count as silence.
type s3IdleBody struct {
	io.ReadCloser
	ctx    context.Context //nolint:containedctx // The request context ends with the body.
	cancel context.CancelCauseFunc
	timer  *time.Timer
	idle   time.Duration
}

func (b *s3IdleBody) Read(p []byte) (int, error) {
	b.timer.Reset(b.idle)
	n, err := b.ReadCloser.Read(p)
	b.timer.Stop()
	if err != nil && err != io.EOF { //nolint:errorlint // A Reader returns io.EOF itself.
		err = s3IdleCause(b.ctx, err)
	}
	return n, err
}

func (b *s3IdleBody) Close() error {
	b.timer.Stop()
	err := b.ReadCloser.Close()
	b.cancel(nil)
	return err
}

func s3IdleCause(ctx context.Context, err error) error {
	if idle, ok := context.Cause(ctx).(*s3IdleError); ok { //nolint:errorlint // The cause is set as this type.
		return idle
	}
	return err
}
