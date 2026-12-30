package rebuilddb

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/coretest"
)

func TestToolObservationsReplacementFingerprintAndOrphanCopy(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	coretest.SeedToolRateFixture(t, d.DB)
	before, err := d.ToolCallFingerprint(t.Context(), "recovered")
	require.NoError(t, err)
	parseBefore, err := d.ToolCallParseDiffFingerprint(t.Context(), "recovered")
	require.NoError(t, err)
	signalsWith := func(observations []db.ToolObservation) db.SessionSignalUpdate {
		return db.SessionSignalUpdate{ToolObservations: observations, QualitySignals: db.QualitySignals{Version: db.CurrentQualitySignalVersion}}
	}
	_, err = d.Writer().Exec(t.Context(), `CREATE TRIGGER reject_unchanged_observations BEFORE UPDATE OF observed_outcome ON tool_calls WHEN NEW.session_id='recovered' BEGIN SELECT RAISE(ABORT, 'unexpected observation write'); END`)
	require.NoError(t, err)
	identical := []db.ToolObservation{{MessageOrdinal: 5, Outcome: "content", Repeat: "none"}, {MessageOrdinal: 4, Outcome: "empty", Repeat: "identical"}, {MessageOrdinal: 2, Outcome: "empty", Repeat: "none", SequenceEnding: new("recovered")}}
	// A recompute that leaves every call's facts unchanged must not rewrite tool-call rows.
	for _, observations := range [][]db.ToolObservation{nil, identical, append(identical, db.ToolObservation{MessageOrdinal: 99, Outcome: "unknown", Repeat: "none"})} {
		require.NoError(t, d.UpdateSessionSignals(t.Context(), "recovered", signalsWith(observations)))
	}
	changed := identical[:2]
	require.ErrorContains(t, d.UpdateSessionSignals(t.Context(), "recovered", signalsWith(changed)), "unexpected observation write")
	unchanged, err := d.ToolCallFingerprint(t.Context(), "recovered")
	require.NoError(t, err)
	assert.Equal(t, before, unchanged)
	_, err = d.Writer().Exec(t.Context(), "DROP TRIGGER reject_unchanged_observations")
	require.NoError(t, err)
	require.NoError(t, d.UpdateSessionSignals(t.Context(), "recovered", signalsWith(changed)))
	messages, err := d.GetAllMessages(t.Context(), "recovered")
	require.NoError(t, err)
	assert.Nil(t, messages[0].ToolCalls[0].ObservedOutcome)
	assert.Equal(t, new("identical"), messages[1].ToolCalls[0].ObservedRepeat)
	ending := append([]db.ToolObservation(nil), identical...)
	ending[0].SequenceEnding = new("")
	require.NoError(t, d.UpdateSessionSignals(t.Context(), "recovered", signalsWith(ending)))
	messages, err = d.GetAllMessages(t.Context(), "recovered")
	require.NoError(t, err)
	assert.Equal(t, new(""), messages[2].ToolCalls[0].SequenceEnding)
	require.NoError(t, d.UpdateSessionSignals(t.Context(), "recovered", signalsWith(identical)))
	messages, err = d.GetAllMessages(t.Context(), "recovered")
	require.NoError(t, err)
	assert.Nil(t, messages[2].ToolCalls[0].SequenceEnding)
	after, err := d.ToolCallFingerprint(t.Context(), "recovered")
	require.NoError(t, err)
	assert.Equal(t, before, after)
	replacement := testDB(t)
	_, err = replacement.CopyOrphanedDataFromExcluding(t.Context(), d.Path(), nil)
	require.NoError(t, err)
	copied, err := replacement.ToolCallFingerprint(t.Context(), "recovered")
	require.NoError(t, err)
	assert.Equal(t, before, copied)
	require.NoError(t, d.UpdateSessionSignals(t.Context(), "recovered", signalsWith([]db.ToolObservation{})))
	after, err = d.ToolCallFingerprint(t.Context(), "recovered")
	require.NoError(t, err)
	assert.NotEqual(t, before, after)
	batch, err := d.ToolCallFingerprints(t.Context(), []string{"recovered"})
	require.NoError(t, err)
	assert.Equal(t, after, batch["recovered"])
	parseAfter, err := d.ToolCallParseDiffFingerprint(t.Context(), "recovered")
	require.NoError(t, err)
	assert.Equal(t, parseBefore, parseAfter)
}
