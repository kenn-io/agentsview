//go:build chtest

package clickhouse

import (
	"fmt"
	"strings"
	"testing"
	"time"

	chdriver "github.com/ClickHouse/clickhouse-go/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/db"
)

// seedSessionModelScope writes three small sessions: s0 (project small,
// label pick) used the target model in a message and s1 (project big, label
// skip) only in a usage event; s2 (project big, label skip) never used it.
func seedSessionModelScope(t *testing.T) *Store {
	t.Helper()
	store := newFinalRowsStore(t)
	execPreparedUsage(t, store,
		`INSERT INTO sessions (id, project, machine, message_count, started_at, labels) VALUES
			('s0', 'small', 'host', 1, now(), ['pick']),
			('s1', 'big', 'host', 1, now(), ['skip']),
			('s2', 'big', 'host', 1, now(), ['skip'])`,
		`INSERT INTO messages (session_id, ordinal, role, model, push_version) VALUES
			('s0', 0, 'assistant', 'target', 1),
			('s1', 0, 'assistant', 'other', 1),
			('s2', 0, 'assistant', 'other', 1)`,
		`INSERT INTO usage_events (session_id, source, model, input_tokens, push_version) VALUES
			('s1', 'session', 'target', 1, 1)`,
	)
	return store
}

// listWithStatement lists sessions and returns their IDs and the statement
// that selected them.
func listWithStatement(t *testing.T, store *Store, f db.SessionFilter) (ids []string, statement string) {
	t.Helper()
	ctx := t.Context()
	comment := fmt.Sprintf("session-model-scope-%d", time.Now().UnixNano())
	page, err := store.ListSessions(chdriver.Context(ctx, chdriver.WithSettings(chdriver.Settings{"log_comment": comment})), f)
	require.NoError(t, err)
	for _, s := range page.Sessions {
		ids = append(ids, s.ID)
	}
	_, err = store.DB().ExecContext(ctx, "SYSTEM FLUSH LOGS query_log")
	require.NoError(t, err)
	require.NoError(t, store.DB().QueryRowContext(ctx, `SELECT argMax(query, event_time_microseconds) FROM system.query_log
		WHERE type = 'QueryFinish' AND log_comment = ? AND query LIKE '%model = ''target''%' AND query NOT LIKE 'SELECT DISTINCT session_id, model FROM%'`, comment).Scan(&statement))
	return ids, statement
}

// requireModelLookupsPresent checks that the query uses both model sources.
func requireModelLookupsPresent(t *testing.T, statement string) {
	t.Helper()
	assert.Equal(t, 1, strings.Count(statement, "FROM messages WHERE session_id IN ("), statement)
	assert.Equal(t, 1, strings.Count(statement, "FROM usage_events WHERE session_id IN ("), statement)
}

// requireModelLookupsScoped checks that both model lookups apply the requested
// candidate restriction before reading messages or usage events.
func requireModelLookupsScoped(t *testing.T, statement, candidatePredicate string) {
	t.Helper()
	for _, table := range []string{"messages", "usage_events"} {
		lookup := "FROM " + table + " WHERE session_id IN ("
		start := strings.Index(statement, lookup)
		require.NotEqual(t, -1, start, statement)
		rest := statement[start:]
		end := strings.Index(rest, " AND model = 'target'")
		require.NotEqual(t, -1, end, statement)
		candidate := rest[:end]
		assert.Contains(t, candidate, "FROM sessions cand WHERE", statement)
		assert.Contains(t, candidate, candidatePredicate, statement)
	}
}

// A model filter on the include_children tree path scopes the message and
// usage lookups to the sessions the tree selects.
func TestSessionModelFilterTreeScopesLookups(t *testing.T) {
	t.Parallel()
	store := seedSessionModelScope(t)
	ids, statement := listWithStatement(t, store, db.SessionFilter{Model: "target", Project: "small", IncludeChildren: true})
	assert.Equal(t, []string{"s0"}, ids)
	requireModelLookupsPresent(t, statement)
}

// A flat model filter narrowed only by a label scopes the lookups to the
// labeled sessions, and still matches a usage-event-only model.
func TestSessionModelFilterFlatLabelScopesLookups(t *testing.T) {
	t.Parallel()
	store := seedSessionModelScope(t)
	ids, statement := listWithStatement(t, store, db.SessionFilter{Model: "target", Labels: []string{"skip"}, IncludeChildren: true, Flat: true})
	assert.Equal(t, []string{"s1"}, ids)
	requireModelLookupsScoped(t, statement, "has(cand.labels, 'skip')")
}
