package review

import (
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/friction"
)

func sampleSnapshot() Snapshot {
	ord := 3
	return Snapshot{
		Timezone: "Asia/Tokyo", RulesVersion: "friction-v1",
		Date: "2026-09-15", SessionsScanned: 3,
		Signals: []friction.Signal{
			{
				Kind: friction.KindCorrection, SubjectID: "s1", Detector: "correction.chat",
				Dims: friction.Dims{Agent: "claude", Machine: "laptop-01", Persona: "helper", Channel: "general"},
				Text: "no, don't do that", Ordinal: &ord, Seq: 0, SubjectKind: friction.SubjectSession,
				OccurredAt: time.Date(2026, 9, 15, 1, 2, 3, 400000000, time.UTC),
			},
			{
				Kind: friction.KindError, SubjectID: "s2", Detector: "error", ToolName: "Bash",
				Text: "exit 1", CallIndex: &ord, Seq: 1, Dims: friction.Dims{Seat: "seat-02"},
			},
			{
				Kind: friction.KindFrustration, SubjectID: "s2", SubjectKind: friction.SubjectSession,
				Detector: "frustration", Text: "this is still broken", Ordinal: &ord, Seq: 2,
			},
			{
				Kind: friction.KindInterruption, SubjectID: "s2", SubjectKind: friction.SubjectSession,
				Detector: "interruption", Ordinal: &ord, Seq: 3,
			},
			{
				Kind: friction.KindError, SubjectID: "ci-run-7:nightly_check", SubjectKind: friction.SubjectDiagnostic,
				Detector: "error", ToolName: "nightly_check", Text: "ci-run-7:nightly_check: failed", Seq: 0,
			},
		},
		P0Alerts: map[string][]string{"bash": {"s1", "s2", "s3"}},
	}
}

func TestSnapshotRoundTrip(t *testing.T) {
	in := sampleSnapshot()
	encoded, err := EncodeSnapshot(in)
	require.NoError(t, err)
	out, err := DecodeSnapshot(encoded)
	require.NoError(t, err)
	assert.Equal(t, string(friction.RenderMarkdown(in.DigestSnapshot)),
		string(friction.RenderMarkdown(out.DigestSnapshot)),
		"a decoded snapshot re-renders byte-identically")
	require.Len(t, out.Signals, 5)
	assert.Equal(t, in.Signals[0].OccurredAt, out.Signals[0].OccurredAt)
	assert.Equal(t, friction.KindInterruption, out.Signals[3].Kind)
	assert.Equal(t, friction.SubjectDiagnostic, out.Signals[4].SubjectKind)
	assert.True(t, out.Signals[1].OccurredAt.IsZero())

	_, err = DecodeSnapshot([]byte("{"))
	require.Error(t, err)
}

func TestSnapshotRoundTripPreservesStoredFingerprint(t *testing.T) {
	in := sampleSnapshot()
	in.Signals[1].Text = "auth failed with AKIA…PLJM"
	in.Signals[1].StoredFingerprint = "fl1:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

	encoded, err := EncodeSnapshot(in)
	require.NoError(t, err)
	out, err := DecodeSnapshot(encoded)
	require.NoError(t, err)
	assert.Equal(t, in.Signals[1].StoredFingerprint, out.Signals[1].StoredFingerprint)
	assert.Equal(t, in.Signals[1].StoredFingerprint, out.Signals[1].Fingerprint())
	assert.Empty(t, out.Signals[0].StoredFingerprint)
}

func TestRedactDigestMarkdownCurrentVersionSkipsSessionSignalsOnly(t *testing.T) {
	pemBody := strings.Repeat("QUJDREVGR0hJSktM", 4)
	prefixedPEM := "web-1  | -----BEGIN " + "PRIVATE KEY-----\nweb-1  | " + pemBody + "\nweb-1  | -----END " + "PRIVATE KEY-----"
	flatPEM := "web-1  | -----BEGIN " + "PRIVATE KEY----- web-1  | " + pemBody + " web-1  | -----END " + "PRIVATE KEY-----"
	awsKey := "AKIA9X8W7V6U5T4S3R2Q"

	errSig := friction.Signal{Kind: friction.KindError, SubjectID: "s1", ToolName: "Bash", Text: prefixedPEM}
	diagSig := friction.Signal{Kind: friction.KindDiagnostic, SubjectID: "diagnostic:1", SubjectKind: friction.SubjectDiagnostic, Label: "worker", Text: prefixedPEM}

	md := []byte("## Errors\n\n- `s1` / `Bash`: `" + flatPEM + "`\n- `s1` / `Bash`: `denied for " + awsKey + "`\n\n## Diagnostics\n\n- `worker`: `" + flatPEM + "` x1\n")

	// Legacy v11 snapshot: both session and diagnostic signals match and mask.
	v11Raw, err := EncodeSnapshot(Snapshot{
		Date: "2026-09-15", Timezone: "UTC", RulesVersion: "friction-v11",
		Signals: []friction.Signal{errSig, diagSig},
	})
	require.NoError(t, err)
	v11Got := string(RedactDigestMarkdown(v11Raw, md))
	assert.NotContains(t, v11Got, pemBody)
	assert.NotContains(t, v11Got, awsKey)
	assert.Equal(t, 2, strings.Count(v11Got, "[redacted private key block]"))

	// Current v12 snapshot with both session and diagnostic signals: session
	// signals are skipped (v12 stores session signals and their Markdown masked),
	// plain Markdown redaction still masks inline secrets, and diagnostics still
	// use snapshot-assisted masking because snapshot_json keeps diagnostics raw.
	v12Raw, err := EncodeSnapshot(Snapshot{
		Date: "2026-09-15", Timezone: "UTC", RulesVersion: friction.RulesVersion,
		Signals: []friction.Signal{errSig, diagSig},
	})
	require.NoError(t, err)
	v12Got := string(RedactDigestMarkdown(v12Raw, md))
	assert.NotContains(t, v12Got, awsKey)
	assert.Contains(t, v12Got, "- `worker`: `web-1  | [redacted private key block]` x1\n")
	assert.Contains(t, v12Got, "- `s1` / `Bash`: `"+flatPEM+"`\n")
}
