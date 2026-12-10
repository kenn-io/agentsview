package dbtest

import (
	"database/sql"
	"testing"

	"github.com/stretchr/testify/require"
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
	_, err = store.ExecContext(t.Context(), `
		CREATE TABLE orchestration_v2_projection_subagents (
			subagent_id TEXT PRIMARY KEY, run_id TEXT, child_thread_id TEXT, origin TEXT NOT NULL, started_at TEXT);
		CREATE TABLE orchestration_v2_projection_runs (run_id TEXT PRIMARY KEY, provider_thread_id TEXT);
		CREATE TABLE orchestration_v2_projection_provider_threads (
			provider_thread_id TEXT PRIMARY KEY, thread_id TEXT, payload_json TEXT NOT NULL);
		INSERT INTO orchestration_v2_projection_runs VALUES ('run', 'pt-parent');
		INSERT INTO orchestration_v2_projection_provider_threads VALUES (
			'pt-parent', 'parent', '{"nativeThreadRef":{"driver":"claudeAgent","nativeId":"`+parentNativeID+`"}}')`)
	require.NoError(t, err)
	for thread, c := range children {
		started := c.Started
		if started == "" {
			started = "2026-01-01T00:00:00Z"
		}
		_, err = store.ExecContext(t.Context(),
			`INSERT INTO orchestration_v2_projection_subagents VALUES (?, 'run', ?, 'app_owned', ?)`,
			"sub-"+thread, thread, started)
		require.NoError(t, err)
		_, err = store.ExecContext(t.Context(),
			`INSERT INTO orchestration_v2_projection_provider_threads VALUES (?, ?, ?)`,
			"pt-"+thread, thread,
			`{"nativeThreadRef":{"driver":"`+c.Driver+`","nativeId":"`+c.NativeID+`"}}`)
		require.NoError(t, err)
	}
}
