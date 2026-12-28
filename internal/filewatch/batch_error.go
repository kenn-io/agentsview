package filewatch

import "errors"

// BatchError is a callback failure together with the work to retry. DeferOnly
// marks a batch that finished except for sources that are not ready yet.
type BatchError struct {
	Cause     error
	Retry     WatchBatch
	DeferOnly bool
}

func (e *BatchError) Error() string { return e.Cause.Error() }

func (e *BatchError) Unwrap() error { return e.Cause }

func (e *BatchError) ReconciliationRetryDeferOnly() bool { return e.DeferOnly }

func (e *BatchError) WatchRetryBatch() WatchBatch {
	retry := e.Retry
	retry.Paths = append([]string(nil), retry.Paths...)
	retry.ReconcileRoots = append([]string(nil), retry.ReconcileRoots...)
	return retry
}

// ErrorWithReasons adds diagnostic reasons to the retry that err carries.
func ErrorWithReasons(err error, reasons WatchSyncReasons) error {
	if err == nil || reasons == 0 {
		return err
	}
	retryErr, ok := errors.AsType[WatchRetryError](err)
	if !ok {
		return err
	}
	retry := retryErr.WatchRetryBatch()
	if retry.Reasons&reasons == reasons {
		return err
	}
	retry.Reasons |= reasons
	return &BatchError{
		Cause: err, Retry: retry, DeferOnly: IsDeferOnly(err),
	}
}

// IsDeferOnly reports whether every failure in err only defers sources.
func IsDeferOnly(err error) bool {
	if err == nil {
		return false
	}
	pending := []error{err}
	matched := false
	for len(pending) > 0 {
		next := pending[len(pending)-1]
		pending = pending[:len(pending)-1]
		if next == nil {
			continue
		}
		if _, isApply := next.(interface{ WatchRetryBatch() WatchBatch }); isApply {
			deferOnly, ok := next.(interface{ ReconciliationRetryDeferOnly() bool })
			if !ok || !deferOnly.ReconciliationRetryDeferOnly() {
				return false
			}
			matched = true
			continue
		}
		if joined, ok := next.(interface{ Unwrap() []error }); ok {
			children := joined.Unwrap()
			if len(children) == 0 {
				return false
			}
			pending = append(pending, children...)
			continue
		}
		if _, hasPaths := next.(interface{ ReconciliationRetryPaths() []string }); hasPaths {
			deferOnly, ok := next.(interface{ ReconciliationRetryDeferOnly() bool })
			if !ok || !deferOnly.ReconciliationRetryDeferOnly() {
				return false
			}
			matched = true
			continue
		}
		if wrapped, ok := next.(interface{ Unwrap() error }); ok {
			cause := wrapped.Unwrap()
			if cause == nil {
				return false
			}
			pending = append(pending, cause)
			continue
		}
		return false
	}
	return matched
}
