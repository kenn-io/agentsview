package testutil

import (
	"runtime"
	"strings"
)

// GoroutineBlockedOnMutexIn reports whether some goroutine is waiting to take
// a lock inside a function whose name contains fn. It recognises a sync.Mutex
// wait and the sync engine's first-in, first-out lock, whose blocked callers
// wait on a channel inside (*engineSyncLock).Lock. Go has no API for that,
// and testing/synctest does not treat a mutex wait as blocked, so this reads
// the text of every goroutine's stack. Tests use it to act only once another
// goroutine is parked on a lock.
func GoroutineBlockedOnMutexIn(fn string) bool {
	for g := range strings.SplitSeq(allStacks(), "\n\n") {
		header, _, _ := strings.Cut(g, "\n")
		if !strings.Contains(g, fn) {
			continue
		}
		if strings.Contains(header, "[sync.Mutex.Lock") {
			return true
		}
		if strings.Contains(header, "[chan receive") &&
			strings.Contains(g, "(*engineSyncLock).Lock") {
			return true
		}
	}
	return false
}

// allStacks returns every goroutine's stack. runtime.Stack cuts its text to the
// buffer without a warning, so the buffer grows until the text leaves room.
func allStacks() string {
	for size := 1 << 20; ; size *= 2 {
		buf := make([]byte, size)
		if n := runtime.Stack(buf, true); n < size {
			return string(buf[:n])
		}
	}
}
