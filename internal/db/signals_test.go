package db_test

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/coretest"
)

func TestUpdateSessionSignals(t *testing.T) {
	t.Parallel()
	d := coretest.Open(t)
	ctx := t.Context()

	coretest.InsertSession(t, d, "sig-1", "proj", func(s *db.Session) {
		s.MessageCount = 5
	})

	update := db.SessionSignalUpdate{
		ToolFailureSignalCount: 3,
		ToolRetryCount:         2,
		EditChurnCount:         1,
		ConsecutiveFailureMax:  4,
		Outcome:                "completed",
		OutcomeConfidence:      "high",
		EndedWithRole:          "assistant",
		FinalFailureStreak:     0,
		SignalsPendingSince:    nil,
		CompactionCount:        2,
		ContextPressureMax:     new(0.85),
		HealthScore:            new(72),
		HealthGrade:            new("B"),
		QualitySignals: db.QualitySignals{
			Version:                     db.CurrentQualitySignalVersion,
			ShortPromptCount:            2,
			UnstructuredStart:           true,
			MissingSuccessCriteriaCount: 1,
			MissingVerificationCount:    1,
			DuplicatePromptCount:        3,
			NoCodeContextCount:          1,
			RunawayToolLoopCount:        1,
		},
	}
	require.NoError(t, d.UpdateSessionSignals(ctx, "sig-1", update),
		"UpdateSessionSignals")

	got, err := d.GetSessionFull(ctx, "sig-1")
	require.NoError(t, err, "GetSessionFull")
	require.NotNil(t, got, "session not found after update")

	assert.Equal(t, 3, got.ToolFailureSignalCount, "ToolFailureSignalCount")
	assert.Equal(t, 2, got.ToolRetryCount, "ToolRetryCount")
	assert.Equal(t, 1, got.EditChurnCount, "EditChurnCount")
	assert.Equal(t, 4, got.ConsecutiveFailureMax, "ConsecutiveFailureMax")
	assert.Equal(t, "completed", got.Outcome, "Outcome")
	assert.Equal(t, "high", got.OutcomeConfidence, "OutcomeConfidence")
	assert.Equal(t, "assistant", got.EndedWithRole, "EndedWithRole")
	assert.Equal(t, 0, got.FinalFailureStreak, "FinalFailureStreak")
	assert.Equal(t, 2, got.CompactionCount, "CompactionCount")
	assert.Equal(t, db.CurrentQualitySignalVersion, got.QualitySignalVersion,
		"QualitySignalVersion")
	assert.Equal(t, 2, got.ShortPromptCount, "ShortPromptCount")
	assert.True(t, got.UnstructuredStart, "UnstructuredStart")
	assert.Equal(t, 1, got.MissingSuccessCriteriaCount,
		"MissingSuccessCriteriaCount")
	assert.Equal(t, 1, got.MissingVerificationCount,
		"MissingVerificationCount")
	assert.Equal(t, 3, got.DuplicatePromptCount, "DuplicatePromptCount")
	assert.Equal(t, 1, got.NoCodeContextCount, "NoCodeContextCount")
	assert.Equal(t, 1, got.RunawayToolLoopCount, "RunawayToolLoopCount")

	assert.Nil(t, got.SignalsPendingSince, "SignalsPendingSince")
	require.NotNil(t, got.ContextPressureMax, "ContextPressureMax")
	assert.InDelta(t, 0.85, *got.ContextPressureMax, 0, "ContextPressureMax")
	require.NotNil(t, got.HealthScore, "HealthScore")
	assert.Equal(t, 72, *got.HealthScore, "HealthScore")
	require.NotNil(t, got.HealthGrade, "HealthGrade")
	assert.Equal(t, "B", *got.HealthGrade, "HealthGrade")

	// Update again with pending since set and nullable fields
	// cleared.
	pending := "2024-06-01T00:00:00Z"
	update2 := db.SessionSignalUpdate{
		Outcome:             "unknown",
		OutcomeConfidence:   "low",
		SignalsPendingSince: &pending,
	}
	require.NoError(t, d.UpdateSessionSignals(ctx, "sig-1", update2),
		"UpdateSessionSignals (2nd)")

	got2, err := d.GetSessionFull(ctx, "sig-1")
	require.NoError(t, err, "GetSessionFull (2nd)")

	// Verify signals_pending_since is loaded by GetSessionFull
	// (was previously absent from the column lists).
	require.NotNil(t, got2.SignalsPendingSince, "SignalsPendingSince")
	assert.Equal(t, pending, *got2.SignalsPendingSince, "SignalsPendingSince")

	pendingIDs, err := d.PendingSignalSessions(
		ctx, "2024-07-01T00:00:00Z",
	)
	require.NoError(t, err, "PendingSignalSessions")
	assert.Equal(t, []string{"sig-1"}, pendingIDs, "PendingSignalSessions")

	assert.Nil(t, got2.ContextPressureMax, "ContextPressureMax")
	assert.Nil(t, got2.HealthScore, "HealthScore")
	assert.Nil(t, got2.HealthGrade, "HealthGrade")
	assert.Nil(t, got2.StoredQualitySignals(), "StoredQualitySignals")
}

// TestUpdateSessionSignalsBumpsLocalModifiedAt ensures that
// signal updates bump local_modified_at so the session is
// re-selected by the next pg push. Without this bump, sessions
// backfilled by BackfillSignals (e.g. after a PG schema
// migration adds new signal columns) would never propagate to
// PG-backed deployments.
func TestUpdateSessionSignalsBumpsLocalModifiedAt(t *testing.T) {
	t.Parallel()
	d := coretest.Open(t)
	ctx := t.Context()

	coretest.InsertSession(t, d, "lm-1", "proj")

	_, err := d.Writer().Exec(ctx, "UPDATE sessions SET local_modified_at = ? WHERE id = ?", "2000-01-01T00:00:00.000Z", "lm-1")
	require.NoError(t, err)

	// Snapshot local_modified_at after the initial upsert.
	beforeRow, err := d.GetSessionFull(ctx, "lm-1")
	require.NoError(t, err, "GetSessionFull")
	require.NotNil(t, beforeRow, "session not found before update")
	before := ""
	if beforeRow.LocalModifiedAt != nil {
		before = *beforeRow.LocalModifiedAt
	}

	require.NoError(t, d.UpdateSessionSignals(ctx, "lm-1", db.SessionSignalUpdate{
		ToolFailureSignalCount: 1,
		Outcome:                "completed",
		OutcomeConfidence:      "high",
		EndedWithRole:          "assistant",
	}), "UpdateSessionSignals")

	afterRow, err := d.GetSessionFull(ctx, "lm-1")
	require.NoError(t, err, "GetSessionFull (after)")
	require.NotNil(t, afterRow.LocalModifiedAt,
		"local_modified_at not set after signal update")
	require.NotEmpty(t, *afterRow.LocalModifiedAt,
		"local_modified_at not set after signal update")
	assert.Greater(t, *afterRow.LocalModifiedAt, before,
		"local_modified_at not bumped")
}

func TestPendingSignalSessions(t *testing.T) {
	t.Parallel()
	d := coretest.Open(t)
	ctx := t.Context()

	cutoff := "2024-06-01T12:00:00Z"

	// Session with pending_since before cutoff -- should match.
	coretest.InsertSession(t, d, "ps-old", "proj")
	old := db.SessionSignalUpdate{
		Outcome:             "unknown",
		OutcomeConfidence:   "low",
		SignalsPendingSince: new("2024-06-01T10:00:00Z"),
	}
	require.NoError(t, d.UpdateSessionSignals(ctx, "ps-old", old),
		"UpdateSessionSignals ps-old")

	// Session with pending_since after cutoff -- should NOT match.
	coretest.InsertSession(t, d, "ps-new", "proj")
	newer := db.SessionSignalUpdate{
		Outcome:             "unknown",
		OutcomeConfidence:   "low",
		SignalsPendingSince: new("2024-06-01T14:00:00Z"),
	}
	require.NoError(t, d.UpdateSessionSignals(ctx, "ps-new", newer),
		"UpdateSessionSignals ps-new")

	// Session with no pending_since -- should NOT match.
	coretest.InsertSession(t, d, "ps-none", "proj")

	ids, err := d.PendingSignalSessions(ctx, cutoff)
	require.NoError(t, err, "PendingSignalSessions")
	require.Len(t, ids, 1)
	assert.Equal(t, "ps-old", ids[0])
}

// TestBackfillSignalsMarkerOnlyOnSuccess guards the
// completion-marker contract: the one-shot marker must only be
// set when every session was processed successfully. Partial
// runs (e.g. a concurrent resync that disconnects the DB
// mid-backfill) must leave the marker unset so the next
// startup retries.
func TestBackfillSignalsMarkerOnlyOnSuccess(t *testing.T) {
	t.Parallel()
	d := coretest.Open(t)
	ctx := t.Context()

	coretest.InsertSession(t, d, "ok-1", "p")
	coretest.InsertSession(t, d, "ok-2", "p")
	coretest.InsertSession(t, d, "fail-1", "p")

	// One session fails -- marker must NOT be set.
	failOnce := true
	compute := func(_ context.Context, id string) error {
		if id == "fail-1" && failOnce {
			failOnce = false
			return errors.New("simulated failure")
		}
		return d.UpdateSessionSignals(ctx, id, db.SessionSignalUpdate{
			QualitySignals: db.QualitySignals{
				Version: db.CurrentQualitySignalVersion,
			},
		})
	}

	err := d.BackfillSignals(
		ctx,
		compute,
	)
	require.Error(t, err, "expected error from partial backfill")

	// Marker check: a second BackfillSignals call must NOT
	// short-circuit since the marker is unset. It resumes with
	// only the failed session -- the two that succeeded already
	// carry the current signal version.
	calls := 0
	err = d.BackfillSignals(
		ctx,
		func(ctx context.Context, id string) error {
			calls++
			return compute(ctx, id)
		},
	)
	require.NoError(t, err, "retry")
	assert.Equal(t, 1, calls,
		"second backfill should resume with only the failed session")

	// Now the marker should be set; a third call short-circuits.
	calls = 0
	err = d.BackfillSignals(
		ctx,
		func(_ context.Context, _ string) error {
			calls++
			return nil
		},
	)
	require.NoError(t, err, "third call")
	assert.Equal(t, 0, calls,
		"third backfill should see 0 sessions (marker set after clean run)")
}

// TestMessageWritesInvalidateQualitySignalVersion pins the staleness
// contract the startup backfill depends on: any write that changes a
// session's message content must zero quality_signal_version in the
// same transaction. Derived signals and findings are refreshed by
// separate follow-up writes; if those never land (crash, closed DB),
// the zeroed version keeps the session eligible for the backfill
// instead of freezing pre-append derived data as current. Only the
// signal update itself restores the version.
func TestMessageWritesInvalidateQualitySignalVersion(t *testing.T) {
	ctx := t.Context()
	tests := []struct {
		name  string
		write func(t *testing.T, d *db.DB, id string)
	}{
		{
			name: "InsertMessages",
			write: func(t *testing.T, d *db.DB, id string) {
				t.Helper()

				require.NoError(t, d.InsertMessages(ctx, []db.Message{
					{
						SessionID: id, Ordinal: 1, Role: "user",
						Content: "appended",
					},
				}), "InsertMessages")
			},
		},
		{
			name: "WriteSessionIncremental",
			write: func(t *testing.T, d *db.DB, id string) {
				t.Helper()

				_, werr := d.WriteSessionIncremental(ctx, id,
					[]db.Message{{
						SessionID: id, Ordinal: 1,
						Role: "user", Content: "appended",
					}},
					db.IncrementalSessionUpdate{
						MsgCount: 2, UserMsgCount: 2, NextOrdinal: 2,
					},
				)
				require.NoError(t, werr, "WriteSessionIncremental")
			},
		},
		{
			name: "ReplaceSessionMessages",
			write: func(t *testing.T, d *db.DB, id string) {
				t.Helper()

				require.NoError(t, d.ReplaceSessionMessages(ctx, id,
					[]db.Message{{
						SessionID: id, Ordinal: 0,
						Role: "user", Content: "rewritten",
					}},
				), "ReplaceSessionMessages")
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			d := coretest.Open(t)
			const id = "sess"
			coretest.InsertSession(t, d, id, "p")
			coretest.InsertMessages(t, d, coretest.UserMsg(id, 0, "hello"))
			require.NoError(t, d.UpdateSessionSignals(ctx, id, db.SessionSignalUpdate{
				QualitySignals: db.QualitySignals{
					Version: db.CurrentQualitySignalVersion,
				},
			}), "seed current signal version")

			tt.write(t, d, id)

			sess, err := d.GetSessionFull(ctx, id)
			require.NoError(t, err, "GetSessionFull")
			require.NotNil(t, sess)
			assert.Zero(t, sess.QualitySignalVersion,
				"message write must invalidate the signal version")
		})
	}
}

// TestBackfillSignalsSkipsCurrentVersionsWithoutMarker guards the
// post-resync startup cost: a fresh DB has no completion marker, but
// its sessions already carry current signals -- synced inline during
// the resync or copied as orphans from an already-backfilled archive.
// Backfill must recompute only sessions below the current signal
// version instead of walking the whole archive.
func TestBackfillSignalsSkipsCurrentVersionsWithoutMarker(t *testing.T) {
	t.Parallel()
	d := coretest.Open(t)
	ctx := t.Context()

	coretest.InsertSession(t, d, "current-1", "p")
	coretest.InsertSession(t, d, "current-2", "p")
	coretest.InsertSession(t, d, "stale", "p")

	for _, id := range []string{"current-1", "current-2"} {
		require.NoError(t, d.UpdateSessionSignals(ctx, id, db.SessionSignalUpdate{
			QualitySignals: db.QualitySignals{
				Version: db.CurrentQualitySignalVersion,
			},
		}), "UpdateSessionSignals %s", id)
	}
	require.NoError(t, d.UpdateSessionSignals(ctx, "stale", db.SessionSignalUpdate{
		QualitySignals: db.QualitySignals{
			Version: db.CurrentQualitySignalVersion - 1,
		},
	}), "UpdateSessionSignals stale")

	var calls []string
	require.NoError(t, d.BackfillSignals(
		ctx,
		func(_ context.Context, id string) error {
			calls = append(calls, id)
			return d.UpdateSessionSignals(ctx, id, db.SessionSignalUpdate{
				QualitySignals: db.QualitySignals{
					Version: db.CurrentQualitySignalVersion,
				},
			})
		},
	), "BackfillSignals")
	assert.Equal(t, []string{"stale"}, calls,
		"backfill without marker must only recompute stale sessions")
}

func TestBackfillSignalsRecomputesStaleQualityVersions(t *testing.T) {
	t.Parallel()
	d := coretest.Open(t)
	ctx := t.Context()

	coretest.InsertSession(t, d, "stale", "p")
	coretest.InsertSession(t, d, "current", "p")
	coretest.InsertSession(t, d, "empty", "p", func(s *db.Session) {
		s.MessageCount = 0
	})

	if err := d.UpdateSessionSignals(ctx, "stale", db.SessionSignalUpdate{
		QualitySignals: db.QualitySignals{
			Version: db.CurrentQualitySignalVersion - 1,
		},
	}); err != nil {
		require.NoError(t, err, "UpdateSessionSignals stale")
	}
	if err := d.UpdateSessionSignals(ctx, "current", db.SessionSignalUpdate{
		QualitySignals: db.QualitySignals{
			Version: db.CurrentQualitySignalVersion,
		},
	}); err != nil {
		require.NoError(t, err, "UpdateSessionSignals current")
	}
	if err := d.MarkSignalsBackfillDone(ctx); err != nil {
		require.NoError(t, err, "MarkSignalsBackfillDone")
	}

	var calls []string
	if err := d.BackfillSignals(
		ctx,
		func(_ context.Context, id string) error {
			calls = append(calls, id)
			return nil
		},
	); err != nil {
		require.NoError(t, err, "BackfillSignals")
	}
	if len(calls) != 1 || calls[0] != "stale" {
		require.Equal(t, []string{"stale"}, calls, "calls")
	}
}
