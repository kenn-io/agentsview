package main

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json/v2"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"sync"
	"time"

	"go.kenn.io/agentsview/internal/buildinfo"
	"go.kenn.io/agentsview/internal/storage"
	"go.kenn.io/kit/atomicfile"
	"go.kenn.io/kit/textcut"
)

// replicaWatchErrorLimit bounds the push error kept in the health record.
const replicaWatchErrorLimit = 500

// replicaWatchProgressWriteInterval throttles health-file rewrites while a
// long push streams progress updates.
const replicaWatchProgressWriteInterval = 2 * time.Second

// replicaWatchRecord is what a replica watcher last did, persisted so
// `<backend> status --max-stale` can tell a stalled watcher from a working
// one. It records the outcome of each push the watcher ran instead of
// predicting what a push would send, so any cause of failure counts.
type replicaWatchRecord struct {
	// Target is the configured target name; empty for an unnamed default.
	Target string `json:"target"`
	// Destination fingerprints the target's URL and schema, so a record
	// written for an earlier destination of the same target is not reused.
	Destination string `json:"destination"`
	// WatcherStartedAt is when the watcher that wrote the record started.
	WatcherStartedAt time.Time `json:"watcher_started_at"`
	// WatcherVersion is the agentsview build version of the watcher process.
	WatcherVersion string `json:"watcher_version,omitempty"`
	// IntervalSeconds is the watcher's push floor: it pushes at least this
	// often even when nothing changed.
	IntervalSeconds int64 `json:"interval_seconds"`
	// PushStartedAt is set while a push runs and cleared when it finishes.
	PushStartedAt time.Time `json:"push_started_at,omitzero"`
	// LastProgressAt records when the active push last reported progress.
	// Cleared when the push finishes.
	LastProgressAt time.Time `json:"last_progress_at,omitzero"`
	PushPhase      string    `json:"push_phase,omitempty"`
	SessionsDone   int       `json:"sessions_done,omitempty"`
	SessionsTotal  int       `json:"sessions_total,omitempty"`
	LastSuccessAt  time.Time `json:"last_success_at,omitzero"`
	// FailingSince is the first failure after the last success. It is zero
	// while pushes succeed.
	FailingSince  time.Time `json:"failing_since,omitzero"`
	LastFailureAt time.Time `json:"last_failure_at,omitzero"`
	LastError     string    `json:"last_error,omitempty"`
}

// replicaWatchHealth writes the health record for the watcher that holds the
// backend's watch lock. A nil *replicaWatchHealth records nothing.
type replicaWatchHealth struct {
	path      string
	now       func() time.Time
	mu        sync.Mutex
	rec       replicaWatchRecord
	lastWrite time.Time
}

func replicaWatchHealthPath(dataDir, backend string) string {
	return filepath.Join(dataDir, backend+"-watch-health.json")
}

// replicaWatchDestination fingerprints where a target pushes. It hashes the
// URL so credentials in it are not written to the record.
func replicaWatchDestination(target storage.ReplicaTarget) string {
	sum := sha256.Sum256([]byte(target.URL + "\x00" + target.Schema))
	return hex.EncodeToString(sum[:8])
}

// matches reports whether rec was written for target.
func (rec replicaWatchRecord) matches(target storage.ConfiguredReplica) bool {
	return rec.Target == target.Name &&
		rec.Destination == replicaWatchDestination(target.Target)
}

// newReplicaWatchHealth records that a watcher with the given push floor
// started. It keeps the last success and failure streak of an earlier watcher
// for the same target and destination, so a restart does not hide a stall. A
// push still marked as running belonged to a watcher that exited mid-push; it
// becomes a failure so a crash loop builds a failure streak instead of
// looking like a fresh push after every restart.
func newReplicaWatchHealth(
	dataDir, backend string, target storage.ConfiguredReplica,
	interval time.Duration, now func() time.Time,
) *replicaWatchHealth {
	h := &replicaWatchHealth{
		path: replicaWatchHealthPath(dataDir, backend),
		now:  now,
		rec: replicaWatchRecord{
			Target:      target.Name,
			Destination: replicaWatchDestination(target.Target),
		},
	}
	prev, err := loadReplicaWatchRecord(h.path)
	switch {
	case err == nil && prev.matches(target):
		h.rec = prev
		if started := prev.PushStartedAt; !started.IsZero() {
			h.rec.PushStartedAt = time.Time{}
			h.rec.LastProgressAt = time.Time{}
			h.rec.PushPhase = ""
			h.rec.SessionsDone = 0
			h.rec.SessionsTotal = 0
			if h.rec.FailingSince.IsZero() {
				h.rec.FailingSince = started
			}
			h.rec.LastFailureAt = started
			h.rec.LastError = "the watcher exited during a push"
		}
	case err != nil && !errors.Is(err, os.ErrNotExist):
		log.Printf("warning: reading %s: %v", h.path, err)
	}
	h.rec.WatcherStartedAt = now().UTC()
	h.rec.WatcherVersion = buildinfo.Version
	h.rec.IntervalSeconds = int64(interval / time.Second)
	h.writeLocked()
	return h
}

func (h *replicaWatchHealth) start() {
	if h == nil {
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	h.rec.PushStartedAt = h.now().UTC()
	h.rec.LastProgressAt = time.Time{}
	h.rec.PushPhase = ""
	h.rec.SessionsDone = 0
	h.rec.SessionsTotal = 0
	h.lastWrite = time.Time{}
	h.writeLocked()
}

func (h *replicaWatchHealth) progress(p storage.PushProgress) {
	if h == nil {
		return
	}
	switch p.Phase {
	case storage.PushPhaseWaiting, storage.PushPhaseRebuilt, storage.PushPhaseWaitingForSync:
		return
	}
	done, total := p.SessionsDone, p.SessionsTotal
	phase := p.Phase
	if phase == "vectors" {
		done, total = p.VectorSessionsDone, p.VectorSessionsTotal
	}
	if phase == "" && done == 0 && total == 0 {
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.rec.PushStartedAt.IsZero() {
		return
	}
	now := h.now().UTC()
	phaseChanged := h.rec.LastProgressAt.IsZero() || h.rec.PushPhase != phase
	h.rec.LastProgressAt = now
	h.rec.PushPhase = phase
	h.rec.SessionsDone = done
	h.rec.SessionsTotal = total
	if phaseChanged || now.Sub(h.lastWrite) >= replicaWatchProgressWriteInterval {
		h.lastWrite = now
		h.writeLocked()
	}
}

func (h *replicaWatchHealth) finish(err error) {
	if h == nil {
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	now := h.now().UTC()
	h.rec.PushStartedAt = time.Time{}
	h.rec.LastProgressAt = time.Time{}
	h.rec.PushPhase = ""
	h.rec.SessionsDone = 0
	h.rec.SessionsTotal = 0
	h.lastWrite = time.Time{}
	if err == nil {
		h.rec.LastSuccessAt = now
		h.rec.FailingSince = time.Time{}
		h.rec.LastError = ""
	} else {
		if h.rec.FailingSince.IsZero() {
			h.rec.FailingSince = now
		}
		h.rec.LastFailureAt = now
		h.rec.LastError = textcut.PrefixBytes(err.Error(), replicaWatchErrorLimit)
	}
	h.writeLocked()
}

// writeLocked replaces the record through a rename so a reader never sees a
// partial file. A failed write is logged; the watcher keeps pushing.
func (h *replicaWatchHealth) writeLocked() {
	data, err := json.Marshal(h.rec)
	if err == nil {
		err = atomicfile.WriteFile(h.path, data)
	}
	if err != nil {
		log.Printf("warning: writing %s: %v", h.path, err)
	}
}

func loadReplicaWatchRecord(path string) (replicaWatchRecord, error) {
	var rec replicaWatchRecord
	data, err := os.ReadFile(path)
	if err != nil {
		return rec, err
	}
	if err := json.Unmarshal(data, &rec); err != nil {
		return rec, fmt.Errorf("parsing %s: %w", path, err)
	}
	return rec, nil
}

// replicaWatchStall explains why the watcher has stalled, or returns "" when
// it is working. It reads only what the watcher recorded. A watcher stalls
// when a push has run for longer than limit, when pushes have failed for
// longer than limit, or when no push has finished for longer than limit past
// the watcher's push floor. The floor pushes even when nothing changed, so a
// running watcher finishes a push at least once per interval; a stopped
// watcher, or one whose pushes wait on a local sync that never finishes,
// does not.
func replicaWatchStall(rec replicaWatchRecord, now time.Time, limit time.Duration) string {
	if !rec.PushStartedAt.IsZero() {
		if !rec.LastProgressAt.IsZero() {
			if now.Sub(rec.LastProgressAt) > limit {
				return fmt.Sprintf(
					"the push that started %s has not made progress since %s; it is stuck or the watcher stopped mid-push",
					agoText(rec.PushStartedAt, now), agoText(rec.LastProgressAt, now),
				)
			}
			// Actively making progress; do not alarm on a prior failure streak.
			return ""
		}
		if now.Sub(rec.PushStartedAt) > limit {
			return fmt.Sprintf(
				"the push that started %s has not finished; it is stuck or the watcher stopped mid-push",
				agoText(rec.PushStartedAt, now),
			)
		}
	}
	if !rec.FailingSince.IsZero() && now.Sub(rec.FailingSince) > limit {
		return fmt.Sprintf(
			"pushes have failed since %s: %s",
			agoText(rec.FailingSince, now), rec.LastError,
		)
	}
	if !rec.PushStartedAt.IsZero() {
		return ""
	}
	interval := time.Duration(rec.IntervalSeconds) * time.Second
	last := rec.WatcherStartedAt
	for _, t := range []time.Time{rec.LastSuccessAt, rec.LastFailureAt} {
		if t.After(last) {
			last = t
		}
	}
	if now.Sub(last) <= interval+limit {
		return ""
	}
	return fmt.Sprintf(
		"no push has finished since %s, though the watcher pushes at least every %s; it has stopped or is waiting for a local sync, so check that it is running",
		agoText(last, now), interval,
	)
}

// replicaWatchRows describes the health record for `<backend> status`.
func replicaWatchRows(rec replicaWatchRecord, now time.Time) []storage.StatusRow {
	success := "never"
	if !rec.LastSuccessAt.IsZero() {
		success = agoText(rec.LastSuccessAt, now)
	}
	rows := []storage.StatusRow{{Label: "Watcher last success:", Value: success}}
	if !rec.PushStartedAt.IsZero() {
		running := "since " + agoText(rec.PushStartedAt, now)
		if summary := replicaWatchProgressSummary(rec); summary != "" {
			running += " (" + summary + ")"
		}
		rows = append(rows, storage.StatusRow{
			Label: "Watcher push running:", Value: running,
		})
	}
	if !rec.FailingSince.IsZero() {
		if !rec.PushStartedAt.IsZero() && !rec.LastProgressAt.IsZero() {
			if rec.LastError != "" {
				rows = append(rows, storage.StatusRow{
					Label: "Watcher previous error:", Value: rec.LastError,
				})
			}
		} else {
			rows = append(rows,
				storage.StatusRow{Label: "Watcher failing since:", Value: agoText(rec.FailingSince, now)},
				storage.StatusRow{Label: "Watcher last error:", Value: rec.LastError},
			)
		}
	}
	return rows
}

func replicaWatchProgressSummary(rec replicaWatchRecord) string {
	if rec.LastProgressAt.IsZero() {
		return ""
	}
	label := "pushing"
	switch rec.PushPhase {
	case "preparing":
		label = "preparing"
	case "backfilling":
		label = "backfilling"
	case "vectors":
		label = "pushing vectors"
	}
	if rec.SessionsTotal > 0 {
		return fmt.Sprintf("%s %d/%d sessions", label, rec.SessionsDone, rec.SessionsTotal)
	}
	return label
}

// agoText renders t with its age, for example
// "2026-10-26T16:16:55Z (5h12m ago)".
func agoText(t, now time.Time) string {
	age := max(now.Sub(t), 0).Round(time.Second)
	return fmt.Sprintf("%s (%s ago)", t.UTC().Format(time.RFC3339), age)
}
