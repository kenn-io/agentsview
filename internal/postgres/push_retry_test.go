package postgres

import (
	"context"
	"database/sql/driver"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net"
	"syscall"
	"testing"
	"time"

	"github.com/cenkalti/backoff/v7"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestIsTransientPGConnectionError(t *testing.T) {
	t.Parallel()
	activeCtx := t.Context()
	canceledCtx, cancel := context.WithCancel(t.Context())
	cancel()
	expiredCtx, expireCancel := context.WithDeadline(t.Context(), time.Now().Add(-time.Second))
	t.Cleanup(expireCancel)

	var decoded []string
	jsonEOFErr := json.Unmarshal([]byte(""), &decoded)
	require.ErrorIs(t, jsonEOFErr, io.ErrUnexpectedEOF)

	tests := []struct {
		name string
		ctx  context.Context
		err  error
		want bool
	}{
		{
			name: "nil error",
			ctx:  activeCtx,
			err:  nil,
			want: false,
		},
		{
			name: "SQLSTATE 57P01 admin shutdown",
			ctx:  activeCtx,
			err:  fmt.Errorf("begin pg tx: %w", &pgconn.PgError{Code: "57P01", Message: "terminating connection due to administrator command"}),
			want: true,
		},
		{
			name: "SQLSTATE 57P02 crash shutdown",
			ctx:  activeCtx,
			err:  &pgconn.PgError{Code: "57P02"},
			want: true,
		},
		{
			name: "SQLSTATE 57P03 cannot connect now",
			ctx:  activeCtx,
			err:  &pgconn.PgError{Code: "57P03"},
			want: true,
		},
		{
			name: "SQLSTATE 53300 too many connections",
			ctx:  activeCtx,
			err:  &pgconn.PgError{Code: "53300"},
			want: true,
		},
		{
			name: "SQLSTATE 57014 statement timeout is permanent",
			ctx:  activeCtx,
			err:  &pgconn.PgError{Code: "57014"},
			want: false,
		},
		{
			name: "SQLSTATE 08006 connection failure",
			ctx:  activeCtx,
			err:  &pgconn.PgError{Code: "08006"},
			want: true,
		},
		{
			name: "SQLSTATE 08003 connection does not exist",
			ctx:  activeCtx,
			err:  &pgconn.PgError{Code: "08003"},
			want: true,
		},
		{
			name: "pgconn connect error",
			ctx:  activeCtx,
			err:  &pgconn.ConnectError{},
			want: true,
		},
		{
			name: "pgconn ErrConnClosed",
			ctx:  activeCtx,
			err:  fmt.Errorf("exec: %w", pgconn.ErrConnClosed),
			want: true,
		},
		{
			name: "dial deadline exceeded while caller ctx is active",
			ctx:  activeCtx,
			err:  &net.OpError{Op: "dial", Net: "tcp", Err: context.DeadlineExceeded},
			want: true,
		},
		{
			name: "dial deadline exceeded when caller ctx expired",
			ctx:  expiredCtx,
			err:  &net.OpError{Op: "dial", Net: "tcp", Err: context.DeadlineExceeded},
			want: false,
		},
		{
			name: "driver ErrBadConn",
			ctx:  activeCtx,
			err:  fmt.Errorf("exec: %w", driver.ErrBadConn),
			want: true,
		},
		{
			name: "EOF",
			ctx:  activeCtx,
			err:  fmt.Errorf("read: %w", io.EOF),
			want: true,
		},
		{
			name: "unexpected EOF",
			ctx:  activeCtx,
			err:  io.ErrUnexpectedEOF,
			want: true,
		},
		{
			name: "ECONNRESET",
			ctx:  activeCtx,
			err:  fmt.Errorf("read: %w", syscall.ECONNRESET),
			want: true,
		},
		{
			name: "ECONNREFUSED",
			ctx:  activeCtx,
			err:  syscall.ECONNREFUSED,
			want: true,
		},
		{
			name: "EPIPE",
			ctx:  activeCtx,
			err:  syscall.EPIPE,
			want: true,
		},
		{
			name: "net OpError",
			ctx:  activeCtx,
			err:  &net.OpError{Op: "read", Net: "tcp", Err: errors.New("connection reset by peer")},
			want: true,
		},
		{
			name: "SQLSTATE 23505 unique violation is permanent",
			ctx:  activeCtx,
			err:  &pgconn.PgError{Code: "23505"},
			want: false,
		},
		{
			name: "SQLSTATE P0001 raise exception is permanent",
			ctx:  activeCtx,
			err:  &pgconn.PgError{Code: "P0001"},
			want: false,
		},
		{
			name: "SQLSTATE 42501 insufficient privilege is permanent",
			ctx:  activeCtx,
			err:  &pgconn.PgError{Code: "42501"},
			want: false,
		},
		{
			name: "context canceled error is not retried",
			ctx:  activeCtx,
			err:  context.Canceled,
			want: false,
		},
		{
			name: "json unexpected EOF is not a transient PG error",
			ctx:  activeCtx,
			err:  fmt.Errorf("decoding plan usage groups: %w", jsonEOFErr),
			want: false,
		},
		{
			name: "local archive read wrapping EOF is not a transient PG error",
			ctx:  activeCtx,
			err:  fmt.Errorf("%w: %w", errLocalPushRead, io.ErrUnexpectedEOF),
			want: false,
		},
		{
			name: "57P01 with canceled context is not retried",
			ctx:  canceledCtx,
			err:  &pgconn.PgError{Code: "57P01"},
			want: false,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			assert.Equal(t, tc.want, isTransientPGConnectionError(tc.ctx, tc.err))
		})
	}
}

func TestRetryPushBatch(t *testing.T) {
	t.Parallel()
	zeroBackoff := func() backoff.BackOff { return &backoff.ZeroBackOff{} }

	t.Run("recovers after transient failures", func(t *testing.T) {
		t.Parallel()
		s := &Sync{pushBatchRetryMaxTries: 4, pushBatchRetryBackoff: zeroBackoff}
		attempts := 0
		res, err := s.retryPushBatch(t.Context(), func() (batchResult, error) {
			attempts++
			if attempts < 3 {
				return batchResult{}, wrapTransientPGConn(t.Context(), &pgconn.PgError{Code: "57P01"})
			}
			return batchResult{ok: true, sessions: 5}, nil
		})
		require.NoError(t, err)
		assert.Equal(t, 3, attempts)
		assert.Equal(t, batchResult{ok: true, sessions: 5}, res)
	})

	t.Run("stops immediately on permanent error", func(t *testing.T) {
		t.Parallel()
		s := &Sync{pushBatchRetryMaxTries: 4, pushBatchRetryBackoff: zeroBackoff}
		attempts := 0
		permanent := errors.New("bad row")
		_, err := s.retryPushBatch(t.Context(), func() (batchResult, error) {
			attempts++
			return batchResult{}, permanent
		})
		require.ErrorIs(t, err, permanent)
		assert.Equal(t, 1, attempts)
	})

	t.Run("exhausts budget and preserves underlying pg error", func(t *testing.T) {
		t.Parallel()
		s := &Sync{pushBatchRetryMaxTries: 3, pushBatchRetryBackoff: zeroBackoff}
		attempts := 0
		_, err := s.retryPushBatch(t.Context(), func() (batchResult, error) {
			attempts++
			return batchResult{}, wrapTransientPGConn(t.Context(), &pgconn.PgError{Code: "57P01"})
		})
		require.Error(t, err)
		assert.Equal(t, 3, attempts)
		pgErr, ok := errors.AsType[*pgconn.PgError](err)
		require.True(t, ok)
		assert.Equal(t, "57P01", pgErr.Code)
	})

	t.Run("stops immediately on context cancellation", func(t *testing.T) {
		t.Parallel()
		ctx, cancel := context.WithCancel(t.Context())
		s := &Sync{pushBatchRetryMaxTries: 5, pushBatchRetryBackoff: zeroBackoff}
		attempts := 0
		_, err := s.retryPushBatch(ctx, func() (batchResult, error) {
			attempts++
			cancel()
			return batchResult{}, wrapTransientPGConn(t.Context(), &pgconn.PgError{Code: "57P01"})
		})
		require.Error(t, err)
		assert.Equal(t, 1, attempts)
	})
}

func TestIncrementalPushRunMatches(t *testing.T) {
	t.Parallel()
	base := incrementalPushRun{
		TargetFingerprint:  "target-a",
		ArchiveID:          "archive-1",
		DatabaseGeneration: "gen-1",
		MarkerID:           "marker-1",
		LastPush:           "2026-10-01T00:00:00.000Z",
		Sessions:           map[string]string{"s1": "h1"},
	}

	assert.True(t, base.matches(base))

	mutations := []struct {
		name   string
		mutate func(r *incrementalPushRun)
	}{
		{"target fingerprint", func(r *incrementalPushRun) { r.TargetFingerprint = "target-b" }},
		{"archive id", func(r *incrementalPushRun) { r.ArchiveID = "archive-2" }},
		{"database generation", func(r *incrementalPushRun) { r.DatabaseGeneration = "gen-2" }},
		{"marker id", func(r *incrementalPushRun) { r.MarkerID = "marker-2" }},
		{"last push", func(r *incrementalPushRun) { r.LastPush = "2026-10-02T00:00:00.000Z" }},
	}
	for _, tc := range mutations {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			other := base
			tc.mutate(&other)
			assert.False(t, base.matches(other))
		})
	}
}
