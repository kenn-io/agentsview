package friction

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestFindDriftedPatterns(t *testing.T) {
	sigDay2 := Signal{
		Kind:        KindError,
		SubjectID:   "s2",
		SubjectKind: SubjectSession,
		Detector:    "error",
		ToolName:    "Bash",
		Text:        "shared build failure",
		Ordinal:     new(2),
		OccurredAt:  time.Date(2026, 9, 15, 10, 0, 0, 0, time.UTC),
	}
	fp := sigDay2.Fingerprint()

	// Day 1 is a legacy v0.53.0 digest rebuilt after trashing s1: no signals and no counted field.
	day1Snap, err := DecodeStoredSnapshot([]byte(`{"date":"2026-09-14","timezone":"UTC","rules_version":"friction-v12","sessions_scanned":0}`))
	require.NoError(t, err)
	day2Snap := StoredSnapshot{
		Date:            "2026-09-15",
		Timezone:        "UTC",
		RulesVersion:    RulesVersion,
		SessionsScanned: 1,
		Signals:         []Signal{sigDay2},
		Counted:         []PatternSubject{{Fingerprint: fp, SubjectID: "s2"}},
	}

	stored := []StoredPatternSummary{
		{
			Fingerprint:     fp,
			FirstSeenDate:   "2026-09-14",
			LastSeenDate:    "2026-09-15",
			OccurrenceCount: 2,
			SessionCount:    2,
			LastSubjectID:   "s2",
		},
		{
			// Sole session was deleted and no signals remain in saved digests.
			Fingerprint:     "fl1:gone",
			FirstSeenDate:   "2026-09-14",
			LastSeenDate:    "2026-09-14",
			OccurrenceCount: 1,
			SessionCount:    1,
			LastSubjectID:   "s-gone",
		},
		{
			// Synthetic pattern with no saved digests in [FirstSeenDate, LastSeenDate] is left alone.
			Fingerprint:     "fl1:no-digests",
			FirstSeenDate:   "2026-09-01",
			LastSeenDate:    "2026-09-01",
			OccurrenceCount: 1,
			SessionCount:    1,
			LastSubjectID:   "s-synthetic",
		},
	}

	snaps := map[string]StoredSnapshot{"2026-09-14": day1Snap, "2026-09-15": day2Snap}
	toDelete, toUpsert := FindDriftedPatterns(
		stored,
		snaps,
		map[string]bool{"s2": true},
	)

	assert.Equal(t, []string{"fl1:gone"}, toDelete)
	require.Len(t, toUpsert, 1)
	rec, ok := toUpsert[fp]
	require.True(t, ok)
	assert.Equal(t, 1, rec.SessionCount)
	assert.Equal(t, 1, rec.OccurrenceCount)
	assert.Equal(t, "2026-09-15", rec.FirstSeenDate)
	assert.Equal(t, "2026-09-15", rec.LastSeenDate)
	assert.Equal(t, "s2", rec.LastSubjectID)

	// Once updated, a second check finds zero drift.
	updated := []StoredPatternSummary{
		{
			Fingerprint:     fp,
			FirstSeenDate:   rec.FirstSeenDate,
			LastSeenDate:    rec.LastSeenDate,
			OccurrenceCount: rec.OccurrenceCount,
			SessionCount:    rec.SessionCount,
			LastSubjectID:   rec.LastSubjectID,
		},
		stored[2],
	}
	toDelete2, toUpsert2 := FindDriftedPatterns(
		updated,
		snaps,
		map[string]bool{"s2": true},
	)
	assert.Empty(t, toDelete2)
	assert.Empty(t, toUpsert2)
}
