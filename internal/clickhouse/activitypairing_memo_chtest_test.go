//go:build chtest

package clickhouse

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/activity"
	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/db"
)

// A day's report re-reads pairing inputs only for sessions a push changed,
// and matches a report built without the memo.
func TestActivityPairingMemoRereadsOnlyChangedSessions(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	store, syncer, local := newPushedStore(t)
	q, err := activity.ResolveQuery(activity.QueryInput{Preset: "day", Date: "2026-01-10", Timezone: "UTC"},
		time.Date(2030, 1, 1, 0, 0, 0, 0, time.UTC))
	require.NoError(t, err)
	filter := db.AnalyticsFilter{Timezone: "UTC", IncludeSubagents: true}
	// The push started a refresh. If it lands between the two reports
	// below, the second one correctly reads the new prepared rows.
	_, err = store.DB().ExecContext(ctx, "SYSTEM WAIT VIEW prepare_usage")
	require.NoError(t, err)
	first, err := store.GetActivityReport(ctx, filter, q)
	require.NoError(t, err)
	counts := func() [3]int64 {
		return [3]int64{store.activityInputQueries.Load(), store.activityUsageQueries.Load(), store.activitySessionQueries.Load()}
	}
	reads := counts()
	require.Equal(t, [3]int64{1, 1, 1}, reads)
	second, err := store.GetActivityReport(ctx, filter, q)
	require.NoError(t, err)
	require.Equal(t, reads, counts(), "an unchanged mirror is not read again")
	require.Equal(t, first.Totals, second.Totals)

	appendMessage(t, local, fixtureAlphaID, "one more turn", "2026-01-10T12:00:00.000Z")
	_, err = syncer.Push(ctx, false, nil)
	require.NoError(t, err)
	_, err = store.DB().ExecContext(ctx, "SYSTEM WAIT VIEW prepare_usage")
	require.NoError(t, err)
	third, err := store.GetActivityReport(ctx, filter, q)
	require.NoError(t, err)
	require.Equal(t, [3]int64{reads[0] + 1, reads[1] + 1, reads[2] + 1}, counts(),
		"the changed session, the usage rows, and the listing are read once")
	fresh, err := NewStoreFromDB(store.DB(), store.bulk).GetActivityReport(ctx, filter, q)
	require.NoError(t, err)
	fresh.ReportID, third.ReportID = "", ""
	require.Equal(t, fresh, third)
}

// Range-partitioned multi-slice pairing returns the exact same derived runs
// and message timestamps as a single-slice read, including for non-standard
// roles, unstamped messages, tool-event-only sessions, and empty sessions.
func TestActivityPairingMultiSliceParity(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	store := newClonedReadStore(t)

	const (
		nonStandardID = "zzz-pairing-nonstandard-role"
		eventsOnlyID  = "zzz-pairing-events-only"
		emptyID       = "zzz-pairing-empty"
	)
	_, err := store.DB().ExecContext(ctx, `INSERT INTO messages (session_id, ordinal, role, timestamp, model, push_version) VALUES
		(?, 0, 'user', '2026-01-10 10:00:00', '', 1),
		(?, 1, 'tool', '2026-01-10 10:01:00', '', 1),
		(?, 2, 'assistant', NULL, 'model-a', 1),
		(?, 3, 'assistant', '2026-01-10 10:02:00', 'model-a', 1)`,
		nonStandardID, nonStandardID, nonStandardID, nonStandardID)
	require.NoError(t, err)
	_, err = store.DB().ExecContext(ctx, `INSERT INTO tool_result_events (session_id, tool_call_message_ordinal, call_index, source, status, timestamp, push_version) VALUES
		(?, 1, 0, 'tool_execution', 'completed', '2026-01-10 10:00:10', 1),
		(?, 1, 1, 'tool_execution', 'errored', '2026-01-10 10:00:40', 1)`,
		eventsOnlyID, eventsOnlyID)
	require.NoError(t, err)

	ids := []string{fixtureBetaID, nonStandardID, fixtureAlphaID, eventsOnlyID, emptyID}
	versions := make(map[string]uint64, len(ids))
	for _, id := range ids {
		versions[id] = 1
	}

	single := NewStoreFromDB(store.DB(), store.bulk)
	single.applyTargetTuning(Target{ClickHouseTuning: config.ClickHouseTuning{ActivityPairingMaxSlices: new(1), ActivityPairingSliceSessions: new(1)}})
	want, err := single.activityReportDerived(ctx, ids, versions, 300)
	require.NoError(t, err)

	multi := NewStoreFromDB(store.DB(), store.bulk)
	multi.applyTargetTuning(Target{ClickHouseTuning: config.ClickHouseTuning{ActivityPairingMaxSlices: new(4), ActivityPairingSliceSessions: new(1)}})
	got, err := multi.activityReportDerived(ctx, ids, versions, 300)
	require.NoError(t, err)
	require.Equal(t, want, got)

	// Confirm the non-standard 'tool' role round-tripped through roleCode == 0
	// and the unstamped row did not disrupt pairing.
	inputs, err := multi.readActivitySessionInputs(ctx, []string{nonStandardID})
	require.NoError(t, err)
	msgs := inputs[nonStandardID].messages
	require.Len(t, msgs, 4)
	require.Equal(t, "tool", msgs[1].role.Value())
	require.False(t, msgs[2].stamped())
	require.Equal(t, "model-a", msgs[3].model.Value())
}
