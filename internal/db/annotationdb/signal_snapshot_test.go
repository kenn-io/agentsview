package annotationdb

import (
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/coretest"
)

func TestReplaceSessionSignalsIfRevisionRejectsStaleSnapshot(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	coretest.InsertSession(t, d.DB, "signal-race", "proj")

	sess, err := d.GetSessionFull(t.Context(), "signal-race")
	require.NoError(t, err)
	require.NotNil(t, sess)
	require.NotNil(t, sess.TranscriptRevision)
	currentRevision := *sess.TranscriptRevision
	initialOutcome := sess.Outcome

	update := db.SessionSignalUpdate{
		Outcome:             "completed",
		OutcomeConfidence:   "high",
		SecretLeakCount:     1,
		SecretsRulesVersion: "rules-v1",
		QualitySignals: db.QualitySignals{
			Version: db.CurrentQualitySignalVersion,
		},
	}
	finding := db.SecretFinding{
		RuleName:       "test-secret",
		Confidence:     "definite",
		LocationKind:   "message",
		MessageOrdinal: 0,
		MatchEnd:       4,
		RedactedMatch:  "****",
		RulesVersion:   "rules-v1",
	}
	state := db.SessionSignalState{
		State:         []byte("stale-state"),
		SignalVersion: db.CurrentQualitySignalVersion,
	}

	applied, err := d.ReplaceSessionSignalsIfRevision(t.Context(),
		"signal-race", currentRevision+"-stale", []db.SecretFinding{finding},
		update, state,
	)
	require.NoError(t, err)
	require.False(t, applied)

	afterReject, err := d.GetSessionFull(t.Context(), "signal-race")
	require.NoError(t, err)
	require.Equal(t, initialOutcome, afterReject.Outcome)
	_, ok, err := d.GetSessionSignalState(t.Context(), "signal-race")
	require.NoError(t, err)
	require.False(t, ok)
	findings, err := d.SessionSecretFindings(t.Context(), "signal-race")
	require.NoError(t, err)
	require.Empty(t, findings)

	applied, err = d.ReplaceSessionSignalsIfRevision(t.Context(),
		"signal-race", currentRevision, []db.SecretFinding{finding}, update, state,
	)
	require.NoError(t, err)
	require.True(t, applied)

	afterApply, err := d.GetSessionFull(t.Context(), "signal-race")
	require.NoError(t, err)
	require.Equal(t, "completed", afterApply.Outcome)
	storedState, ok, err := d.GetSessionSignalState(t.Context(), "signal-race")
	require.NoError(t, err)
	require.True(t, ok)
	require.Equal(t, currentRevision, storedState.TranscriptRevision)
	require.Equal(t, []byte("stale-state"), storedState.State)
	findings, err = d.SessionSecretFindings(t.Context(), "signal-race")
	require.NoError(t, err)
	require.Len(t, findings, 1)
}
