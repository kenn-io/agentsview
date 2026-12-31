package sync

import (
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/sync/sessionwrite"
)

func TestBackfillSignalComputerReleasesAccumulatedHeap(t *testing.T) {
	fx := newEngineFixture(t)
	ctx := t.Context()
	const id = "s1"
	require.NoError(t, fx.db.UpsertSession(ctx, db.Session{
		ID: id, Project: "proj", Machine: "m", Agent: "claude",
		MessageCount: 1, UserMessageCount: 1,
	}))
	require.NoError(t, fx.db.ReplaceSessionMessages(ctx, id, []db.Message{{
		SessionID: id,
		Ordinal:   0,
		Role:      "user",
		Content:   strings.Repeat("x", 128),
	}}))

	oldThreshold := sessionwrite.RecomputeHeapReleaseThreshold
	oldFree := sessionwrite.FreeRecomputeHeap
	defer func() {
		sessionwrite.RecomputeHeapReleaseThreshold = oldThreshold
		sessionwrite.FreeRecomputeHeap = oldFree
	}()
	sessionwrite.RecomputeHeapReleaseThreshold = 1
	var calls int
	sessionwrite.FreeRecomputeHeap = func() {
		calls++
	}

	compute := fx.engine.BackfillSignalComputer()
	require.NoError(t, compute(ctx, id))

	assert.Equal(t, 1, calls)
}

func TestRecomputeSignalsDoesNotReleaseHeapDirectly(t *testing.T) {
	fx := newEngineFixture(t)
	ctx := t.Context()
	const id = "s1"
	require.NoError(t, fx.db.UpsertSession(ctx, db.Session{
		ID: id, Project: "proj", Machine: "m", Agent: "claude",
		MessageCount: 1, UserMessageCount: 1,
	}))
	require.NoError(t, fx.db.ReplaceSessionMessages(ctx, id, []db.Message{{
		SessionID: id,
		Ordinal:   0,
		Role:      "user",
		Content:   strings.Repeat("x", 128),
	}}))

	oldThreshold := sessionwrite.RecomputeHeapReleaseThreshold
	oldFree := sessionwrite.FreeRecomputeHeap
	defer func() {
		sessionwrite.RecomputeHeapReleaseThreshold = oldThreshold
		sessionwrite.FreeRecomputeHeap = oldFree
	}()
	sessionwrite.RecomputeHeapReleaseThreshold = 1
	var calls int
	sessionwrite.FreeRecomputeHeap = func() {
		calls++
	}

	require.NoError(t, fx.engine.RecomputeSignals(ctx, id))

	assert.Zero(t, calls)
}

func TestBackfillSignalsRecomputesVersion2TerminalAPIErrorSession(t *testing.T) {
	t.Parallel()
	fx := newEngineFixture(t)
	ctx := t.Context()
	const id = "api-stale"
	endedAt := time.Now().Add(-time.Hour).UTC().Format(time.RFC3339Nano)

	require.NoError(t, fx.db.UpsertSession(ctx, db.Session{
		ID: id, Project: "proj", Machine: "m", Agent: "claude",
		MessageCount: 2, UserMessageCount: 1, EndedAt: &endedAt,
	}))
	require.NoError(t, fx.db.ReplaceSessionMessages(ctx, id, []db.Message{
		{SessionID: id, Ordinal: 0, Role: "user", Content: "hello"},
		{
			SessionID: id, Ordinal: 1, Role: "assistant",
			Content: "API Error: Unable to connect to API (ConnectionRefused)",
		},
	}))
	require.NoError(t, fx.db.UpdateSessionSignals(ctx, id, db.SessionSignalUpdate{
		Outcome:           "completed",
		OutcomeConfidence: "medium",
		QualitySignals: db.QualitySignals{
			Version: 2,
		},
	}))

	require.NoError(t, fx.db.BackfillSignals(ctx, fx.engine.BackfillSignalComputer()))

	sess, err := fx.db.GetSessionFull(ctx, id)
	require.NoError(t, err)
	require.NotNil(t, sess)
	assert.Equal(t, db.CurrentQualitySignalVersion, sess.QualitySignalVersion)
	assert.Equal(t, "errored", sess.Outcome)
	assert.Equal(t, "medium", sess.OutcomeConfidence)
}
