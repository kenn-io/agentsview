// Package t3test builds synthetic T3 Code state databases for tests.
package t3test

import (
	"database/sql"
	"encoding/json/v2"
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
	Driver      string
	Attachments []string
	NoNativeID  bool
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
	CREATE TABLE orchestration_v2_projection_messages (thread_id TEXT, payload_json TEXT NOT NULL)`)
	require.NoError(tb, err)
	for i, r := range rows {
		id, err := json.Marshal(r.NativeID)
		require.NoError(tb, err)
		driver, err := json.Marshal(r.Driver)
		require.NoError(tb, err)
		payload := `{"nativeThreadRef":{"driver":` + string(driver) + `,"nativeId":` + string(id) + `}}`
		if r.NoNativeID {
			payload = `{}`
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
		attachments := make([]map[string]string, 0, len(r.Attachments))
		for _, id := range r.Attachments {
			attachments = append(attachments, map[string]string{"id": id})
		}
		message, err := json.Marshal(map[string]any{"attachments": attachments})
		require.NoError(tb, err)
		_, err = db.ExecContext(tb.Context(), `INSERT INTO orchestration_v2_projection_messages VALUES (?, ?)`, r.ThreadID, string(message))
		require.NoError(tb, err)
	}
	return path
}
