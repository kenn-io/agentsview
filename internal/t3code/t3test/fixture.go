// Package t3test builds synthetic T3 Code state databases for tests.
package t3test

import (
	"database/sql"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	_ "github.com/mattn/go-sqlite3"
	"github.com/stretchr/testify/require"
)

// Row is one provider-thread run in the synthetic database.
type Row struct {
	ThreadID    string
	Ordinal     int
	NullOrdinal bool
	UpdatedAt   string
	NativeID    string
	NoNativeID  bool
	// Payload replaces the generated payload_json when set.
	Payload string
}

// Subagent is one subagent row; ChildThreadID is the thread T3 shows for it.
// Provider is the provider instance ID, which may differ from Driver.
type Subagent struct {
	ChildThreadID string
	Driver        string
	Provider      string
	Origin        string
	TaskID        string
	// Payload replaces the generated payload_json when set.
	Payload string
}

// Write creates `<home>/userdata/statev2.sqlite` holding rows and returns its path.
// The columns mirror T3's own: thread_id and last_run_ordinal are nullable.
func Write(tb testing.TB, home string, rows ...Row) string {
	tb.Helper()
	path := filepath.Join(home, "userdata", "statev2.sqlite")
	require.NoError(tb, os.MkdirAll(filepath.Dir(path), 0o755))
	db, err := sql.Open("sqlite3", path)
	require.NoError(tb, err)
	defer db.Close()
	_, err = db.ExecContext(tb.Context(), `CREATE TABLE orchestration_v2_projection_provider_threads (
		provider_thread_id TEXT PRIMARY KEY,
		thread_id TEXT,
		last_run_ordinal INTEGER,
		updated_at TEXT NOT NULL,
		payload_json TEXT NOT NULL
	);
	CREATE INDEX orchestration_v2_projection_provider_threads_thread_idx
		ON orchestration_v2_projection_provider_threads(thread_id);
	CREATE TABLE orchestration_v2_projection_subagents (
		subagent_id TEXT PRIMARY KEY,
		thread_id TEXT NOT NULL,
		provider TEXT NOT NULL,
		child_thread_id TEXT,
		origin TEXT NOT NULL,
		updated_at TEXT NOT NULL,
		payload_json TEXT NOT NULL
	);
	CREATE INDEX orchestration_v2_projection_subagents_child_thread_idx
		ON orchestration_v2_projection_subagents(child_thread_id)`)
	require.NoError(tb, err)
	for i, r := range rows {
		id, err := json.Marshal(r.NativeID)
		require.NoError(tb, err)
		payload := `{"nativeThreadRef":{"nativeId":` + string(id) + `}}`
		if r.NoNativeID {
			payload = `{}`
		}
		if r.Payload != "" {
			payload = r.Payload
		}
		var ordinal any = r.Ordinal
		if r.NullOrdinal {
			ordinal = nil
		}
		_, err = db.ExecContext(tb.Context(),
			`INSERT INTO orchestration_v2_projection_provider_threads VALUES (?,?,?,?,?)`,
			"pt-"+string(rune('a'+i)), r.ThreadID, ordinal, r.UpdatedAt, payload,
		)
		require.NoError(tb, err)
	}
	return path
}

// AddSubagents inserts subagent rows into the database Write created at path.
func AddSubagents(tb testing.TB, path string, subs ...Subagent) {
	tb.Helper()
	db, err := sql.Open("sqlite3", path)
	require.NoError(tb, err)
	defer db.Close()
	for i, s := range subs {
		if s.Provider == "" {
			s.Provider = s.Driver
		}
		payload := s.Payload
		if payload == "" {
			ref, err := json.Marshal(map[string]map[string]string{
				"nativeTaskRef": {"driver": s.Driver, "nativeId": s.TaskID},
			})
			require.NoError(tb, err)
			payload = string(ref)
		}
		_, err = db.ExecContext(tb.Context(),
			`INSERT INTO orchestration_v2_projection_subagents VALUES (?,?,?,?,?,?,?)`,
			"sub-"+string(rune('a'+i)), "parent-thread", s.Provider, s.ChildThreadID,
			s.Origin, "2026-01-01", payload,
		)
		require.NoError(tb, err)
	}
}
