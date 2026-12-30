package runtimestate

import (
	"context"
	"errors"
	"log"
	"os"
	"time"
)

// RuntimeRecordCheckInterval is how often a daemon confirms that its runtime
// record still exists. A missing record means a daemon nobody can reach, so
// finding it within minutes is enough; checking more often buys nothing.
const RuntimeRecordCheckInterval = 5 * time.Minute

// WatchRuntimeRecord calls stop once the daemon's runtime record at path is
// gone. The record is how every client finds and stops the daemon, so a
// daemon without one can never be stopped. That happens when a test or a user
// deletes the data directory under a running daemon. The daemon itself only
// removes its record while shutting down, and other processes only remove
// records of dead or replaced processes, so a live daemon whose record is
// missing has no owner left.
func WatchRuntimeRecord(
	ctx context.Context, path string, interval time.Duration, stop func(),
) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
		if _, err := os.Stat(path); errors.Is(err, os.ErrNotExist) {
			log.Printf("runtime record %s was removed; shutting down daemon", path)
			stop()
			return
		}
	}
}
