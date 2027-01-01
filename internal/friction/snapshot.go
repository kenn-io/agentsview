package friction

import (
	"cmp"
	"encoding/json/v2"
	"fmt"
	"maps"
	"slices"
	"time"
)

// PatternSubject pairs a pattern fingerprint with a subject ID that counted
// toward its recurrence row, along with how many occurrences were credited.
type PatternSubject struct {
	Fingerprint string `json:"fingerprint"`
	SubjectID   string `json:"subject_id"`
	Occurrences int    `json:"occurrences,omitempty"`
}

// StoredSnapshot freezes the renderer input of one daily digest at build time.
type StoredSnapshot struct {
	DigestSnapshot
	Counted         []PatternSubject
	ScannedSessions []string
	Timezone        string
	RulesVersion    string
}

// snapshotWire is the canonical frozen input of a digest (spec §5.4). Digests
// built by earlier versions also hold spend and archive_spend members, which
// decoding ignores.
type snapshotWire struct {
	Counted         []PatternSubject    `json:"counted,omitempty"`
	ScannedSessions []string            `json:"scanned_sessions,omitempty"`
	Date            string              `json:"date"`
	Timezone        string              `json:"timezone"`
	RulesVersion    string              `json:"rules_version"`
	Signals         []signalWire        `json:"signals"`
	P0Alerts        map[string][]string `json:"p0_alerts"`
	SessionsScanned int                 `json:"sessions_scanned"`
	SessionsSkipped []string            `json:"sessions_skipped,omitempty"`
}

type signalWire struct {
	Kind        string `json:"kind"`
	SubjectID   string `json:"subject_id"`
	SubjectKind string `json:"subject_kind"`
	Seat        string `json:"seat"`
	Agent       string `json:"agent"`
	Machine     string `json:"machine"`
	Persona     string `json:"persona"`
	Channel     string `json:"channel"`
	Detector    string `json:"detector"`
	Text        string `json:"text"`
	ToolName    string `json:"tool_name"`
	Label       string `json:"label"`
	Evidence    string `json:"evidence"`
	Ordinal     *int   `json:"ordinal"`
	CallIndex   *int   `json:"call_index"`
	OccurredAt  string `json:"occurred_at"`
	Seq         int    `json:"seq"`
}

// EncodeStoredSnapshot encodes s deterministically for storage in friction_digests.
func EncodeStoredSnapshot(s StoredSnapshot) ([]byte, error) {
	w := snapshotWire{
		Date: s.Date, Timezone: s.Timezone, RulesVersion: s.RulesVersion,
		Signals: make([]signalWire, 0, len(s.Signals)), P0Alerts: s.P0Alerts, SessionsScanned: s.SessionsScanned,
		SessionsSkipped: s.SessionsSkipped, Counted: s.Counted, ScannedSessions: s.ScannedSessions,
	}
	for _, sig := range s.Signals {
		sw := signalWire{
			Kind: string(sig.Kind), SubjectID: sig.SubjectID, SubjectKind: sig.SubjectKind,
			Seat:  sig.Dims.Seat,
			Agent: sig.Dims.Agent, Machine: sig.Dims.Machine, Persona: sig.Dims.Persona,
			Channel: sig.Dims.Channel, Detector: sig.Detector, Text: sig.Text,
			ToolName: sig.ToolName, Label: sig.Label, Evidence: sig.Evidence,
			Ordinal: sig.Ordinal, CallIndex: sig.CallIndex, Seq: sig.Seq,
		}
		if !sig.OccurredAt.IsZero() {
			sw.OccurredAt = sig.OccurredAt.UTC().Format(time.RFC3339Nano)
		}
		w.Signals = append(w.Signals, sw)
	}
	b, err := json.Marshal(w, json.Deterministic(true))
	if err != nil {
		return nil, fmt.Errorf("encoding friction snapshot: %w", err)
	}
	return b, nil
}

// DecodeStoredSnapshot decodes a stored friction_digests.snapshot_json payload.
func DecodeStoredSnapshot(b []byte) (StoredSnapshot, error) {
	var w snapshotWire
	if err := json.Unmarshal(b, &w); err != nil {
		return StoredSnapshot{}, fmt.Errorf("decoding friction snapshot: %w", err)
	}
	s := StoredSnapshot{
		Counted:         w.Counted,
		ScannedSessions: w.ScannedSessions,
		Date:            w.Date, P0Alerts: w.P0Alerts, SessionsScanned: w.SessionsScanned, SessionsSkipped: w.SessionsSkipped,
		Timezone: w.Timezone, RulesVersion: w.RulesVersion,
	}
	for _, sw := range w.Signals {
		sig := Signal{
			Kind: Kind(sw.Kind), SubjectID: sw.SubjectID, SubjectKind: sw.SubjectKind,
			Dims:     Dims{Seat: sw.Seat, Agent: sw.Agent, Machine: sw.Machine, Persona: sw.Persona, Channel: sw.Channel},
			Detector: sw.Detector, Text: sw.Text, ToolName: sw.ToolName, Label: sw.Label,
			Evidence: sw.Evidence, Ordinal: sw.Ordinal, CallIndex: sw.CallIndex, Seq: sw.Seq,
		}
		if sw.OccurredAt != "" {
			ts, err := time.Parse(time.RFC3339Nano, sw.OccurredAt)
			if err != nil {
				return StoredSnapshot{}, fmt.Errorf("snapshot occurred_at: %w", err)
			}
			sig.OccurredAt = ts.UTC()
		}
		s.Signals = append(s.Signals, sig)
	}
	return s, nil
}

// PatternPurgeDelta counts occurrences and distinct sessions removed from one
// pattern fingerprint when deleted sessions are purged from a digest snapshot.
type PatternPurgeDelta struct {
	Occurrences int
	Sessions    int
}

// PurgeSessionsFromSnapshot removes every reference to the deleted session IDs
// from s while keeping diagnostic subjects untouched. removedMemberCount is the
// number of deleted session rows removed from friction_digest_sessions for this
// digest date. It returns the updated snapshot, whether anything changed, the
// per-fingerprint counts removed, and the latest surviving non-diagnostic
// signal per fingerprint remaining in this snapshot.
func PurgeSessionsFromSnapshot(
	s StoredSnapshot, deleted map[string]bool, removedMemberCount int,
) (StoredSnapshot, bool, map[string]PatternPurgeDelta, map[string]Signal) {
	if len(deleted) == 0 {
		return s, false, nil, nil
	}
	changed := false
	deltas := map[string]PatternPurgeDelta{}
	removedSubjectsByFP := map[string]map[string]bool{}
	remaining := map[string]Signal{}

	keptSignals := make([]Signal, 0, len(s.Signals))
	for _, sig := range s.Signals {
		if cmp.Or(sig.SubjectKind, SubjectSession) == SubjectSession && deleted[sig.SubjectID] {
			changed = true
			fp := sig.Fingerprint()
			d := deltas[fp]
			d.Occurrences++
			deltas[fp] = d
			if removedSubjectsByFP[fp] == nil {
				removedSubjectsByFP[fp] = map[string]bool{}
			}
			removedSubjectsByFP[fp][sig.SubjectID] = true
			continue
		}
		keptSignals = append(keptSignals, sig)
		if cmp.Or(sig.SubjectKind, SubjectSession) == SubjectSession {
			fp := sig.Fingerprint()
			if prev, ok := remaining[fp]; !ok || !sig.OccurredAt.Before(prev.OccurredAt) {
				remaining[fp] = sig
			}
		}
	}
	s.Signals = keptSignals

	hasCounted := len(s.Counted) > 0
	if hasCounted {
		removedCountedByFP := map[string]map[string]bool{}
		keptCounted := make([]PatternSubject, 0, len(s.Counted))
		for _, ps := range s.Counted {
			if deleted[ps.SubjectID] {
				changed = true
				if removedCountedByFP[ps.Fingerprint] == nil {
					removedCountedByFP[ps.Fingerprint] = map[string]bool{}
				}
				removedCountedByFP[ps.Fingerprint][ps.SubjectID] = true
				continue
			}
			keptCounted = append(keptCounted, ps)
		}
		s.Counted = keptCounted
		for fp, subjects := range removedCountedByFP {
			d := deltas[fp]
			d.Sessions = len(subjects)
			deltas[fp] = d
		}
	} else {
		for fp, subjects := range removedSubjectsByFP {
			d := deltas[fp]
			d.Sessions = len(subjects)
			deltas[fp] = d
		}
	}

	if len(s.SessionsSkipped) > 0 {
		keptSkipped := make([]string, 0, len(s.SessionsSkipped))
		for _, id := range s.SessionsSkipped {
			if deleted[id] {
				changed = true
				continue
			}
			keptSkipped = append(keptSkipped, id)
		}
		if len(keptSkipped) == 0 {
			s.SessionsSkipped = nil
		} else {
			s.SessionsSkipped = keptSkipped
		}
	}

	if len(s.P0Alerts) > 0 {
		updatedAlerts := make(map[string][]string, len(s.P0Alerts))
		for tool, subjects := range s.P0Alerts {
			kept := make([]string, 0, len(subjects))
			for _, id := range subjects {
				if deleted[id] {
					changed = true
					continue
				}
				kept = append(kept, id)
			}
			if len(kept) >= P0DistinctSessionThreshold {
				updatedAlerts[tool] = kept
			} else if len(kept) != len(subjects) {
				changed = true
			}
		}
		s.P0Alerts = updatedAlerts
	}

	if len(s.ScannedSessions) > 0 {
		keptScanned := make([]string, 0, len(s.ScannedSessions))
		for _, id := range s.ScannedSessions {
			if deleted[id] {
				changed = true
				continue
			}
			keptScanned = append(keptScanned, id)
		}
		if len(keptScanned) != len(s.ScannedSessions) {
			if len(keptScanned) == 0 {
				s.ScannedSessions = nil
			} else {
				s.ScannedSessions = keptScanned
			}
			nextScanned := max(distinctSnapshotSessions(s), len(keptScanned))
			if nextScanned != s.SessionsScanned {
				s.SessionsScanned = nextScanned
				changed = true
			}
		}
	} else if removedMemberCount > 0 {
		minScanned := distinctSnapshotSessions(s)
		nextScanned := max(minScanned, s.SessionsScanned-removedMemberCount)
		if nextScanned != s.SessionsScanned {
			s.SessionsScanned = nextScanned
			changed = true
		}
	}

	return s, changed, deltas, remaining
}

func distinctSnapshotSessions(s StoredSnapshot) int {
	seen := map[string]bool{}
	for _, sig := range s.Signals {
		if cmp.Or(sig.SubjectKind, SubjectSession) == SubjectSession && sig.SubjectID != "" {
			seen[sig.SubjectID] = true
		}
	}
	for _, subjects := range s.P0Alerts {
		for _, id := range subjects {
			if id != "" {
				seen[id] = true
			}
		}
	}
	return len(seen)
}

// RecomputedPattern holds the pattern recurrence fields derived strictly from
// frozen digest snapshots.
type RecomputedPattern struct {
	FirstSeenDate   string
	LastSeenDate    string
	OccurrenceCount int
	SessionCount    int
	LastSubjectID   string
	LastOrdinal     *int
}

// RecomputePatternsFromSnapshots derives recurrence metadata for the requested
// fingerprints strictly from frozen digest snapshots (keyed by digest date).
// When fingerprints is non-nil, only listed fingerprints are computed. When
// allowedSessions is non-nil, only non-diagnostic sessions present in
// allowedSessions are included.
//
// Occurrence totals use saved per-session credits (PatternSubject.Occurrences)
// when present so rebuilding a digest after adding matching signals to an
// already-counted session cannot inflate totals, falling back to signal counts
// for older snapshots without saved occurrence credits. Live sessions present
// only in Counted (for example, restored from Trash before the day is rebuilt)
// are retained in session and occurrence totals while preferring actual
// Signals for the latest example subject and ordinal.
func RecomputePatternsFromSnapshots(
	snapshots map[string]StoredSnapshot,
	fingerprints map[string]bool,
	allowedSessions map[string]bool,
) map[string]RecomputedPattern {
	type pairKey struct {
		fp  string
		sid string
	}
	type accum struct {
		firstDate     string
		lastDate      string
		occCount      int
		sessions      map[string]bool
		bestDate      string
		bestSig       Signal
		hasSignalBest bool
		hasAnyBest    bool
	}
	accums := make(map[string]*accum)
	getAccum := func(fp, date string) *accum {
		a := accums[fp]
		if a == nil {
			a = &accum{
				firstDate: date,
				lastDate:  date,
				sessions:  map[string]bool{},
			}
			accums[fp] = a
		}
		if date < a.firstDate {
			a.firstDate = date
		}
		if date > a.lastDate {
			a.lastDate = date
		}
		return a
	}

	for _, date := range slices.Sorted(maps.Keys(snapshots)) {
		snap := snapshots[date]

		// Index saved per-session credits for this digest.
		credited := make(map[pairKey]int, len(snap.Counted))
		countedPresent := make(map[pairKey]bool, len(snap.Counted))
		for _, ps := range snap.Counted {
			if ps.SubjectID == "" {
				continue
			}
			if fingerprints != nil && !fingerprints[ps.Fingerprint] {
				continue
			}
			if allowedSessions != nil && !allowedSessions[ps.SubjectID] {
				continue
			}
			k := pairKey{fp: ps.Fingerprint, sid: ps.SubjectID}
			countedPresent[k] = true
			if ps.Occurrences > credited[k] {
				credited[k] = ps.Occurrences
			}
		}

		// Count signals per (fp, sid) and select the latest example signal.
		sigCounts := map[pairKey]int{}
		for _, sig := range snap.Signals {
			if cmp.Or(sig.SubjectKind, SubjectSession) != SubjectSession {
				continue
			}
			fp := sig.Fingerprint()
			if fingerprints != nil && !fingerprints[fp] {
				continue
			}
			if allowedSessions != nil && !allowedSessions[sig.SubjectID] {
				continue
			}
			k := pairKey{fp: fp, sid: sig.SubjectID}
			sigCounts[k]++
			a := getAccum(fp, date)
			if !a.hasSignalBest || date > a.bestDate || (date == a.bestDate && !sig.OccurredAt.Before(a.bestSig.OccurredAt)) {
				a.bestDate = date
				a.bestSig = sig
				a.hasSignalBest = true
				a.hasAnyBest = true
			}
		}

		// Credit each allowed (fp, sid) in this digest once, preferring saved
		// occurrence credits when present.
		seenInDate := map[pairKey]bool{}
		for k, count := range sigCounts {
			seenInDate[k] = true
			a := getAccum(k.fp, date)
			if a.sessions[k.sid] {
				continue
			}
			a.sessions[k.sid] = true
			if c := credited[k]; c > 0 {
				a.occCount += c
			} else {
				a.occCount += count
			}
		}
		for k := range countedPresent {
			if seenInDate[k] {
				continue
			}
			a := getAccum(k.fp, date)
			if a.sessions[k.sid] {
				continue
			}
			a.sessions[k.sid] = true
			a.occCount += max(1, credited[k])
			if !a.hasAnyBest {
				a.bestDate = date
				a.bestSig = Signal{SubjectID: k.sid}
				a.hasAnyBest = true
			}
		}
	}
	out := make(map[string]RecomputedPattern, len(accums))
	for fp, a := range accums {
		var ord *int
		if a.bestSig.Ordinal != nil {
			v := *a.bestSig.Ordinal
			ord = &v
		}
		out[fp] = RecomputedPattern{
			FirstSeenDate:   a.firstDate,
			LastSeenDate:    a.lastDate,
			OccurrenceCount: a.occCount,
			SessionCount:    len(a.sessions),
			LastSubjectID:   a.bestSig.SubjectID,
			LastOrdinal:     ord,
		}
	}
	return out
}
