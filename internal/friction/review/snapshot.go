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
