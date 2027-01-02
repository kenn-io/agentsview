package review

import "go.kenn.io/agentsview/internal/friction"

type patternSubject = friction.PatternSubject

// Snapshot freezes the renderer input at build time.
type Snapshot = friction.StoredSnapshot

func EncodeSnapshot(s Snapshot) ([]byte, error) {
	return friction.EncodeStoredSnapshot(s)
}

func DecodeSnapshot(b []byte) (Snapshot, error) {
	return friction.DecodeStoredSnapshot(b)
}

// RedactDigestMarkdown returns the redacted Markdown for a stored digest while
// keeping storedMarkdown as the source of truth. When snapshotJSON decodes a
// snapshot with signals, matching signal code spans are masked from their
// original snapshot text so flattened multiline private keys and shortened
// 200-rune entries are redacted without altering surrounding lines or dropping
// content when a snapshot is empty or from an older format.
//
// Snapshots written under current or newer rules already store session signals
// and their rendered Markdown masked, so only diagnostic signals (whose text is
// stored unmasked in the snapshot) still need snapshot-assisted matching.
func RedactDigestMarkdown(snapshotJSON, storedMarkdown []byte) []byte {
	if snap, err := DecodeSnapshot(snapshotJSON); err == nil && len(snap.Signals) > 0 {
		sigs := snap.Signals
		if friction.RulesVersionCurrent(snap.RulesVersion) {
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
