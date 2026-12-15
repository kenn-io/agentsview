package sync

import "context"

type sessionWriteStopKey struct{}

// withSessionWriteStop marks ctx as a session batch write that its caller can
// stop. Live archives write a batch on a context detached from the sync pass,
// so a transaction already started commits whole. Once stop closes, the
// writer starts no further session or chunk, and the sync returns promptly;
// the unwritten sources stay unproven and sync again on the next pass.
func withSessionWriteStop(ctx context.Context, stop <-chan struct{}) context.Context {
	return context.WithValue(ctx, sessionWriteStopKey{}, stop)
}

// sessionWritesStopped reports whether a session batch write on ctx must not
// start another transaction.
func sessionWritesStopped(ctx context.Context) bool {
	if ctx.Err() != nil {
		return true
	}
	stop, _ := ctx.Value(sessionWriteStopKey{}).(<-chan struct{})
	select {
	case <-stop:
		return true
	default:
		return false
	}
}
