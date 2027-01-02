package friction

import (
	"crypto/sha256"
	"encoding/hex"
	"unicode/utf8"

	"golang.org/x/exp/utf8string"
)

const titleContextRunes = 80

// Title is the deterministic issue title and fingerprint input.
// Text and labels are limited to 80 runes without an ellipsis.
func (s Signal) Title() string {
	switch s.Kind {
	case KindCorrection:
		return "[friction/correction] " + s.SubjectID + ": " + titleCut(s.Text)
	case KindError:
		return "[friction/error] " + s.ToolName + ": " + titleCut(s.Text)
	case KindWorkaround:
		return "[friction/workaround] " + s.Label + ": " + titleCut(s.Text)
	case KindPattern:
		return "[friction/pattern] " + s.SubjectID + ": " + titleCut(s.Text)
	case KindDeferral:
		return "[friction/deferral] " + s.SubjectID + ": " + titleCut(s.Label)
	case KindFrustration:
		return "[friction/frustration] " + s.SubjectID + ": " + titleCut(s.Text)
	case KindInterruption:
		return "[friction/interruption] " + s.SubjectID
	default:
		return "[friction/" + string(s.Kind) + "] " + s.SubjectID
	}
}

// titleCut cuts by code points and is exempt from whole-character shortening:
// Fingerprint hashes the title, and that hash is a pattern's stored identity.
func titleCut(s string) string {
	return utf8string.NewString(s).Slice(0, min(titleContextRunes, utf8.RuneCountInString(s)))
}

// Fingerprint is the full SHA-256 hash of the deterministic title. When
// StoredFingerprint is set (for signals whose text or label was masked),
// it preserves the original unmasked pattern identity.
func (s Signal) Fingerprint() string {
	if s.StoredFingerprint != "" {
		return s.StoredFingerprint
	}
	return FingerprintTitle(s.Title())
}

// FingerprintTitle hashes an already-rendered title so persistence can reuse it.
func FingerprintTitle(title string) string {
	// Most titles fit on the stack; append still accepts longer subject IDs.
	var input [512]byte
	sum := sha256.Sum256(append(input[:0], title...))
	var encoded [4 + sha256.Size*2]byte
	copy(encoded[:], "fl1:")
	hex.Encode(encoded[4:], sum[:])
	return string(encoded[:])
}
