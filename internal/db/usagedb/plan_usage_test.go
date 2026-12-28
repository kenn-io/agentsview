package usagedb

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/coretest"
)

func TestPlanUsageReplaceAndRead(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	ctx := t.Context()
	coretest.InsertSession(t, d.DB, "codex-cloud:thread-a", "proj")
	coretest.InsertSession(t, d.DB, "codex-cloud:thread-b", "proj")

	got, err := d.GetSessionPlanUsage(ctx, "codex-cloud:thread-a")
	require.NoError(t, err)
	assert.Nil(t, got, "no row before the first write")

	require.NoError(t, d.ReplaceSessionPlanUsage(ctx, "codex-cloud:thread-a", coretest.RootPlanUsage()))
	got, err = d.GetSessionPlanUsage(ctx, "codex-cloud:thread-a")
	require.NoError(t, err)
	assert.Equal(t, coretest.RootPlanUsage(), got)
	usage, err := d.GetSessionUsage(ctx, "codex-cloud:thread-a", false)
	require.NoError(t, err)
	require.NotNil(t, usage)
	assert.Equal(t, coretest.RootPlanUsage(), usage.PlanUsage, "the session usage reader returns the row")

	// The thread turns out to be a descendant: its plan figures go, its
	// coverage stays.
	descendant := &db.SessionPlanUsage{
		HasPlanUsage:    true,
		OutcomeKind:     "counted_under",
		OutcomeAt:       "2026-10-04T08:00:00Z",
		CountedUnder:    "codex-cloud:thread-root",
		HasCoverage:     true,
		LastCaptureAt:   "2026-10-01T12:30:00Z",
		UncapturedTurns: 2,
	}
	require.NoError(t, d.ReplaceSessionPlanUsage(ctx, "codex-cloud:thread-a", descendant))
	got, err = d.GetSessionPlanUsage(ctx, "codex-cloud:thread-a")
	require.NoError(t, err)
	assert.Equal(t, descendant, got)

	other, err := d.GetSessionPlanUsage(ctx, "codex-cloud:thread-b")
	require.NoError(t, err)
	assert.Nil(t, other, "a write touches only its own session")

	require.NoError(t, d.ReplaceSessionPlanUsage(ctx, "codex-cloud:thread-a", nil))
	got, err = d.GetSessionPlanUsage(ctx, "codex-cloud:thread-a")
	require.NoError(t, err)
	assert.Nil(t, got, "a nil write removes the row")
	usage, err = d.GetSessionUsage(ctx, "codex-cloud:thread-a", false)
	require.NoError(t, err)
	require.NotNil(t, usage)
	assert.Nil(t, usage.PlanUsage)
}

func TestPlanUsageBumpsLocalModified(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	ctx := t.Context()
	coretest.InsertSession(t, d.DB, "codex-cloud:thread-a", "proj")
	const old = "2000-01-01T00:00:00.000Z"
	setOld := func() {
		_, err := d.Writer().Exec(ctx,
			"UPDATE sessions SET local_modified_at = ? WHERE id = ?", old, "codex-cloud:thread-a")
		require.NoError(t, err)
	}
	localModified := func() string {
		s, err := d.GetSessionFull(ctx, "codex-cloud:thread-a")
		require.NoError(t, err)
		require.NotNil(t, s)
		require.NotNil(t, s.LocalModifiedAt)
		return *s.LocalModifiedAt
	}

	setOld()
	require.NoError(t, d.ReplaceSessionPlanUsage(ctx, "codex-cloud:thread-a", coretest.RootPlanUsage()))
	assert.Greater(t, localModified(), old, "a write is a push candidate")

	setOld()
	require.NoError(t, d.ReplaceSessionPlanUsage(ctx, "codex-cloud:thread-a", nil))
	assert.Greater(t, localModified(), old, "removing a row is a push candidate")

	setOld()
	require.NoError(t, d.ReplaceSessionPlanUsage(ctx, "codex-cloud:thread-a", nil))
	assert.Equal(t, old, localModified(), "removing nothing changes nothing")
}

func TestPlanUsageFingerprints(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	ctx := t.Context()
	coretest.InsertSession(t, d.DB, "codex-cloud:thread-a", "proj")
	coretest.InsertSession(t, d.DB, "codex-cloud:thread-b", "proj")
	require.NoError(t, d.ReplaceSessionPlanUsage(ctx, "codex-cloud:thread-a", coretest.RootPlanUsage()))

	before, err := d.PlanUsageFingerprints(ctx, []string{"codex-cloud:thread-a", "codex-cloud:thread-b"})
	require.NoError(t, err)
	assert.NotEmpty(t, before["codex-cloud:thread-a"])
	assert.Empty(t, before["codex-cloud:thread-b"], "no row, no fingerprint")
	require.Contains(t, before, "codex-cloud:thread-b")

	changed := []func(*db.SessionPlanUsage){
		func(p *db.SessionPlanUsage) { p.OutcomeAt = "2026-10-03T09:00:00Z" },
		func(p *db.SessionPlanUsage) { p.Groups[0].Credits = new("2") },
		func(p *db.SessionPlanUsage) { p.UncapturedTurns = 3 },
		func(p *db.SessionPlanUsage) { p.FiveHourPercent = nil },
	}
	for i, change := range changed {
		p := coretest.RootPlanUsage()
		change(p)
		require.NoError(t, d.ReplaceSessionPlanUsage(ctx, "codex-cloud:thread-a", p))
		after, err := d.PlanUsageFingerprints(ctx, []string{"codex-cloud:thread-a"})
		require.NoError(t, err)
		assert.NotEqual(t, before["codex-cloud:thread-a"], after["codex-cloud:thread-a"], "change %d", i)
	}
}

func TestPlanUsageWrittenByBatchAndRemovedWithSession(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	ctx := t.Context()
	session := db.Session{ID: "codex-cloud:thread-a", Project: "proj", Machine: coretest.DefaultMachine, Agent: "codex-cloud"}
	_, err := d.WriteSessionBatch([]db.SessionBatchWrite{{Session: session, PlanUsage: coretest.RootPlanUsage()}})
	require.NoError(t, err)
	got, err := d.GetSessionPlanUsage(ctx, session.ID)
	require.NoError(t, err)
	assert.Equal(t, coretest.RootPlanUsage(), got)

	_, err = d.WriteSessionBatch([]db.SessionBatchWrite{{Session: session}})
	require.NoError(t, err)
	got, err = d.GetSessionPlanUsage(ctx, session.ID)
	require.NoError(t, err)
	assert.Nil(t, got, "a full write without plan usage clears the old row")

	require.NoError(t, d.ReplaceSessionPlanUsage(ctx, session.ID, coretest.RootPlanUsage()))
	_, err = d.Writer().Exec(ctx, "DELETE FROM sessions WHERE id = ?", session.ID)
	require.NoError(t, err)
	var rows int
	require.NoError(t, d.Reader().QueryRowContext(ctx,
		"SELECT count(*) FROM session_plan_usage").Scan(&rows))
	assert.Zero(t, rows, "deleting the session deletes its row")
}
