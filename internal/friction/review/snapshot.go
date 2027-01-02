package review

import (
	"encoding/json/v2"
	"fmt"
	"time"

	"go.kenn.io/agentsview/internal/friction"
)

type patternSubject struct {
	Fingerprint string `json:"fingerprint"`
	SubjectID   string `json:"subject_id"`
}

// Snapshot freezes the renderer input at build time.
type Snapshot struct {
	friction.DigestSnapshot
	counted                []patternSubject
	Timezone, RulesVersion string
}

// snapshot_json is the canonical frozen input of a digest (spec §5.4). Digests
// built by earlier versions also hold spend and archive_spend members, which
// decoding ignores.
type snapshotWire struct {
	Counted         []patternSubject    `json:"counted,omitempty"`
	Date            string              `json:"date"`
	Timezone        string              `json:"timezone"`
	RulesVersion    string              `json:"rules_version"`
	Signals         []signalWire        `json:"signals"`
	P0Alerts        map[string][]string `json:"p0_alerts"`
	SessionsScanned int                 `json:"sessions_scanned"`
	SessionsSkipped []string            `json:"sessions_skipped,omitempty"`
}

type signalWire struct {
	Kind         string `json:"kind"`
	SubjectID    string `json:"subject_id"`
	SubjectKind  string `json:"subject_kind"`
	Seat         string `json:"seat"`
	Agent        string `json:"agent"`
	Machine      string `json:"machine"`
	Persona      string `json:"persona"`
	Channel      string `json:"channel"`
	Detector     string `json:"detector"`
	Text         string `json:"text"`
	ToolName     string `json:"tool_name"`
	Label        string `json:"label"`
	Evidence     string `json:"evidence"`
	Fingerprint  string `json:"fingerprint,omitempty"`
	Truncated    bool   `json:"truncated,omitempty"`
	Ordinal      *int   `json:"ordinal"`
	CallIndex    *int   `json:"call_index"`
	OccurredAt   string `json:"occurred_at"`
	Seq          int    `json:"seq"`
	RulesVersion string `json:"rules_version,omitempty"`
}

func EncodeSnapshot(s Snapshot) ([]byte, error) {
	w := snapshotWire{
		Date: s.Date, Timezone: s.Timezone, RulesVersion: s.RulesVersion,
		Signals: make([]signalWire, 0, len(s.Signals)), P0Alerts: s.P0Alerts, SessionsScanned: s.SessionsScanned,
		SessionsSkipped: s.SessionsSkipped, Counted: s.counted,
	}
	for _, sig := range s.Signals {
		sw := signalWire{
			Kind: string(sig.Kind), SubjectID: sig.SubjectID, SubjectKind: sig.SubjectKind,
			Seat:  sig.Dims.Seat,
			Agent: sig.Dims.Agent, Machine: sig.Dims.Machine, Persona: sig.Dims.Persona,
			Channel: sig.Dims.Channel, Detector: sig.Detector, Text: sig.Text,
			ToolName: sig.ToolName, Label: sig.Label, Evidence: sig.Evidence,
			Fingerprint: sig.StoredFingerprint,
			Truncated:   sig.Truncated,
			Ordinal:     sig.Ordinal, CallIndex: sig.CallIndex, Seq: sig.Seq,
			RulesVersion: sig.RulesVersion,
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

func DecodeSnapshot(b []byte) (Snapshot, error) {
	var w snapshotWire
	if err := json.Unmarshal(b, &w); err != nil {
		return Snapshot{}, fmt.Errorf("decoding friction snapshot: %w", err)
	}
	s := Snapshot{
		counted: w.Counted, Date: w.Date, P0Alerts: w.P0Alerts, SessionsScanned: w.SessionsScanned, SessionsSkipped: w.SessionsSkipped, Timezone: w.Timezone, RulesVersion: w.RulesVersion,
	}
	for _, sw := range w.Signals {
		sig := friction.Signal{
			Kind: friction.Kind(sw.Kind), SubjectID: sw.SubjectID, SubjectKind: sw.SubjectKind,
			Dims:     friction.Dims{Seat: sw.Seat, Agent: sw.Agent, Machine: sw.Machine, Persona: sw.Persona, Channel: sw.Channel},
			Detector: sw.Detector, Text: sw.Text, ToolName: sw.ToolName, Label: sw.Label,
			Evidence: sw.Evidence, StoredFingerprint: sw.Fingerprint, Truncated: sw.Truncated,
			Ordinal: sw.Ordinal, CallIndex: sw.CallIndex, Seq: sw.Seq,
			RulesVersion: sw.RulesVersion,
		}
		if sw.OccurredAt != "" {
			ts, err := time.Parse(time.RFC3339Nano, sw.OccurredAt)
			if err != nil {
				return Snapshot{}, fmt.Errorf("snapshot occurred_at: %w", err)
			}
			sig.OccurredAt = ts.UTC()
		}
		s.Signals = append(s.Signals, sig)
	}
	return s, nil
}

// RedactDigestMarkdown returns the redacted Markdown for a stored digest while
// keeping storedMarkdown as the source of truth. When snapshotJSON decodes a
// snapshot with signals, matching signal code spans are masked from their
// original snapshot text so flattened multiline private keys and shortened
// 200-rune entries are redacted without altering surrounding lines or dropping
// content when a snapshot is empty or from an older format.
//
// Snapshots written under friction-v12 or newer already store session signals
// and their rendered Markdown masked, so only diagnostic signals (whose text is
// stored unmasked in the snapshot) still need snapshot-assisted matching.
func RedactDigestMarkdown(snapshotJSON, storedMarkdown []byte) []byte {
	if snap, err := DecodeSnapshot(snapshotJSON); err == nil && len(snap.Signals) > 0 {
		sigs := snap.Signals
		if friction.RulesMaskSessionSignals(snap.RulesVersion) {
			var diags []friction.Signal
			for _, s := range snap.Signals {
				if s.Kind == friction.KindDiagnostic {
					diags = append(diags, s)
				}
			}
			sigs = diags
		}
		if len(sigs) > 0 {
			return []byte(friction.RedactMarkdownWithSignals(string(storedMarkdown), sigs))
		}
	}
	return []byte(friction.RedactMarkdown(string(storedMarkdown)))
}
