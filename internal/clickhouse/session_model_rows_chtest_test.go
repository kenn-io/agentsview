//go:build chtest

package clickhouse

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/db"
)

// A flat model filter narrowed only by a label still matches a model that
// only a usage event records.
func TestSessionModelFilterFlatLabelMatchesUsageEvent(t *testing.T) {
	t.Parallel()
	store := newFinalRowsStore(t)
	execPreparedUsage(t, store,
		`INSERT INTO sessions (id, project, machine, message_count, started_at, labels) VALUES
			('s1', 'big', 'host', 1, now(), ['skip']),
			('s2', 'big', 'host', 1, now(), ['skip'])`,
		`INSERT INTO messages (session_id, ordinal, role, model, push_version) VALUES
			('s1', 0, 'assistant', 'other', 1),
			('s2', 0, 'assistant', 'other', 1)`,
		`INSERT INTO usage_events (session_id, source, model, input_tokens, push_version) VALUES
			('s1', 'session', 'target', 1, 1)`,
	)
	page, err := store.ListSessions(t.Context(), db.SessionFilter{Model: "target", Labels: []string{"skip"}, IncludeChildren: true, Flat: true})
	require.NoError(t, err)
	var ids []string
	for _, s := range page.Sessions {
		ids = append(ids, s.ID)
	}
	assert.Equal(t, []string{"s1"}, ids)
}

// Model use is bounded to the requested dates; evidence with no timestamp
// takes its session's start.
func TestSessionModelFilterBoundsModelUseByDateRange(t *testing.T) {
	t.Parallel()
	store := newFinalRowsStore(t)
	execPreparedUsage(t, store,
		`INSERT INTO sessions (id, project, machine, message_count, started_at, ended_at) VALUES
			('recent', 'win', 'host', 2, '2026-05-01 09:00:00', '2026-05-20 09:00:00'),
			('old', 'win', 'host', 2, '2026-05-01 09:00:00', '2026-05-20 09:00:00'),
			('usage-old', 'win', 'host', 2, '2026-05-01 09:00:00', '2026-05-20 09:00:00'),
			('untimed-in', 'win', 'host', 1, '2026-05-16 09:00:00', '2026-05-20 09:00:00'),
			('untimed-out', 'win', 'host', 1, '2026-05-01 09:00:00', '2026-05-20 09:00:00'),
			('usage-untimed-in', 'win', 'host', 1, '2026-05-16 09:00:00', '2026-05-20 09:00:00'),
			('usage-untimed-out', 'win', 'host', 1, '2026-05-01 09:00:00', '2026-05-20 09:00:00')`,
		`INSERT INTO messages (session_id, ordinal, role, model, timestamp, push_version) VALUES
			('recent', 0, 'assistant', 'old-model', '2026-05-02 09:00:00', 1),
			('recent', 1, 'assistant', 'target', '2026-05-19 09:00:00', 1),
			('old', 0, 'assistant', 'target', '2026-05-02 09:00:00', 1),
			('old', 1, 'assistant', 'other', '2026-05-19 09:00:00', 1),
			('untimed-in', 0, 'assistant', 'target', NULL, 1),
			('untimed-out', 0, 'assistant', 'target', NULL, 1)`,
		`INSERT INTO usage_events (session_id, source, model, input_tokens, occurred_at, push_version) VALUES
			('usage-old', 'session', 'target', 1, '2026-05-02 09:00:00', 1),
			('usage-untimed-in', 'session', 'target', 1, NULL, 1),
			('usage-untimed-out', 'session', 'target', 1, NULL, 1)`,
	)
	ids := func(f db.SessionFilter) []string {
		f.Model, f.IncludeChildren, f.Flat = "target", true, true
		page, err := store.ListSessions(t.Context(), f)
		require.NoError(t, err)
		var out []string
		for _, s := range page.Sessions {
			out = append(out, s.ID)
		}
		return out
	}
	assert.ElementsMatch(t, []string{"recent", "untimed-in", "usage-untimed-in"},
		ids(db.SessionFilter{DateFrom: "2026-05-15"}))
	assert.ElementsMatch(t, []string{"recent", "untimed-in", "usage-untimed-in"},
		ids(db.SessionFilter{ActiveSince: "2026-05-15T00:00:00Z"}))
	assert.ElementsMatch(t, []string{"old", "usage-old", "untimed-out", "usage-untimed-out"},
		ids(db.SessionFilter{DateTo: "2026-05-10"}))
}
