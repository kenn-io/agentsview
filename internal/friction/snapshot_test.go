package friction

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestPurgeSessionsFromSnapshot(t *testing.T) {
	t.Parallel()
	t1 := time.Date(2026, 9, 14, 10, 0, 0, 0, time.UTC)
	t2 := time.Date(2026, 9, 14, 11, 0, 0, 0, time.UTC)
	sharedA := Signal{
		Kind: KindError, SubjectID: "claude:s1", SubjectKind: SubjectSession,
		Detector: DetectorError, ToolName: "Bash", Text: "shared failure",
		Ordinal: new(2), OccurredAt: t1,
	}
	sharedB := sharedA
	sharedB.SubjectID = "claude:s2"
	sharedB.Ordinal = new(5)
	sharedB.OccurredAt = t2
	onlyB := Signal{
		Kind: KindError, SubjectID: "claude:s2", SubjectKind: SubjectSession,
		Detector: DetectorError, ToolName: "Bash", Text: "private failure text",
		Ordinal: new(7), OccurredAt: t2,
	}
	diag := Signal{
		Kind: KindDiagnostic, SubjectID: "diagnostic:d1", SubjectKind: SubjectDiagnostic,
		Label: "worker", Text: "launch failed", OccurredAt: t1,
	}

	snap := StoredSnapshot{
		Date:            "2026-09-14",
		Signals:         []Signal{sharedA, sharedB, onlyB, diag},
		P0Alerts:        map[string][]string{"Bash": {"claude:s1", "claude:s2", "claude:s3"}},
		SessionsScanned: 3,
		SessionsSkipped: []string{"claude:s2", "claude:other"},
		Counted: []PatternSubject{
			{Fingerprint: sharedA.Fingerprint(), SubjectID: "claude:s1"},
			{Fingerprint: sharedB.Fingerprint(), SubjectID: "claude:s2"},
			{Fingerprint: onlyB.Fingerprint(), SubjectID: "claude:s2"},
		},
		Timezone:     "UTC",
		RulesVersion: RulesVersion,
	}

	updated, changed, deltas, remaining := PurgeSessionsFromSnapshot(snap, map[string]bool{"claude:s2": true}, 1)
	require.True(t, changed)
	assert.Equal(t, 2, updated.SessionsScanned)
	assert.Equal(t, []string{"claude:other"}, updated.SessionsSkipped)
	assert.Empty(t, updated.P0Alerts, "tool dropping below P0 threshold is removed")
	assert.Equal(t, []Signal{sharedA, diag}, updated.Signals)
	assert.Equal(t, []PatternSubject{{Fingerprint: sharedA.Fingerprint(), SubjectID: "claude:s1"}}, updated.Counted)
	assert.Equal(t, PatternPurgeDelta{Occurrences: 1, Sessions: 1}, deltas[sharedA.Fingerprint()])
	assert.Equal(t, PatternPurgeDelta{Occurrences: 1, Sessions: 1}, deltas[onlyB.Fingerprint()])
	assert.Equal(t, sharedA, remaining[sharedA.Fingerprint()])
	_, hasOnlyB := remaining[onlyB.Fingerprint()]
	assert.False(t, hasOnlyB)

	md := string(RenderMarkdown(updated.DigestSnapshot))
	assert.NotContains(t, md, "private failure text")
	assert.NotContains(t, md, "claude:s2")
	assert.Contains(t, md, "shared failure")
	assert.Contains(t, md, "launch failed")
}

func TestPurgeSessionsFromSnapshotDoesNotDropScannedBelowSurvivingSignals(t *testing.T) {
	t.Parallel()
	liveSig := Signal{
		Kind: KindError, SubjectID: "claude:live", SubjectKind: SubjectSession,
		Detector: DetectorError, ToolName: "Bash", Text: "live failure",
		Ordinal: new(1), OccurredAt: time.Date(2026, 9, 14, 10, 0, 0, 0, time.UTC),
	}
	// Simulate a digest rebuilt after claude:omitted was dropped (SessionsScanned=1)
	// while claude:omitted still had a friction_digest_sessions membership row.
	snap := StoredSnapshot{
		Date:            "2026-09-14",
		Signals:         []Signal{liveSig},
		SessionsScanned: 1,
		Timezone:        "UTC",
		RulesVersion:    RulesVersion,
	}
	updated, changed, _, _ := PurgeSessionsFromSnapshot(snap, map[string]bool{"claude:omitted": true}, 1)
	assert.False(t, changed)
	assert.Equal(t, 1, updated.SessionsScanned, "live signal session keeps SessionsScanned >= 1")
}

func TestRecomputePatternsFromSnapshotsOrdersFractionalTimestamps(t *testing.T) {
	t.Parallel()
	exact := time.Date(2026, 9, 14, 10, 0, 0, 0, time.UTC)
	laterMs := time.Date(2026, 9, 14, 10, 0, 0, 100_000_000, time.UTC)
	s1 := Signal{
		Kind: KindError, SubjectID: "claude:exact", SubjectKind: SubjectSession,
		Detector: DetectorError, ToolName: "Bash", Text: "shared failure",
		Ordinal: new(1), OccurredAt: exact,
	}
	s2 := s1
	s2.SubjectID = "claude:later-ms"
	s2.Ordinal = new(2)
	s2.OccurredAt = laterMs

	fp := s1.Fingerprint()
	recomputed := RecomputePatternsFromSnapshots(
		map[string]StoredSnapshot{
			"2026-09-14": {Date: "2026-09-14", Signals: []Signal{s2, s1}},
		},
		map[string]bool{fp: true},
		map[string]bool{"claude:exact": true, "claude:later-ms": true},
	)
	rec, ok := recomputed[fp]
	require.True(t, ok)
	assert.Equal(t, "claude:later-ms", rec.LastSubjectID)
	assert.Equal(t, new(2), rec.LastOrdinal)
	assert.Equal(t, 2, rec.SessionCount)
	assert.Equal(t, 2, rec.OccurrenceCount)
}

func TestRecomputePatternsFromSnapshotsUsesSavedCreditsOverAddedSignals(t *testing.T) {
	t.Parallel()
	t1 := time.Date(2026, 9, 14, 10, 0, 0, 0, time.UTC)
	t2 := time.Date(2026, 9, 14, 11, 0, 0, 0, time.UTC)
	sig1 := Signal{
		Kind: KindError, SubjectID: "claude:b", SubjectKind: SubjectSession,
		Detector: DetectorError, ToolName: "Bash", Text: "shared failure",
		Ordinal: new(2), OccurredAt: t1,
	}
	sig2 := sig1
	sig2.Ordinal = new(11)
	sig2.OccurredAt = t2
	fp := sig1.Fingerprint()

	// Session B originally received 1 credited occurrence, then gained a second
	// matching signal on rebuild. Recomputing must keep its 1 credit while still
	// selecting the refreshed ordinal 11 as the latest example.
	recomputed := RecomputePatternsFromSnapshots(
		map[string]StoredSnapshot{
			"2026-09-14": {
				DigestSnapshot: DigestSnapshot{Date: "2026-09-14", Signals: []Signal{sig1, sig2}},
				Counted:        []PatternSubject{{Fingerprint: fp, SubjectID: "claude:b", Occurrences: 1}},
			},
		},
		map[string]bool{fp: true},
		map[string]bool{"claude:b": true},
	)
	rec, ok := recomputed[fp]
	require.True(t, ok)
	assert.Equal(t, 1, rec.SessionCount)
	assert.Equal(t, 1, rec.OccurrenceCount, "rebuilt extra signals must not inflate saved credited occurrences")
	assert.Equal(t, "claude:b", rec.LastSubjectID)
	assert.Equal(t, new(11), rec.LastOrdinal)
}
