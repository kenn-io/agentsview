// Package t3test builds synthetic T3 Code state databases for tests.
package t3test

import (
	"database/sql"
	"os"
	"path/filepath"
	"testing"

	_ "github.com/mattn/go-sqlite3"
	"github.com/stretchr/testify/require"
)

// Row is one provider-thread run in the synthetic database.
type Row struct {
	ThreadID   string
	Ordinal    int
	UpdatedAt  string
	NativeID   string
	NoNativeID bool
}

// Write creates `<home>/userdata/statev2.sqlite` holding rows and returns its path.
func Write(t testing.TB, home string, rows ...Row) string {
	t.Helper()
	path := filepath.Join(home, "userdata", "statev2.sqlite")
	require.NoError(t, mkdirAll(filepath.Dir(path)))
	db, err := sql.Open("sqlite3", path)
	require.NoError(t, err)
	defer db.Close()
	_, err = db.Exec(`CREATE TABLE orchestration_v2_projection_provider_threads (
		provider_thread_id TEXT PRIMARY KEY,
		thread_id TEXT NOT NULL,
		last_run_ordinal INTEGER NOT NULL,
		updated_at TEXT NOT NULL,
		payload_json TEXT NOT NULL
	);
	CREATE INDEX orchestration_v2_projection_provider_threads_thread_idx
		ON orchestration_v2_projection_provider_threads(thread_id)`)
	require.NoError(t, err)
	for i, r := range rows {
		payload := `{"nativeThreadRef":{"nativeId":"` + r.NativeID + `"}}`
		if r.NoNativeID {
			payload = `{}`
		}
		_, err = db.Exec(
			`INSERT INTO orchestration_v2_projection_provider_threads VALUES (?,?,?,?,?)`,
			"pt-"+string(rune('a'+i)), r.ThreadID, r.Ordinal, r.UpdatedAt, payload,
		)
		require.NoError(t, err)
	}
	return path
}

func mkdirAll(dir string) error { return os.MkdirAll(dir, 0o755) }
