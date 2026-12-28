//go:build fts5

package usagedb

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/coretest"
)

func TestCaptureUsageQueryBoundedCandidatesAndMetadata(t *testing.T) {
	t.Parallel()
	database := usageCandidateFixture(t)
	filter := UsageFilter{
		From: "2026-08-10", To: "2026-08-10", Timezone: "UTC",
		Project: "keep", Model: "model-x",
	}

	snapshot, err := database.CaptureUsageQuery(
		t.Context(), filter, UsageQueryKindToken,
	)
	require.NoError(t, err)
	require.NoError(t, snapshot.Close())

	assert.NotEmpty(t, snapshot.DatabaseID)
	assert.Equal(t, int64(1), snapshot.CursorHighWater)
	assert.Equal(t, []usageQueryInterval{{
		FromMillis: 1786320000000, ToMillis: 1786406400000,
		FromLocalDate: "2026-08-10", ToLocalDate: "2026-08-10",
	}}, snapshot.Intervals)

	assert.Equal(t, []string{
		"blank-message", "event", "filtered-competitor", "inside-message",
		"model-filtered",
	}, usageQuerySessionIDs(snapshot.Sessions))
	byID := make(map[string]UsageQuerySession, len(snapshot.Sessions))
	for _, session := range snapshot.Sessions {
		byID[session.ID] = session
	}
	assert.Equal(t, UsageQuerySession{
		ID: "inside-message", Project: "keep", Machine: "machine-a",
		Agent: "claude", GitBranch: "main",
		CreatedAt:   "2026-08-01T00:00:00.000Z",
		StartedAt:   "2026-08-01T00:00:00Z",
		DisplayName: "Inside", SessionName: "Inside", StartedAtMillis: new(int64(1785542400000)),
		StartedAtNanos:   new(int64(0)),
		UserMessageCount: 2, PassesFilter: true,
	}, byID["inside-message"])
	assert.False(t, byID["filtered-competitor"].PassesFilter,
		"session filters must be recorded, not applied to candidate discovery")
	assert.True(t, byID["model-filtered"].PassesFilter,
		"model filters apply to facts after ranking, not session metadata")

	assert.Equal(t, usageQuerySessionIDs(snapshot.Sessions),
		usageSourceVersionIDs(snapshot.Versions))
	versionByID := make(map[string]usageSourceVersion, len(snapshot.Versions))
	for _, version := range snapshot.Versions {
		versionByID[version.SessionID] = version
		assert.NotEmpty(t, version.SyncMarker)
		assert.NotEmpty(t, version.TranscriptRevision)
	}
	assert.Equal(t, "false|0|7:session|7:model-x|0:|1|2|0|0|0|false|0|0:|0:|20:2026-08-10T12:00:00Z|2:e1;",
		versionByID["event"].UsageEventFingerprint)
	assert.Empty(t, versionByID["inside-message"].UsageEventFingerprint)

	// The returned value owns no live archive transaction.
	require.NoError(t, database.RenameSession(t.Context(), "inside-message", new("renamed")))
}

func TestCaptureUsageQueryRelaxedAndAllHistoryCandidates(t *testing.T) {
	t.Parallel()
	database := usageCandidateFixture(t)
	filter := UsageFilter{
		From: "2026-08-10", To: "2026-08-10", Timezone: "UTC",
	}

	relaxed, err := database.CaptureUsageQuery(
		t.Context(), filter, usageQueryKindActivity,
	)
	require.NoError(t, err)
	assert.Equal(t, []string{
		"blank-message", "event", "filtered-competitor", "inside-message",
		"model-filtered", "relaxed",
	}, usageQuerySessionIDs(relaxed.Sessions))

	allHistory, err := database.CaptureUsageQuery(
		t.Context(), UsageFilter{}, UsageQueryKindToken,
	)
	require.NoError(t, err)
	assert.Equal(t, []string{
		"all-empty", "blank-message", "event", "filtered-competitor",
		"inside-message", "model-filtered", "outside", "relaxed", "user-only",
	}, usageQuerySessionIDs(allHistory.Sessions))
	assert.Empty(t, allHistory.Intervals)
}

func TestUsageCandidateDiscoveryQueryPlans(t *testing.T) {
	database := usageCandidateFixture(t)
	bounds := usageBoundsForFilter(UsageFilter{
		From: "2026-08-10", To: "2026-08-10", Timezone: "UTC",
	})
	type rangeSearch struct {
		alias, index, bounds string
		covering             bool
	}

	for _, tc := range []struct {
		name     string
		kind     usageQueryKind
		searches []rangeSearch
	}{
		{"token", UsageQueryKindToken, []rangeSearch{
			{"m", "idx_messages_usage_timestamp", "(timestamp>? AND timestamp<?)", false},
			{"ue", "idx_usage_events_occurred_us", "(occurred_at_us>? AND occurred_at_us<?)", false},
			{"ue", "idx_usage_events_occurred_unparsed", "(occurred_at>? AND occurred_at<?)", false},
		}},
		{"activity", usageQueryKindActivity, []rangeSearch{
			{"m", "idx_messages_activity_timestamp", "(timestamp>? AND timestamp<?)", true},
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			query, args := usageCandidateDiscoverySQL(bounds, tc.kind)
			plan := explainUsageCandidatePlan(t, database, query, args)
			for _, search := range tc.searches {
				rangeIndex := slices.IndexFunc(plan, func(row usageCandidatePlanRow) bool {
					return strings.HasPrefix(row.detail, "SEARCH "+search.alias+" ") &&
						strings.Contains(row.detail, search.index) && strings.Contains(row.detail, search.bounds)
				})
				require.GreaterOrEqual(t, rangeIndex, 0, "missing bounded index seek %q: %+v", search.index, plan)
				if search.covering {
					assert.Contains(t, plan[rangeIndex].detail, "USING COVERING INDEX")
				}
				rangeParent := slices.IndexFunc(plan, func(row usageCandidatePlanRow) bool {
					return row.id == plan[rangeIndex].parent
				})
				require.GreaterOrEqual(t, rangeParent, 0, "missing range subtree: %+v", plan)
				distinctIndex := slices.IndexFunc(plan, func(row usageCandidatePlanRow) bool {
					return row.parent == plan[rangeParent].id && row.detail == "USE TEMP B-TREE FOR DISTINCT"
				})
				assert.GreaterOrEqual(t, distinctIndex, 0, "range rows must be deduplicated within the subtree: %+v", plan)
				sessionIndex := slices.IndexFunc(plan, func(row usageCandidatePlanRow) bool {
					return row.parent == plan[rangeParent].parent &&
						strings.HasPrefix(row.detail, "SEARCH s ") && strings.Contains(row.detail, "(id=?)")
				})
				require.GreaterOrEqual(t, sessionIndex, 0, "sessions must be reached by id outside the range subtree: %+v", plan)
			}
		})
	}
}

func TestUsageWindowsFollowCalendarIntervals(t *testing.T) {
	for _, tc := range []struct {
		zone, date, start, end string
	}{
		{"America/Santiago", "2026-09-05", "2026-09-05T04:00:00Z", "2026-09-06T04:00:00Z"},
		{"America/Santiago", "2026-09-06", "2026-09-06T04:00:00Z", "2026-09-07T03:00:00Z"},
		{"America/St_Johns", "2010-11-07", "2010-11-07T02:30:00Z", "2010-11-08T03:30:00Z"},
		{"Pacific/Apia", "2011-12-30", "2011-12-30T10:00:00Z", "2011-12-30T10:00:00Z"},
	} {
		t.Run(tc.zone+"/"+tc.date, func(t *testing.T) {
			f := UsageFilter{Timezone: tc.zone, From: tc.date, To: tc.date}
			start, err := time.Parse(time.RFC3339, tc.start)
			require.NoError(t, err)
			end, err := time.Parse(time.RFC3339, tc.end)
			require.NoError(t, err)
			assert.Equal(t, usageBounds{from: tc.start, to: tc.end}, exactUsageUTCWindow(f))
			padded := usageBounds{
				from: start.Add(-14 * time.Hour).Format(time.RFC3339),
				to:   end.Add(14*time.Hour - time.Nanosecond).Format(time.RFC3339Nano),
			}
			assert.Equal(t, padded, usageCandidateBoundsForFilter(f))

			f.To = ""
			assert.Equal(t, usageBounds{from: tc.start}, exactUsageUTCWindow(f))
			assert.Equal(t, usageBounds{from: padded.from}, usageCandidateBoundsForFilter(f))
			f.From, f.To = "", tc.date
			assert.Equal(t, usageBounds{to: tc.end}, exactUsageUTCWindow(f))
			assert.Equal(t, usageBounds{to: padded.to}, usageCandidateBoundsForFilter(f))
		})
	}
}

func TestUsageSnapshotAndCandidateMembershipAtMidnightGap(t *testing.T) {
	t.Parallel()
	database := testDB(t)
	f := UsageFilter{Timezone: "America/Santiago", From: "2026-09-06", To: "2026-09-06"}
	window, args := usageSnapshotWindowWhere(f)
	where, args := appendUsageColumnBounds(window, "u.ts", usageCandidateBoundsForFilter(f), args)
	// The last in-range instant is written at +14 to exercise candidate padding.
	query := `WITH u(ts, id) AS (VALUES
		('2026-09-06T03:59:59Z', 'before'),
		('2026-09-06T04:00:00Z', 'first'),
		('2026-09-07T16:59:59+14:00', 'last'),
		('2026-09-07T03:00:00Z', 'after')
	) SELECT id FROM u WHERE ` + where + " ORDER BY id"
	rows, err := database.Reader().Query(t.Context(), query, args...)
	require.NoError(t, err)
	defer rows.Close()
	var ids []string
	for rows.Next() {
		var id string
		require.NoError(t, rows.Scan(&id))
		ids = append(ids, id)
	}
	require.NoError(t, rows.Err())
	assert.Equal(t, []string{"first", "last"}, ids)
}

func TestUsageCandidateDiscoveryCoversOppositeDateLineOffsets(t *testing.T) {
	t.Parallel()
	database := testDB(t)
	started := "2026-08-08T23:00:00-12:00"
	coretest.InsertSession(t, database.DB, "date-line", "project", func(session *db.Session) {
		session.StartedAt = &started
	})
	require.NoError(t, database.InsertMessages(t.Context(), []db.Message{{
		SessionID: "date-line", Ordinal: 0, Role: "assistant",
		Timestamp: started, Model: "model",
		TokenUsage: json.RawMessage(`{"input_tokens":1}`),
	}}))
	snapshot, err := database.CaptureUsageQuery(t.Context(), UsageFilter{
		From: "2026-08-10", To: "2026-08-10", Timezone: "Pacific/Kiritimati",
	}, UsageQueryKindToken)
	require.NoError(t, err)
	assert.Equal(t, []string{"date-line"}, usageQuerySessionIDs(snapshot.Sessions))
}

func usageCandidateFixture(t *testing.T) *Usage {
	t.Helper()

	database := testDB(t)
	seedSession := func(
		id, project, started string, userMessages int, name string,
	) {
		t.Helper()
		coretest.InsertSession(t, database.DB, id, project, func(session *db.Session) {
			session.Machine = "machine-a"
			session.Agent = "claude"
			session.GitBranch = "main"
			session.StartedAt = &started
			session.UserMessageCount = userMessages
			session.SessionName = &name
		})
		_, err := database.Writer().Exec(t.Context(),
			`UPDATE sessions SET created_at = '2026-08-01T00:00:00.000Z' WHERE id = ?`, id)
		require.NoError(t, err)
	}
	tokenMessage := func(id, timestamp, model string) db.Message {
		return db.Message{
			SessionID: id, Ordinal: 0, Role: "assistant", Timestamp: timestamp,
			Model: model, TokenUsage: json.RawMessage(`{"input_tokens":1}`),
			Content: "answer", ContentLength: 6,
		}
	}

	seedSession("inside-message", "keep", "2026-08-01T00:00:00Z", 2, "Inside")
	coretest.InsertMessages(t, database.DB,
		tokenMessage("inside-message", "2026-08-10T10:00:00Z", "model-x"))
	seedSession("blank-message", "keep", "2026-08-10T09:00:00Z", 2, "Blank")
	coretest.InsertMessages(t, database.DB, tokenMessage("blank-message", "", "model-x"))
	seedSession("event", "keep", "2026-08-01T00:00:00Z", 2, "Event")
	require.NoError(t, database.ReplaceSessionUsageEvents(t.Context(), "event", []db.UsageEvent{{
		Source: "session", Model: "model-x", InputTokens: 1, OutputTokens: 2,
		OccurredAt: "2026-08-10T12:00:00Z", DedupKey: "e1",
	}}))
	seedSession("filtered-competitor", "drop", "2026-08-01T00:00:00Z", 2, "Drop")
	coretest.InsertMessages(t, database.DB,
		tokenMessage("filtered-competitor", "2026-08-10T11:00:00Z", "other-model"))
	seedSession("model-filtered", "keep", "2026-08-01T00:00:00Z", 2, "Model")
	coretest.InsertMessages(t, database.DB,
		tokenMessage("model-filtered", "2026-08-10T11:30:00Z", "other-model"))
	seedSession("outside", "keep", "2026-08-01T00:00:00Z", 2, "Outside")
	coretest.InsertMessages(t, database.DB,
		tokenMessage("outside", "2026-08-20T10:00:00Z", "model-x"))
	seedSession("relaxed", "keep", "2026-08-01T00:00:00Z", 2, "Relaxed")
	coretest.InsertMessages(t, database.DB, db.Message{
		SessionID: "relaxed", Ordinal: 0, Role: "assistant",
		Timestamp: "2026-08-10T13:00:00Z", Content: "answer", ContentLength: 6,
	})
	seedSession("user-only", "keep", "2026-08-10T08:00:00Z", 1, "User")
	coretest.InsertMessages(t, database.DB, db.Message{
		SessionID: "user-only", Ordinal: 0, Role: "user",
		Timestamp: "2026-08-10T08:00:00Z", Content: "question", ContentLength: 8,
	})
	seedSession("all-empty", "keep", "2026-08-10T07:00:00Z", 0, "Empty")
	seedSession("deleted", "keep", "2026-08-10T06:00:00Z", 2, "Deleted")
	coretest.InsertMessages(t, database.DB,
		tokenMessage("deleted", "2026-08-10T06:00:00Z", "model-x"))
	_, err := database.Writer().Exec(t.Context(),
		`UPDATE sessions SET deleted_at = '2026-08-10T14:00:00Z' WHERE id = 'deleted'`)
	require.NoError(t, err)

	require.NoError(t, database.InsertCursorUsageEvents(t.Context(), []db.CursorUsageEvent{{
		OccurredAt: "2026-08-10T15:00:00Z", Model: "cursor-model", DedupKey: "cursor-1",
	}}))
	return database
}

func usageQuerySessionIDs(sessions []UsageQuerySession) []string {
	ids := make([]string, len(sessions))
	for i, session := range sessions {
		ids[i] = session.ID
	}
	return ids
}

type usageCandidatePlanRow struct {
	id, parent int
	detail     string
}

func explainUsageCandidatePlan(
	t *testing.T, database *Usage, query string, args []any,
) []usageCandidatePlanRow {
	t.Helper()

	rows, err := database.Reader().Query(t.Context(), "EXPLAIN QUERY PLAN "+query, args...)
	require.NoError(t, err)
	defer rows.Close()
	var plan []usageCandidatePlanRow
	for rows.Next() {
		var row usageCandidatePlanRow
		var unused int
		require.NoError(t, rows.Scan(&row.id, &row.parent, &unused, &row.detail))
		plan = append(plan, row)
	}
	require.NoError(t, rows.Err())
	return plan
}
