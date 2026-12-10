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
		ON orchestration_v2_projection_provider_threads(thread_id)`)
	require.NoError(tb, err)
	for i, r := range rows {
		id, err := json.Marshal(r.NativeID)
		require.NoError(tb, err)
		payload := `{"nativeThreadRef":{"nativeId":` + string(id) + `}}`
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
	}
	return path
}

// Walk is the multi-thread fixture for the service lookup test. Each Cases
// entry maps an input to the archived session ID it must open; "" means the
// input must not resolve.
type Walk struct {
	Cases []WalkCase
	// Archived lists the session IDs a test must seed for the cases to hit.
	Archived []string
}

// WalkCase is one lookup input and the session it opens.
type WalkCase struct{ Name, Input, Want string }

// WriteWalk sets T3CODE_HOME to home, writes the state database, and returns
// the cases.
func WriteWalk(tb testing.TB, home string) Walk {
	tb.Helper()
	tb.Setenv("T3CODE_HOME", home)
	const (
		thread    = "04d9fffc-1111-4222-8333-444455556666"
		native    = "ed025b1d-aaaa-4bbb-8ccc-ddddeeeeffff"
		delegated = "thread:delegated-task:command%3Amcp%3Aabc"
		resumed   = "9f3b1c2d-0000-4000-8000-000000000001"
	)
	Write(tb, home,
		Row{ThreadID: thread, Ordinal: 1, UpdatedAt: "2026-01-01", NativeID: native},
		Row{ThreadID: delegated, Ordinal: 1, UpdatedAt: "2026-01-02", NativeID: "older"},
		Row{ThreadID: delegated, Ordinal: 2, UpdatedAt: "2026-01-03", NativeID: resumed},
		Row{ThreadID: "unarchived", Ordinal: 1, UpdatedAt: "2026-01-01", NativeID: "never-synced"},
	)
	link := "https://app.t3.codes/threads/56b46e7a-0000-0000-0000-000000000000/"
	return Walk{
		Archived: []string{"antigravity-cli:" + native, "claude:" + resumed},
		Cases: []WalkCase{
			{"link", link + thread, "antigravity-cli:" + native},
			{"bare thread", thread, "antigravity-cli:" + native},
			{"resumed delegated", delegated, "claude:" + resumed},
			{"unarchived", "unarchived", ""},
			{"unknown", "unknown-thread", ""},
		},
	}
}
