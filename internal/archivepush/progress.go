package archivepush

import (
	"log"
	"time"

	"go.kenn.io/agentsview/internal/storage"
)

// progressLogInterval bounds how often a progress logger writes to the log. A
// package var so tests can shrink it.
var progressLogInterval = 15 * time.Second

// NewProgressLogger returns an onProgress callback that logs replica push
// progress at most once per progressLogInterval, phase-aware so the vector
// phase is distinguishable from the session phase. name is the backend's CLI
// verb, e.g. "pg".
func NewProgressLogger(name string) func(storage.PushProgress) {
	var last time.Time
	return func(p storage.PushProgress) {
		if time.Since(last) < progressLogInterval {
			return
		}
		last = time.Now()
		switch p.Phase {
		case "preparing":
			if p.SessionsTotal == 0 {
				log.Printf("%s push: preparing (sync state, metadata, fingerprints)", name)
				return
			}
			log.Printf("%s push: preparing %d/%d session(s)",
				name, p.SessionsDone, p.SessionsTotal)
		case "vectors":
			log.Printf("%s push: vectors %d/%d session(s) scanned, %d chunks",
				name, p.VectorSessionsDone, p.VectorSessionsTotal, p.VectorChunksPushed)
		default:
			log.Printf("%s push: %d/%d session(s), %d messages",
				name, p.SessionsDone, p.SessionsTotal, p.MessagesDone)
		}
	}
}
