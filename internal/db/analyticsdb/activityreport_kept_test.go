package analyticsdb

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"go.kenn.io/agentsview/internal/db/projectdb"

	"github.com/mattn/go-sqlite3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/activity"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/coretest"
	"go.kenn.io/agentsview/internal/db/usagedb"
	"go.kenn.io/agentsview/internal/export"
	"go.kenn.io/agentsview/internal/kept"
	"go.kenn.io/agentsview/internal/money"
)

func keptActivitySessionWithClaudePair(
	t *testing.T, d *Analytics, id, project, date, messageID, requestID string,
) {
	t.Helper()
	coretest.KeptActivitySession(t, d.DB, id, project, date)
	_, err := d.Writer().ExecContext(t.Context(), `
		UPDATE messages SET claude_message_id = ?, claude_request_id = ?
		WHERE session_id = ? AND ordinal = 1`, messageID, requestID, id)
	require.NoError(t, err)
}

func keptActivityBuild(t *testing.T, d *Analytics, f db.AnalyticsFilter, q activity.Query, wantUsage bool) activity.CandidateArtifacts {
	t.Helper()
	var progress []activity.Progress
	artifacts, err := d.BuildActivityReportArtifacts(t.Context(), f, q, func(p activity.Progress) { progress = append(progress, p) })
	require.NoError(t, err)
	require.NotEmpty(t, progress)
	assert.Equal(t, activity.ProgressLoadingSessions, progress[0].Phase)
	assert.Equal(t, activity.ProgressDone, progress[len(progress)-1].Phase)
	loaded := false
	for _, p := range progress {
		loaded = loaded || p.Phase == activity.ProgressLoadingUsage
	}
	assert.Equal(t, wantUsage, loaded)
	return artifacts
}

func clearKeptActivity(d *Analytics) { d.activityKept.DeleteSlots(func(string) bool { return true }) }

func TestActivityKeptSpawnEdgeChangesLauncher(t *testing.T) {
	d := testDB(t)
	ctx := t.Context()
	coretest.KeptActivitySession(t, d.DB, "parent", "project-a", "2026-06-13")
	coretest.KeptActivitySession(t, d.DB, "child", "project-b", "2026-06-14")
	_, err := d.SetSessionExternalParent(ctx, "child", "parent")
	require.NoError(t, err)
	q := coretest.DayQuery(t, "2026-06-14", "UTC")
	f := db.AnalyticsFilter{Timezone: "UTC", Project: "project-a"}
	assert.Equal(t, 1, keptActivityBuild(t, d, f, q, true).Report.InteractivePeak.Agents)
	keptActivityBuild(t, d, f, q, false)
	_, err = d.Writer().ExecContext(ctx, `UPDATE sessions SET sync_marker = '2020-01-01T00:00:00.000Z' WHERE id = 'child'`)
	require.NoError(t, err)
	result, err := d.Writer().ExecContext(ctx, `INSERT INTO tool_calls (message_id, session_id, tool_name, category, subagent_session_id)
		SELECT id, 'parent', 'Task', 'Task', 'child' FROM messages WHERE session_id = 'parent' AND ordinal = 0`)
	require.NoError(t, err)
	callID, err := result.LastInsertId()
	require.NoError(t, err)
	var marker string
	require.NoError(t, d.Reader().QueryRowContext(ctx, `SELECT sync_marker FROM sessions WHERE id = 'child'`).Scan(&marker))
	assert.Greater(t, marker, "2020-01-01T00:00:00.000Z")
	assert.Zero(t, keptActivityBuild(t, d, f, q, true).Report.InteractivePeak.Agents)
	_, err = d.Writer().ExecContext(ctx, `DELETE FROM tool_calls WHERE id = ?`, callID)
	require.NoError(t, err)
	assert.Equal(t, 1, keptActivityBuild(t, d, f, q, true).Report.InteractivePeak.Agents)
}

func TestActivityKeptHiddenRunEligibility(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	ctx := t.Context()
	coretest.KeptActivitySession(t, d.DB, "visible", "project-a", "2026-06-13")
	q := coretest.DayQuery(t, "2026-06-14", "UTC")
	f := db.AnalyticsFilter{Timezone: "UTC", Project: "project-a"}
	revision, err := d.UsageChangeRevision(ctx)
	require.NoError(t, err)
	coretest.KeptActivitySession(t, d.DB, "hidden", "project-b", "2026-06-14")
	_, err = d.Writer().ExecContext(ctx, `UPDATE sessions SET relationship_type='subagent' WHERE id='hidden'`)
	require.NoError(t, err)
	valid, err := d.keptActivityChangesValid(ctx, revision, []string{"visible"}, []string{"visible"}, f, q)
	require.NoError(t, err)
	assert.True(t, valid, "a native subagent is not hidden launcher evidence")
	_, err = d.SetSessionExternalParent(ctx, "hidden", "visible")
	require.NoError(t, err)
	valid, err = d.keptActivityChangesValid(ctx, revision, []string{"visible"}, []string{"visible"}, f, q)
	require.NoError(t, err)
	assert.False(t, valid)
	q.Partial = true
	valid, err = d.keptActivityChangesValid(ctx, revision, []string{"visible"}, []string{"visible"}, f, q)
	require.NoError(t, err)
	assert.True(t, valid)
	q.Partial = false
	assert.Equal(t, 1, keptActivityBuild(t, d, f, q, true).Report.InteractivePeak.Agents)
	keptActivityBuild(t, d, f, q, false)
	_, err = d.Writer().ExecContext(ctx, `UPDATE sessions SET parser_parent_session_id='visible' WHERE id='hidden'`)
	require.NoError(t, err)
	changed := keptActivityBuild(t, d, f, q, true)
	assert.Zero(t, changed.Report.InteractivePeak.Agents)
	clearKeptActivity(d)
	assert.Equal(t, changed, keptActivityBuild(t, d, f, q, true))
	_, err = d.Writer().ExecContext(ctx, `UPDATE sessions SET parser_parent_session_id=NULL WHERE id='hidden'`)
	require.NoError(t, err)
	assert.Equal(t, 1, keptActivityBuild(t, d, f, q, true).Report.InteractivePeak.Agents)
	keptActivityBuild(t, d, f, q, false)
	require.NoError(t, d.SoftDeleteSession(ctx, "visible"))
	deleted := keptActivityBuild(t, d, f, q, true)
	assert.Zero(t, deleted.Report.InteractivePeak.Agents)
	clearKeptActivity(d)
	assert.Equal(t, deleted, keptActivityBuild(t, d, f, q, true))
}

func TestActivityReportKeptReuse(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	keptActivitySessionWithClaudePair(t, d, "past", "project-a", "2026-06-14", "past-message", "past-request")
	coretest.KeptActivitySession(t, d.DB, "current", "project-a", "2026-06-17")
	q, f := coretest.DayQuery(t, "2026-06-14", "UTC"), db.AnalyticsFilter{Timezone: "UTC"}
	first := keptActivityBuild(t, d, f, q, true)
	require.Equal(t, 500, first.Report.Totals.OutputTokens)
	require.Equal(t, first, keptActivityBuild(t, d, f, q, false))
	require.NoError(t, d.InsertMessages(t.Context(), []db.Message{{SessionID: "current", Ordinal: 2, Role: "assistant", Content: "more", Timestamp: "2026-06-17T10:02:00Z"}}))
	require.Equal(t, first, keptActivityBuild(t, d, f, q, false))
	s, err := d.GetSession(t.Context(), "current")
	require.NoError(t, err)
	require.NotNil(t, s)
	s.MessageCount = 4
	result, err := d.WriteSessionBatchAtomic(t.Context(), []db.SessionBatchWrite{{Session: *s, Messages: []db.Message{{SessionID: s.ID, Ordinal: 3, Role: "assistant", Content: "again", Timestamp: "2026-06-17T10:03:00Z"}}}})
	require.NoError(t, err)
	require.Equal(t, 1, result.WrittenSessions)
	require.Equal(t, first, keptActivityBuild(t, d, f, q, false))
}

func TestActivityReportKeptSkipsTimeDependentTermination(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	coretest.KeptActivitySession(t, d.DB, "past", "project-a", "2026-06-14")
	q := coretest.DayQuery(t, "2026-06-14", "UTC")
	f := db.AnalyticsFilter{Timezone: "UTC", Termination: "active"}

	keptActivityBuild(t, d, f, q, true)
	keptActivityBuild(t, d, f, q, true)
}

func TestActivityReportKeptManyFacts(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	coretest.KeptActivitySession(t, d.DB, "past", "project-a", "2026-06-14")
	messages := make([]db.Message, 256)
	for i := range messages {
		messages[i] = db.Message{
			SessionID: "past", Ordinal: i + 2, Role: "assistant",
			Content: "answer", Timestamp: "2026-06-14T10:01:00Z",
			Model: "kept-model", TokenUsage: []byte(`{"output_tokens":1}`),
		}
	}
	coretest.InsertMessages(t, d.DB, messages...)
	q, f := coretest.DayQuery(t, "2026-06-14", "UTC"), db.AnalyticsFilter{Timezone: "UTC"}
	q.Partial = true
	q.EffectiveEnd = time.Date(2026, 6, 14, 12, 0, 0, 0, time.UTC)
	f.IncludeSubagents = true
	f.IncludeForks = true
	first := keptActivityBuild(t, d, f, q, true)
	assert.Equal(t, 756, first.Report.Totals.OutputTokens)
	assert.Equal(t, first, keptActivityBuild(t, d, f, q, true))

	coretest.InsertMessages(t, d.DB, db.Message{SessionID: "past", Ordinal: 258, Role: "assistant", Content: "more", Timestamp: "2026-06-14T10:02:00Z", Model: "kept-model", TokenUsage: []byte(`{"output_tokens":17}`)})
	after := keptActivityBuild(t, d, f, q, true)
	assert.Equal(t, 773, after.Report.Totals.OutputTokens)
	start, end := ActivityReportRangeBoundsUTC(q)
	sessions, ids, err := d.activityReportSessions(t.Context(), f, start, end)
	require.NoError(t, err)
	raw := rawUsageActivityBackend{activityReportBackend{
		Analytics: d, lowerBound: usagedb.PaddedUTCBound(q.RangeStart.UTC().Format(time.RFC3339), -14),
		upperBound: usagedb.PaddedUTCBound(q.RangeEnd.UTC().Format(time.RFC3339), 14), counted: &activityReportCounted{},
	}}
	want, _, err := activity.BuildReportArtifacts(t.Context(), raw, sessions, ids, q, nil, "raw activity report")
	require.NoError(t, err)
	assert.Equal(t, activity.ReportWithSessions(want), activity.ReportWithSessions(after))
}

func TestActivityReportKeptReinsertsOnlyWhenWatermarkAdvances(t *testing.T) {
	for _, partial := range []bool{false, true} {
		name := "ended"
		if partial {
			name = "ongoing"
		}
		t.Run(name, func(t *testing.T) {
			d := testDB(t)
			coretest.KeptActivitySession(t, d.DB, "past", "project-a", "2026-06-14")
			coretest.KeptActivitySession(t, d.DB, "today", "project-a", "2026-06-15")
			q, f := coretest.DayQuery(t, "2026-06-14", "UTC"), db.AnalyticsFilter{Timezone: "UTC", IncludeSubagents: true, IncludeForks: true}
			if partial {
				q.Partial = true
				q.EffectiveEnd = time.Date(2026, 6, 14, 12, 0, 0, 0, time.UTC)
			}
			first := keptActivityBuild(t, d, f, q, true)
			selection := kept.Selection(f, q)
			if partial {
				selection = activityUsageSelection(f, q)
			}
			version, _, err := d.activityKeptVersion(t.Context())
			require.NoError(t, err)
			entries, ok := d.activityKept.Get(selection, version)
			require.True(t, ok)
			require.Len(t, entries, 1)

			measure := d.activityKept.Size
			sizeCalls := 0
			d.activityKept.Size = func(entry activityKept) int64 {
				sizeCalls++
				return measure(entry)
			}

			require.Equal(t, first, keptActivityBuild(t, d, f, q, partial))
			assert.Zero(t, sizeCalls, "an unchanged watermark must not reinsert the report")

			require.NoError(t, d.RenameSession(t.Context(), "today", new("Today changed")))
			require.Equal(t, first, keptActivityBuild(t, d, f, q, partial))
			version, currentRevision, err := d.activityKeptVersion(t.Context())
			require.NoError(t, err)
			entries, ok = d.activityKept.Get(selection, version)
			require.True(t, ok)
			require.Len(t, entries, 1)
			assert.Equal(t, currentRevision, entries[0].revision)
			assert.Equal(t, 1, sizeCalls, "advancing the journal watermark should reuse the measured size")

			require.Equal(t, first, keptActivityBuild(t, d, f, q, partial))
			assert.Equal(t, 1, sizeCalls, "a second hit at the same watermark must not reinsert the report")
		})
	}
}

func TestActivityReportKeptResumedSessionPeerChanges(t *testing.T) {
	for _, tc := range []struct {
		name      string
		messageID string
		requestID string
		wantUsage bool
	}{
		{name: "fresh Claude IDs"},
		{name: "matching Claude IDs", messageID: "past-message", requestID: "past-request", wantUsage: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := testDB(t)
			keptActivitySessionWithClaudePair(t, d, "past", "project-a", "2026-06-14", "past-message", "past-request")
			q, f := coretest.DayQuery(t, "2026-06-14", "UTC"), db.AnalyticsFilter{Timezone: "UTC", Project: "project-a"}
			first := keptActivityBuild(t, d, f, q, true)
			require.Len(t, first.Sessions, 1)

			coretest.InsertSession(t, d.DB, "resumed-today", "project-a", func(s *db.Session) {
				s.Agent = "claude"
				s.StartedAt = new("2026-06-17T10:00:00Z")
				s.EndedAt = new("2026-06-17T10:01:00Z")
				s.MessageCount = 1
			})
			coretest.InsertMessages(t, d.DB, db.Message{
				SessionID: "resumed-today", Ordinal: 0, Role: "assistant", Content: "resumed",
				Timestamp: "2026-06-14T10:01:00Z", Model: "kept-model",
				TokenUsage:      []byte(`{"output_tokens":600}`),
				ClaudeMessageID: tc.messageID, ClaudeRequestID: tc.requestID,
			})
			after := keptActivityBuild(t, d, f, q, tc.wantUsage)
			if !tc.wantUsage {
				require.Equal(t, first, after)
			} else {
				require.Equal(t, 600, after.Report.Totals.OutputTokens)
			}
		})
	}
}

func TestActivityReportKeptUnrelatedPeerReplayDoesNotRebuild(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	keptActivitySessionWithClaudePair(t, d, "candidate", "project-a", "2026-06-14", "shared-message", "shared-request")
	coretest.InsertSession(t, d.DB, "excluded-peer", "project-b", func(s *db.Session) {
		s.Agent = "claude"
		s.StartedAt = new("2026-06-14T10:01:00Z")
		s.EndedAt = new("2026-06-14T10:03:00Z")
		s.MessageCount = 2
	})
	coretest.InsertMessages(t, d.DB,
		db.Message{
			SessionID: "excluded-peer", Ordinal: 0, Role: "assistant", Content: "matching request",
			Timestamp: "2026-06-14T10:01:00Z", Model: "kept-model",
			TokenUsage:      []byte(`{"output_tokens":631}`),
			ClaudeMessageID: "shared-message", ClaudeRequestID: "shared-request",
		},
		db.Message{
			SessionID: "excluded-peer", Ordinal: 1, Role: "assistant", Content: "other request",
			Timestamp: "2026-06-14T10:02:00Z", Model: "kept-model",
			TokenUsage:      []byte(`{"output_tokens":900}`),
			ClaudeMessageID: "other-message", ClaudeRequestID: "other-request",
		},
	)
	q, f := coretest.DayQuery(t, "2026-06-14", "UTC"), db.AnalyticsFilter{Timezone: "UTC", Project: "project-a"}
	before := keptActivityBuild(t, d, f, q, true)
	require.Equal(t, before, keptActivityBuild(t, d, f, q, false))

	coretest.InsertSession(t, d.DB, "unrelated-replay", "project-c", func(s *db.Session) {
		s.Agent = "claude"
		s.StartedAt = new("2026-06-17T10:00:00Z")
		s.EndedAt = new("2026-06-17T10:01:00Z")
		s.MessageCount = 1
	})
	coretest.InsertMessages(t, d.DB, db.Message{
		SessionID: "unrelated-replay", Ordinal: 0, Role: "assistant", Content: "other request replay",
		Timestamp: "2026-06-14T10:02:00Z", Model: "kept-model",
		TokenUsage:      []byte(`{"output_tokens":777}`),
		ClaudeMessageID: "other-message", ClaudeRequestID: "other-request",
	})

	after := keptActivityBuild(t, d, f, q, false)
	require.Equal(t, before, after)
}

func TestActivityReportKeptJournalReadsChangesPastSnapshot(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	coretest.KeptActivitySession(t, d.DB, "past", "project-a", "2026-06-14")
	q, f := coretest.DayQuery(t, "2026-06-14", "UTC"), db.AnalyticsFilter{Timezone: "UTC"}
	f.IncludeForks = true
	f.IncludeSubagents = true
	keptActivityBuild(t, d, f, q, true)

	selection := kept.Selection(f, q)
	cacheVersion, _, err := d.activityKeptVersion(t.Context())
	require.NoError(t, err)
	entries, ok := d.activityKept.Get(selection, cacheVersion)
	require.True(t, ok)
	cachedRevision := entries[0].revision
	require.NoError(t, d.RenameSession(t.Context(), "past", new("first rename")))
	version, snapshot, err := d.activityKeptVersion(t.Context())
	require.NoError(t, err)
	require.Equal(t, cacheVersion, version)
	require.Greater(t, snapshot, cachedRevision)
	require.NoError(t, d.RenameSession(t.Context(), "past", new("second rename")))

	_, hit, err := d.keptActivityReport(t.Context(), selection, version, snapshot, f, q)
	require.NoError(t, err)
	assert.False(t, hit, "the second write to one session must invalidate the kept report")
}

func TestActivityReportKeptInvalidatesForTerminalEventAfterRange(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	coretest.KeptActivitySession(t, d.DB, "old", "project-a", "2026-06-12")
	q, f := coretest.DayQuery(t, "2026-06-14", "UTC"), db.AnalyticsFilter{Timezone: "UTC"}
	first := keptActivityBuild(t, d, f, q, true)
	assert.Empty(t, first.Sessions)

	require.NoError(t, d.ReplaceSessionMessages(t.Context(), "old", []db.Message{{
		SessionID: "old", Ordinal: 0, Role: "assistant", Content: "tool call",
		Timestamp: "2026-06-12T10:00:00Z", HasToolUse: true,
		ToolCalls: []db.ToolCall{{
			SessionID: "old", ToolName: "test", Category: "Other", ToolUseID: "call",
			ResultEvents: []db.ToolResultEvent{{
				ToolUseID: "call", Source: "tool_execution", Status: "completed",
				Timestamp: "2026-06-16T10:00:00Z",
			}},
		}},
	}}))
	after := keptActivityBuild(t, d, f, q, true)
	require.Len(t, after.Sessions, 1)
	assert.Equal(t, "old", after.Sessions[0].SessionID)
}

func TestActivityReportKeptIgnoresSameIdentityObservationFromToday(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	coretest.KeptActivitySession(t, d.DB, "past", "project-a", "2026-06-14")
	identity := export.ProjectIdentityObservation{
		Project: "project-a", Machine: coretest.DefaultMachine, RootPath: "/work/project-a",
		GitRemote: "https://example.com/team/project-a.git",
	}
	identity.SessionID = "past"
	identity.ObservedAt = time.Date(2026, 6, 14, 11, 0, 0, 0, time.UTC)
	require.NoError(t, d.UpsertProjectIdentityObservation(t.Context(), identity))
	q, f := coretest.DayQuery(t, "2026-06-14", "UTC"), db.AnalyticsFilter{Timezone: "UTC"}
	first := keptActivityBuild(t, d, f, q, true)
	beforeIdentityRevision, err := projectdb.New(d.DB).ProjectIdentityPublicationRevision(t.Context())
	require.NoError(t, err)

	today := db.Session{
		ID: "today", Project: "project-a", Machine: coretest.DefaultMachine, Agent: "claude",
		StartedAt: new("2026-06-15T10:00:00Z"), EndedAt: new("2026-06-15T10:01:00Z"),
		MessageCount: 1,
	}
	identity.SessionID = today.ID
	identity.ObservedAt = time.Date(2026, 6, 15, 10, 2, 0, 0, time.UTC)
	snapshotProject := today.Project
	result, err := d.WriteSessionBatchAtomic(t.Context(), []db.SessionBatchWrite{{
		Session:             today,
		Messages:            []db.Message{{SessionID: today.ID, Ordinal: 0, Role: "user", Content: "today", Timestamp: "2026-06-15T10:00:00Z"}},
		IdentityObservation: identity, IdentitySnapshotProject: &snapshotProject,
	}})
	require.NoError(t, err)
	require.Equal(t, 1, result.WrittenSessions)
	afterIdentityRevision, err := projectdb.New(d.DB).ProjectIdentityPublicationRevision(t.Context())
	require.NoError(t, err)
	assert.Greater(t, afterIdentityRevision, beforeIdentityRevision)
	after := keptActivityBuild(t, d, f, q, false)
	require.Equal(t, first, after)
}

func TestActivityReportKeptValidationWaitsForBulkReadPermit(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	coretest.KeptActivitySession(t, d.DB, "past", "project-a", "2026-06-14")
	q, f := coretest.DayQuery(t, "2026-06-14", "UTC"), db.AnalyticsFilter{Timezone: "UTC"}
	keptActivityBuild(t, d, f, q, true)

	short, ok := d.ShortReads.TryAcquire(db.ShortReadSlots)
	require.True(t, ok)
	defer short()
	releases := make([]func(), 0, db.BulkReadSlots)
	for range db.BulkReadSlots {
		release, err := d.AcquireBulkRead(t.Context())
		require.NoError(t, err)
		releases = append(releases, release)
	}
	defer func() {
		for _, release := range releases {
			release()
		}
	}()

	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	_, err := d.BuildActivityReportArtifacts(ctx, f, q, nil)
	require.ErrorIs(t, err, context.DeadlineExceeded)
}

func TestActivityReportKeptChanges(t *testing.T) {
	for _, tc := range []struct {
		name    string
		prepare func(*testing.T, *Analytics)
		write   func(*testing.T, *Analytics)
		check   func(*testing.T, activity.CandidateArtifacts)
	}{
		{name: "late import", write: func(t *testing.T, d *Analytics) {
			t.Helper()
			coretest.KeptActivitySession(t, d.DB, "late", "project-a", "2026-06-14")
		}, check: func(t *testing.T, a activity.CandidateArtifacts) {
			t.Helper()
			assert.Len(t, a.Sessions, 2)
		}},
		{name: "hard delete", write: func(t *testing.T, d *Analytics) {
			t.Helper()
			require.NoError(t, d.DeleteSession(t.Context(), "past"))
		}, check: func(t *testing.T, a activity.CandidateArtifacts) {
			t.Helper()
			assert.Empty(t, a.Sessions)
		}},
		{name: "restore", prepare: func(t *testing.T, d *Analytics) {
			t.Helper()
			require.NoError(t, d.SoftDeleteSession(t.Context(), "past"))
		}, write: func(t *testing.T, d *Analytics) {
			t.Helper()
			_, err := d.RestoreSession(t.Context(), "past")
			require.NoError(t, err)
		}, check: func(t *testing.T, a activity.CandidateArtifacts) {
			t.Helper()
			assert.Len(t, a.Sessions, 1)
		}},
		{name: "redate", write: func(t *testing.T, d *Analytics) {
			t.Helper()
			s, err := d.GetSession(t.Context(), "past")
			require.NoError(t, err)
			require.NotNil(t, s)
			s.StartedAt = new("2026-06-17T10:00:00Z")
			s.EndedAt = new("2026-06-17T10:01:00Z")
			require.NoError(t, d.UpsertSession(t.Context(), *s))
		}, check: func(t *testing.T, a activity.CandidateArtifacts) {
			t.Helper()
			assert.Empty(t, a.Sessions)
		}},
		{name: "rename", write: func(t *testing.T, d *Analytics) {
			t.Helper()
			require.NoError(t, d.RenameSession(t.Context(), "past", new("Renamed report session")))
		}, check: func(t *testing.T, a activity.CandidateArtifacts) {
			t.Helper()
			require.Len(t, a.Sessions, 1)
			assert.Equal(t, "Renamed report session", a.Sessions[0].Title)
		}},
		{name: "catalog pricing", write: func(t *testing.T, d *Analytics) {
			t.Helper()
			require.NoError(t, d.UpsertModelPricing([]db.ModelPricing{{ModelPattern: "kept-model", OutputPerMTok: money.MustParseDollars("10")}}))
		}, check: func(t *testing.T, a activity.CandidateArtifacts) {
			t.Helper()
			assert.Equal(t, money.MustParseDollars("0.005"), a.Report.Totals.Cost)
		}},
		{name: "project identity", write: func(t *testing.T, d *Analytics) {
			t.Helper()
			require.NoError(t, d.UpsertProjectIdentityObservation(t.Context(), export.ProjectIdentityObservation{
				SessionID: "past", Project: "project-a", Machine: coretest.DefaultMachine,
				RootPath: "/work/project-a", GitRemote: "https://example.com/team/project-a.git",
				ObservedAt: time.Date(2026, 6, 14, 11, 0, 0, 0, time.UTC),
			}))
		}, check: func(t *testing.T, a activity.CandidateArtifacts) {
			t.Helper()
			assert.NotEmpty(t, a.Report.Projects)
		}},
		{name: "excluded Claude peer", prepare: func(t *testing.T, d *Analytics) {
			t.Helper()
			coretest.InsertSession(t, d.DB, "peer", "project-b", func(s *db.Session) {
				s.Agent = "claude"
				s.StartedAt = new("2026-06-14T10:01:00Z")
				s.EndedAt = s.StartedAt
			})
			require.NoError(t, d.ReplaceSessionMessages(t.Context(), "past", []db.Message{{SessionID: "past", Ordinal: 0, Role: "assistant", Content: "partial", Timestamp: "2026-06-14T10:00:00Z", Model: "kept-model", TokenUsage: []byte(`{"output_tokens":5}`), ClaudeMessageID: "shared-message", ClaudeRequestID: "shared-request"}}))
			coretest.InsertMessages(t, d.DB, db.Message{SessionID: "peer", Ordinal: 0, Role: "assistant", Content: "complete", Timestamp: "2026-06-14T10:01:00Z", Model: "kept-model", TokenUsage: []byte(`{"output_tokens":631}`), ClaudeMessageID: "shared-message", ClaudeRequestID: "shared-request"})
		}, write: func(t *testing.T, d *Analytics) {
			t.Helper()
			require.NoError(t, d.DeleteSession(t.Context(), "peer"))
		}, check: func(t *testing.T, a activity.CandidateArtifacts) {
			t.Helper()
			assert.Equal(t, 5, a.Report.Totals.OutputTokens)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := testDB(t)
			coretest.KeptActivitySession(t, d.DB, "past", "project-a", "2026-06-14")
			if tc.prepare != nil {
				tc.prepare(t, d)
			}
			q, f := coretest.DayQuery(t, "2026-06-14", "UTC"), db.AnalyticsFilter{Timezone: "UTC", Project: "project-a"}
			before := keptActivityBuild(t, d, f, q, true)
			require.Equal(t, before, keptActivityBuild(t, d, f, q, false))
			tc.write(t, d)
			changed := keptActivityBuild(t, d, f, q, true)
			tc.check(t, changed)
			assert.NotEqual(t, before, changed)
			clearKeptActivity(d)
			require.Equal(t, changed, keptActivityBuild(t, d, f, q, true))
			require.Equal(t, changed, keptActivityBuild(t, d, f, q, false))
		})
	}
}

func TestActivityReportKeptReadOnlyAndSwappedArchives(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	coretest.KeptActivitySession(t, d.DB, "past", "project-a", "2026-06-14")
	f := db.AnalyticsFilter{Timezone: "UTC"}
	q := coretest.DayQuery(t, "2026-06-14", "UTC")
	before := keptActivityBuild(t, d, f, q, true)
	require.Equal(t, before, keptActivityBuild(t, d, f, q, false))
	databaseID, err := d.GetDatabaseID(t.Context())
	require.NoError(t, err)
	version, revision, err := d.activityKeptVersion(t.Context())
	require.NoError(t, err)

	readOnly, err := db.OpenReadOnly(t.Context(), d.Path())
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, readOnly.Close()) })
	for range 2 {
		require.Equal(t, before, keptActivityBuild(t, New(usagedb.New(readOnly)), f, q, true))
	}
	require.NoError(t, readOnly.Close())

	next := New(usagedb.New(coretest.OpenUnmanaged(t, filepath.Join(t.TempDir(), "next.db"), "next")))
	coretest.KeptActivitySession(t, next.DB, "replacement", "project-a", "2026-06-14")
	_, err = next.Writer().ExecContext(t.Context(), `
		UPDATE archive_metadata SET value = ? WHERE key = ?`,
		databaseID, db.ArchiveMetadataDatabaseIDKey)
	require.NoError(t, err)
	nextVersion, nextRevision, err := next.activityKeptVersion(t.Context())
	require.NoError(t, err)
	require.Equal(t, version, nextVersion)
	require.Equal(t, revision, nextRevision)
	require.NoError(t, next.Close())
	require.NoError(t, d.CloseConnections(t.Context()))
	require.NoError(t, os.Rename(next.Path(), d.Path()))
	require.NoError(t, d.Reopen())
	changed := keptActivityBuild(t, d, f, q, true)
	require.Len(t, changed.Sessions, 1)
	assert.Equal(t, "replacement", changed.Sessions[0].SessionID)
	clearKeptActivity(d)
	require.Equal(t, changed, keptActivityBuild(t, d, f, q, true))
}

func TestActivityOngoingUsageClock(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	coretest.KeptActivitySession(t, d.DB, "past", "project-a", "2026-06-14")
	coretest.InsertSession(t, d.DB, "empty", "project-empty", func(s *db.Session) {
		s.StartedAt = new("2026-06-14T09:00:00Z")
		s.EndedAt = new("2026-06-14T09:01:00Z")
	})
	q := coretest.DayQuery(t, "2026-06-14", "UTC")
	q.Partial = true
	q.EffectiveEnd = time.Date(2026, 6, 14, 10, 0, 30, 0, time.UTC)
	f := db.AnalyticsFilter{Timezone: "UTC", Project: "project-a"}
	emptyFilter := db.AnalyticsFilter{Timezone: "UTC", Project: "project-empty"}
	before := keptActivityBuild(t, d, f, q, true)
	assert.Zero(t, before.Report.Totals.OutputTokens)
	empty := keptActivityBuild(t, d, emptyFilter, q, true)
	require.Len(t, empty.Sessions, 1)
	assert.Zero(t, empty.Report.Totals.OutputTokens)
	id, err := d.GetDatabaseID(t.Context())
	require.NoError(t, err)
	cache, release, err := d.UsageCache.AcquireGeneration(t.Context(), id)
	require.NoError(t, err)
	defer release()
	cache.DB.SetMaxOpenConns(1)
	conn, err := cache.DB.Conn(t.Context())
	require.NoError(t, err)
	require.NoError(t, conn.Raw(func(raw any) error {
		raw.(*sqlite3.SQLiteConn).RegisterAuthorizer(func(op int, table, _, _ string) int {
			if op == sqlite3.SQLITE_READ && table == "usage_facts" {
				return sqlite3.SQLITE_DENY
			}
			return sqlite3.SQLITE_OK
		})
		return nil
	}))
	var count int
	require.Error(t, conn.QueryRowContext(t.Context(), "SELECT COUNT(*) FROM usage_facts").Scan(&count))
	require.NoError(t, conn.Close())
	q.EffectiveEnd = q.EffectiveEnd.Add(time.Second)
	hit := keptActivityBuild(t, d, f, q, true)
	emptyHit := keptActivityBuild(t, d, emptyFilter, q, true)
	q.EffectiveEnd = time.Date(2026, 6, 14, 10, 1, 0, 0, time.UTC)
	boundaryHit := keptActivityBuild(t, d, f, q, true)
	assert.Zero(t, boundaryHit.Report.Totals.OutputTokens)
	conn, err = cache.DB.Conn(t.Context())
	require.NoError(t, err)
	require.NoError(t, conn.Raw(func(raw any) error {
		raw.(*sqlite3.SQLiteConn).RegisterAuthorizer(nil)
		return nil
	}))
	require.NoError(t, conn.Close())
	clearKeptActivity(d)
	q.EffectiveEnd = time.Date(2026, 6, 14, 10, 0, 31, 0, time.UTC)
	fresh := keptActivityBuild(t, d, f, q, true)
	require.Equal(t, fresh, hit)
	require.Equal(t, keptActivityBuild(t, d, emptyFilter, q, true), emptyHit)
	clearKeptActivity(d)
	q.EffectiveEnd = time.Date(2026, 6, 14, 10, 1, 0, 0, time.UTC)
	require.Equal(t, keptActivityBuild(t, d, f, q, true), boundaryHit)
	q.EffectiveEnd = time.Date(2026, 6, 14, 10, 1, 0, 1, time.UTC)
	after := keptActivityBuild(t, d, f, q, true)
	assert.Equal(t, 500, after.Report.Totals.OutputTokens)
	q.EffectiveEnd = time.Date(2026, 6, 14, 10, 0, 30, 0, time.UTC)
	backwards := keptActivityBuild(t, d, f, q, true)
	assert.Zero(t, backwards.Report.Totals.OutputTokens)
}

func TestActivityOngoingUsageChanges(t *testing.T) {
	for _, tc := range []struct {
		name   string
		write  func(*testing.T, *Analytics)
		filter db.AnalyticsFilter
	}{
		{name: "new session", write: func(t *testing.T, d *Analytics) {
			t.Helper()
			coretest.KeptActivitySession(t, d.DB, "new", "project-a", "2026-06-14")
		}},
		{name: "snapshot peer", filter: db.AnalyticsFilter{Project: "project-a"}, write: func(t *testing.T, d *Analytics) {
			t.Helper()
			coretest.InsertSession(t, d.DB, "peer", "project-b", func(s *db.Session) {
				s.Agent = "claude"
				s.StartedAt = new("2026-06-14T10:02:00Z")
				s.EndedAt = s.StartedAt
			})
			coretest.InsertMessages(t, d.DB, db.Message{SessionID: "peer", Ordinal: 0, Role: "assistant", Content: "answer", Timestamp: "2026-06-14T10:02:00Z", Model: "kept-model", TokenUsage: []byte(`{"output_tokens":700}`), ClaudeMessageID: "shared", ClaudeRequestID: "request"})
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := testDB(t)
			keptActivitySessionWithClaudePair(t, d, "past", "project-a", "2026-06-14", "shared", "request")
			q := coretest.DayQuery(t, "2026-06-14", "UTC")
			q.Partial = true
			q.EffectiveEnd = time.Date(2026, 6, 14, 12, 0, 0, 0, time.UTC)
			f := tc.filter
			f.Timezone = "UTC"
			before := keptActivityBuild(t, d, f, q, true)
			tc.write(t, d)
			changed := keptActivityBuild(t, d, f, q, true)
			assert.NotEqual(t, before, changed)
			clearKeptActivity(d)
			require.Equal(t, changed, keptActivityBuild(t, d, f, q, true))
		})
	}
}

func TestActivityOngoingUsageLateTerminal(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	coretest.KeptActivitySession(t, d.DB, "active", "project-a", "2026-06-16")
	coretest.InsertSession(t, d.DB, "old", "project-a", func(s *db.Session) {
		s.Agent = "claude"
		s.StartedAt = new("2026-06-15T09:00:00Z")
		s.EndedAt = new("2026-06-15T10:00:00Z")
		s.MessageCount = 1
	})
	coretest.InsertMessages(t, d.DB, db.Message{SessionID: "old", Ordinal: 0, Role: "assistant", Content: "x", Timestamp: "2026-06-15T09:00:00Z", HasToolUse: true, ToolCalls: []db.ToolCall{{SessionID: "old", ToolName: "exec_command", Category: "Bash", ToolUseID: "late"}}})
	require.NoError(t, d.ReplaceSessionUsageEvents(t.Context(), "old", []db.UsageEvent{{Source: "request", Model: "model", OutputTokens: 700, OccurredAt: "2026-06-16T10:00:00Z", DedupKey: "request"}}))
	q := coretest.DayQuery(t, "2026-06-16", "UTC")
	q.Partial = true
	q.EffectiveEnd = time.Date(2026, 6, 16, 12, 0, 0, 0, time.UTC)
	f := db.AnalyticsFilter{Timezone: "UTC", IncludeSubagents: true, IncludeForks: true}
	before := keptActivityBuild(t, d, f, q, true)
	require.Equal(t, 500, before.Report.Totals.OutputTokens)
	rev, err := d.UsageChangeRevision(t.Context())
	require.NoError(t, err)
	_, err = d.WriteSessionIncremental(t.Context(), "old", nil, db.IncrementalSessionUpdate{MsgCount: 1, NextOrdinal: 1, ToolCallResultUpdates: []db.ToolCallResultUpdate{{ToolUseID: "late", Position: db.ToolCallPosition{MessageOrdinal: 0, CallIndex: 0}, Events: []db.ToolResultEvent{{Source: "tool_execution", Status: "completed", Content: "done", Timestamp: "2026-06-16T11:00:00Z"}}}}})
	require.NoError(t, err)
	next, err := d.UsageChangeRevision(t.Context())
	require.NoError(t, err)
	require.Greater(t, next, rev)
	changes, err := d.LoadUsageChanges(t.Context(), rev, next)
	require.NoError(t, err)
	require.Contains(t, changes, "old")
	got := keptActivityBuild(t, d, f, q, true)
	require.Equal(t, 1200, got.Report.Totals.OutputTokens)
	clearKeptActivity(d)
	require.Equal(t, got, keptActivityBuild(t, d, f, q, true))
}

func TestActivityKeptInvalidatesOnExternalParentRenameAndRestore(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	d := testDB(t)
	coretest.InsertSession(t, d.DB, "parent", "project-a", func(s *db.Session) {
		s.Agent = "claude"
		s.SessionName = new("Initial parent")
		s.StartedAt = new("2026-06-12T09:00:00Z")
		s.EndedAt = new("2026-06-12T10:00:00Z")
	})
	coretest.InsertSession(t, d.DB, "child", "project-a", func(s *db.Session) {
		s.Agent = "claude"
		s.RelationshipType = "subagent"
		s.ParentSessionID = new("parent")
		s.StartedAt = new("2026-06-14T10:00:00Z")
		s.EndedAt = new("2026-06-14T10:05:00Z")
	})
	coretest.SeedMessage(t, d.DB, "child", 1, "user", "2026-06-14T10:00:00Z", "")
	coretest.SeedMessage(t, d.DB, "child", 2, "assistant", "2026-06-14T10:05:00Z", "opus")

	q := coretest.DayQuery(t, "2026-06-14", "UTC")
	f := db.AnalyticsFilter{Timezone: "UTC", IncludeSubagents: true, IncludeForks: true}

	first := keptActivityBuild(t, d, f, q, true)
	require.Len(t, first.Sessions, 1)
	assert.Equal(t, "Initial parent", first.Sessions[0].Title)
	keptActivityBuild(t, d, f, q, false)

	require.NoError(t, d.RenameSession(ctx, "parent", new("Updated parent")))
	renamed := keptActivityBuild(t, d, f, q, true)
	require.Len(t, renamed.Sessions, 1)
	assert.Equal(t, "Updated parent", renamed.Sessions[0].Title)
	keptActivityBuild(t, d, f, q, false)

	require.NoError(t, d.SoftDeleteSession(ctx, "parent"))
	deleted := keptActivityBuild(t, d, f, q, true)
	require.Empty(t, deleted.Sessions)
	keptActivityBuild(t, d, f, q, false)

	_, err := d.RestoreSession(ctx, "parent")
	require.NoError(t, err)
	restored := keptActivityBuild(t, d, f, q, true)
	require.Len(t, restored.Sessions, 1)
	assert.Equal(t, "Updated parent", restored.Sessions[0].Title)
	keptActivityBuild(t, d, f, q, false)
}

func TestActivityKeptInvalidatesThroughSoftDeletedIntermediateSubagent(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	d := testDB(t)
	coretest.InsertSession(t, d.DB, "root", "project-a", func(s *db.Session) {
		s.Agent = "claude"
		s.SessionName = new("Root title")
		s.StartedAt = new("2026-06-11T09:00:00Z")
		s.EndedAt = new("2026-06-11T10:00:00Z")
	})
	coretest.InsertSession(t, d.DB, "mid", "project-a", func(s *db.Session) {
		s.Agent = "claude"
		s.RelationshipType = "subagent"
		s.ParentSessionID = new("root")
		s.SessionName = new("Mid title")
		s.StartedAt = new("2026-06-12T09:00:00Z")
		s.EndedAt = new("2026-06-12T10:00:00Z")
	})
	require.NoError(t, d.SoftDeleteSession(ctx, "mid"))
	coretest.InsertSession(t, d.DB, "leaf", "project-a", func(s *db.Session) {
		s.Agent = "claude"
		s.RelationshipType = "subagent"
		s.ParentSessionID = new("mid")
		s.StartedAt = new("2026-06-14T10:00:00Z")
		s.EndedAt = new("2026-06-14T10:05:00Z")
	})
	coretest.SeedMessage(t, d.DB, "leaf", 1, "user", "2026-06-14T10:00:00Z", "")
	coretest.SeedMessage(t, d.DB, "leaf", 2, "assistant", "2026-06-14T10:05:00Z", "opus")

	q := coretest.DayQuery(t, "2026-06-14", "UTC")
	f := db.AnalyticsFilter{Timezone: "UTC", IncludeSubagents: true, IncludeForks: true}

	first := keptActivityBuild(t, d, f, q, true)
	require.Len(t, first.Sessions, 1)
	assert.Equal(t, "Root title", first.Sessions[0].Title)
	keptActivityBuild(t, d, f, q, false)

	// Renaming the grandparent must invalidate the kept report.
	require.NoError(t, d.RenameSession(ctx, "root", new("Root renamed")))
	renamed := keptActivityBuild(t, d, f, q, true)
	require.Len(t, renamed.Sessions, 1)
	assert.Equal(t, "Root renamed", renamed.Sessions[0].Title)
	keptActivityBuild(t, d, f, q, false)

	// Restoring the soft-deleted intermediate must invalidate the kept report
	// and switch the leaf's inherited title to the restored intermediate.
	_, err := d.RestoreSession(ctx, "mid")
	require.NoError(t, err)
	restored := keptActivityBuild(t, d, f, q, true)
	require.Len(t, restored.Sessions, 1)
	assert.Equal(t, "Mid title", restored.Sessions[0].Title)
	keptActivityBuild(t, d, f, q, false)
}
