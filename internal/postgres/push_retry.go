package postgres

import (
	"context"
	"database/sql/driver"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"strings"
	"syscall"
	"time"

	"github.com/cenkalti/backoff/v7"
	"github.com/jackc/pgx/v5/pgconn"
)

const (
	defaultPushBatchRetryMaxTries = 6
	defaultPushBatchRetryInitial  = 250 * time.Millisecond
	defaultPushBatchRetryMax      = 5 * time.Second
)

var errPushTransientPGConn = errors.New("transient pg connection error")

// isTransientPGConnectionError reports whether err indicates a dropped or
// restarting PostgreSQL connection (such as SQLSTATE 57P01 admin shutdown,
// 57P02/57P03, Class 08 connection exceptions, EOF, or TCP reset) while the
// caller's context is still active.
func isTransientPGConnectionError(ctx context.Context, err error) bool {
	if err == nil || ctx.Err() != nil {
		return false
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return false
	}
	if pgErr, ok := errors.AsType[*pgconn.PgError](err); ok {
		return pgErr.Code == "57P01" ||
			pgErr.Code == "57P02" ||
			pgErr.Code == "57P03" ||
			strings.HasPrefix(pgErr.Code, "08")
	}
	if _, ok := errors.AsType[*pgconn.ConnectError](err); ok {
		return true
	}
	if errors.Is(err, driver.ErrBadConn) ||
		errors.Is(err, io.EOF) ||
		errors.Is(err, io.ErrUnexpectedEOF) ||
		errors.Is(err, syscall.ECONNRESET) ||
		errors.Is(err, syscall.ECONNREFUSED) ||
		errors.Is(err, syscall.EPIPE) ||
		errors.Is(err, syscall.ECONNABORTED) {
		return true
	}
	if _, ok := errors.AsType[*net.OpError](err); ok {
		return true
	}
	return false
}

func wrapTransientPGConn(ctx context.Context, err error) error {
	if isTransientPGConnectionError(ctx, err) {
		return fmt.Errorf("%w: %w", errPushTransientPGConn, err)
	}
	return err
}

func (s *Sync) retryPushBatch(
	ctx context.Context, op func() (batchResult, error),
) (batchResult, error) {
	maxTries := uint(defaultPushBatchRetryMaxTries)
	if s.pushBatchRetryMaxTries > 0 {
		maxTries = uint(s.pushBatchRetryMaxTries)
	}
	var bo backoff.BackOff
	if s.pushBatchRetryBackoff != nil {
		bo = s.pushBatchRetryBackoff()
	} else {
		exp := backoff.NewExponentialBackOff()
		exp.InitialInterval = defaultPushBatchRetryInitial
		exp.MaxInterval = defaultPushBatchRetryMax
		bo = exp
	}
	res, err := backoff.Retry(ctx, func() (batchResult, error) {
		res, err := op()
		if err == nil {
			return res, nil
		}
		if errors.Is(err, errPushTransientPGConn) && ctx.Err() == nil {
			log.Printf("pgsync: transient pg connection error, retrying batch: %v", err)
			return res, err
		}
		return res, backoff.Permanent(err)
	}, backoff.WithBackOff(bo), backoff.WithMaxTries(maxTries), backoff.WithMaxElapsedTime(0))
	if err != nil {
		if re := backoff.AsRetryError(err); re != nil && re.LastErr != nil {
			return res, re.LastErr
		}
		return res, err
	}
	return res, nil
}
