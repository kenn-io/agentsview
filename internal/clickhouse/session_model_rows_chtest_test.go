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
