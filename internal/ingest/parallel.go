package ingest

import (
	"runtime"
	"sync"
	"sync/atomic"
)

// parallelMinBytes is the total input below which forEachLarge stays on the
// calling goroutine. Most sessions are small, and goroutine startup would cost
// more than the scans it splits.
const parallelMinBytes = 1 << 20

// forEachLarge calls fn for each index in [0, n). When the inputs total at
// least parallelMinBytes, it spreads the calls over up to GOMAXPROCS
// goroutines; the session writer runs these content scans one session at a
// time, so a session with a few multi-megabyte tool results otherwise keeps
// one core busy while the others wait. fn must be safe to call concurrently
// for different indexes.
func forEachLarge(n int, size func(int) int, fn func(int)) {
	total := 0
	for i := range n {
		total += size(i)
	}
	workers := min(runtime.GOMAXPROCS(0), n)
	if total < parallelMinBytes || workers < 2 {
		for i := range n {
			fn(i)
		}
		return
	}
	var next atomic.Int64
	var wg sync.WaitGroup
	for range workers {
		wg.Go(func() {
			for i := int(next.Add(1) - 1); i < n; i = int(next.Add(1) - 1) {
				fn(i)
			}
		})
	}
	wg.Wait()
}
