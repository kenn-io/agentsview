package postgres

import (
	"context"
	"database/sql/driver"
	"encoding/json/jsontext"
	"encoding/json/v2"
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
	defaultPushBatchRetryMaxElapsed = 90 * time.Second
	defaultPushBatchRetryInitial    = 250 * time.Millisecond
	defaultPushBatchRetryMax        = 5 * time.Second
)

var (
	errPushTransientPGConn = errors.New("transient pg connection error")
	errLocalPushRead       = errors.New("local archive read")
)

// isTransientPGConnectionError reports whether err indicates a dropped or
// restarting PostgreSQL connection (such as SQLSTATE 57P01 admin shutdown,
// 57P02/57P03, 53300 too many connections, Class 08 connection exceptions,
// pgconn closed/timeout errors, EOF on a PG read, or TCP reset) while the
// caller's context is still active. Local SQLite read errors and JSON decode
// errors are never transient PG connection errors.
func isTransientPGConnectionError(ctx context.Context, err error) bool {
	if err == nil || ctx.Err() != nil {
		return false
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, errLocalPushRead) {
		return false
	}
	if _, ok := errors.AsType[*jsontext.SyntacticError](err); ok {
		return false
	}
	if _, ok := errors.AsType[*json.SemanticError](err); ok {
		return false
	}
	if pgErr, ok := errors.AsType[*pgconn.PgError](err); ok {
		return pgErr.Code == "57P01" ||
			pgErr.Code == "57P02" ||
			pgErr.Code == "57P03" ||
			pgErr.Code == "53300" ||
			strings.HasPrefix(pgErr.Code, "08")
	}
	if _, ok := errors.AsType[*pgconn.ConnectError](err); ok {
		return true
	}
	if errors.Is(err, pgconn.ErrConnClosed) || pgconn.Timeout(err) {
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
	if err == nil || errors.Is(err, errPushTransientPGConn) {
		return err
	}
	if isTransientPGConnectionError(ctx, err) {
		return fmt.Errorf("%w: %w", errPushTransientPGConn, err)
	}
	return err
}

func (s *Sync) retryPushBatch(
	ctx context.Context, op func() (batchResult, error),
) (batchResult, error) {
	var bo backoff.BackOff
	if s.pushBatchRetryBackoff != nil {
		bo = s.pushBatchRetryBackoff()
	} else {
		exp := backoff.NewExponentialBackOff()
		exp.InitialInterval = defaultPushBatchRetryInitial
		exp.MaxInterval = defaultPushBatchRetryMax
		bo = exp
	}
	opts := []backoff.RetryOption{backoff.WithBackOff(bo)}
	if s.pushBatchRetryMaxTries > 0 {
		opts = append(opts, backoff.WithMaxTries(uint(s.pushBatchRetryMaxTries)))
	}
	switch {
	case s.pushBatchRetryMaxElapsed > 0:
		opts = append(opts, backoff.WithMaxElapsedTime(s.pushBatchRetryMaxElapsed))
	case s.pushBatchRetryMaxTries > 0:
		opts = append(opts, backoff.WithMaxElapsedTime(0))
	default:
		opts = append(opts, backoff.WithMaxElapsedTime(defaultPushBatchRetryMaxElapsed))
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
	}, opts...)
	if err != nil {
		if re := backoff.AsRetryError(err); re != nil && re.LastErr != nil {
			return res, re.LastErr
		}
		return res, err
	}
	return res, nil
}
