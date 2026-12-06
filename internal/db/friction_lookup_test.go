package db

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/friction"
)

func TestLookupFrictionErrors(t *testing.T) {
	d := testDB(t)
	ctx := t.Context()
	base := time.Date(2026, 9, 16, 12, 0, 0, 0, time.UTC)
	first := FrictionFinding{
		Kind: "error", Detector: "error", ToolName: "Bash", Text: "failed at 100%",
		MessageOrdinal: new(1), CallIndex: new(0), OccurredAt: &base,
	}
	latest := first
	latest.OccurredAt = new(base.Add(time.Millisecond))
	latest.CallIndex = new(1)
	latest.Seq = 1
	unlocated := latest
	unlocated.CallIndex = nil
	unlocated.Seq = 2
	nonError := first
	nonError.Kind = "correction"
	nonError.Seq = 3
	for _, seed := range []struct {
		id   string
		rows []FrictionFinding
	}{
		{"a", []FrictionFinding{first, latest, unlocated, nonError}},
		{"b", []FrictionFinding{first}},
		{"trashed", []FrictionFinding{first}},
	} {
		insertSession(t, d, seed.id, "proj")
		require.NoError(t, d.replaceSessionFriction(ctx, seed.id, seed.rows, friction.RulesVersion,
			FrictionHash(seed.rows, friction.RulesVersion)))
	}
	_, err := d.getWriter().ExecContext(ctx, "UPDATE sessions SET deleted_at = ? WHERE id = 'trashed'", base.Format(time.RFC3339))
	require.NoError(t, err)

	readOnly, err := OpenReadOnly(ctx, d.Path())
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, readOnly.CloseContext(context.WithoutCancel(ctx))) })
	q := FrictionLookupQuery{Text: "100%"}
	want := []FrictionErrorOccurrence{
		{SessionID: "a", FailingOrdinal: 1, CallIndex: 1, ToolName: "Bash", Text: latest.Text, OccurredAt: latest.OccurredAt},
		{SessionID: "a", FailingOrdinal: 1, CallIndex: 0, ToolName: "Bash", Text: first.Text, OccurredAt: first.OccurredAt},
		{SessionID: "b", FailingOrdinal: 1, CallIndex: 0, ToolName: "Bash", Text: first.Text, OccurredAt: first.OccurredAt},
	}
	for _, store := range []*DB{d, readOnly} {
		got, err := store.LookupFrictionErrors(ctx, q)
		require.NoError(t, err)
		assert.Equal(t, want, got.Occurrences)
	}

	limited, err := d.LookupFrictionErrors(ctx, FrictionLookupQuery{Text: "failed at", Limit: 1})
	require.NoError(t, err)
	assert.Equal(t, want[:1], limited.Occurrences)
	noTrim, err := d.LookupFrictionErrors(ctx, FrictionLookupQuery{Text: " 100% "})
	require.NoError(t, err)
	assert.Empty(t, noTrim.Occurrences)
	_, err = d.LookupFrictionErrors(ctx, FrictionLookupQuery{Text: "100%", Tool: strings.Repeat("é", 129)})
	require.ErrorIs(t, err, ErrInvalidFrictionLookup)

	// A transcript edit invalidates old coordinates until review catches up.
	require.NoError(t, d.ReplaceSessionMessages(ctx, "a", []Message{{SessionID: "a", Ordinal: 0, Role: "user", Content: "new text"}}))
	stale, err := readOnly.LookupFrictionErrors(ctx, q)
	require.NoError(t, err)
	assert.Equal(t, want[2:], stale.Occurrences)
}

func TestLookupFrictionErrorsReportsUnreviewedArchive(t *testing.T) {
	d := testDB(t)
	ctx := t.Context()
	insertSession(t, d, "unreviewed", "proj")
	q := FrictionLookupQuery{Text: "boom"}

	_, err := d.LookupFrictionErrors(ctx, q)
	require.ErrorIs(t, err, ErrFrictionNotReviewed)

	// A session review skipped is not a completed review.
	insertSession(t, d, "skipped", "proj")
	require.NoError(t, d.UpdateSessionSignals(ctx, "skipped", SessionSignalUpdate{Friction: &SessionFrictionUpdate{
		RulesVersion: friction.SkippedRulesVersion, Hash: FrictionHash(nil, friction.SkippedRulesVersion),
	}}))
	_, err = d.LookupFrictionErrors(ctx, q)
	require.ErrorIs(t, err, ErrFrictionNotReviewed)

	// Review stamps a session even when it finds nothing, so an empty
	// result then means the error was not seen.
	require.NoError(t, d.UpdateSessionSignals(ctx, "unreviewed", SessionSignalUpdate{Friction: &SessionFrictionUpdate{
		RulesVersion: friction.RulesVersion, Hash: FrictionHash(nil, friction.RulesVersion),
	}}))
	got, err := d.LookupFrictionErrors(ctx, q)
	require.NoError(t, err)
	assert.Empty(t, got.Occurrences)

	// A trashed session's review does not count.
	_, err = d.getWriter().ExecContext(ctx, "UPDATE sessions SET deleted_at = '2026-09-16T12:00:00Z' WHERE id = 'unreviewed'")
	require.NoError(t, err)
	_, err = d.LookupFrictionErrors(ctx, q)
	require.ErrorIs(t, err, ErrFrictionNotReviewed)
}
