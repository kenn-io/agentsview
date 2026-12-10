package dbtest

import (
	"database/sql"
	"testing"

	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/testutil"
)

// T3Delegate names one run a synthetic T3 Code parent thread delegated.
type T3Delegate struct {
	Driver, NativeID, Started string
}

// WriteT3Delegations writes a synthetic T3 state database at path in which
// the parent's native Claude thread delegated one thread per entry, keyed by
// T3 thread name.
func WriteT3Delegations(t *testing.T, path, parentNativeID string, children map[string]T3Delegate) {
	t.Helper()
	store, err := sql.Open("sqlite3", path)
	require.NoError(t, err)
	defer store.Close()
	_, err = store.ExecContext(t.Context(), testutil.T3StateSchema)
	require.NoError(t, err)
	_, err = store.ExecContext(t.Context(), `INSERT INTO orchestration_v2_projection_runs VALUES ('run', 'pt-parent')`)
	require.NoError(t, err)
	_, err = store.ExecContext(t.Context(), `
		INSERT INTO orchestration_v2_projection_provider_threads VALUES (
			'pt-parent', 'parent', json_object('nativeThreadRef', json_object('driver', 'claudeAgent', 'nativeId', ?)))`, parentNativeID)
	require.NoError(t, err)
	for thread, c := range children {
		started := c.Started
		if started == "" {
			started = "2026-01-01T00:00:00Z"
		}
		_, err = store.ExecContext(t.Context(),
			`INSERT INTO orchestration_v2_projection_subagents
				(subagent_id, run_id, child_thread_id, origin, started_at) VALUES (?, 'run', ?, 'app_owned', ?)`,
			"sub-"+thread, thread, started)
		require.NoError(t, err)
		_, err = store.ExecContext(t.Context(),
			`INSERT INTO orchestration_v2_projection_provider_threads VALUES (?, ?, json_object('nativeThreadRef', json_object('driver', ?, 'nativeId', ?)))`,
			"pt-"+thread, thread, c.Driver, c.NativeID)
		require.NoError(t, err)
	}
}
