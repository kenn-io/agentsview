package syncenv

import (
	"database/sql"
	"os"
	"path/filepath"
	"testing"

	_ "github.com/mattn/go-sqlite3"
	"github.com/stretchr/testify/require"
)

func CreateOpenClawSyncSQLiteFixture(
	t *testing.T, root, sessionID string,
) string {
	t.Helper()
	dbPath := filepath.Join(root, "main", "agent", "openclaw-agent.sqlite")
	require.NoError(t, os.MkdirAll(filepath.Dir(dbPath), 0o755))
	database, err := sql.Open("sqlite3", dbPath)
	require.NoError(t, err)
	_, err = database.ExecContext(t.Context(), `
		CREATE TABLE transcript_events (
			session_id TEXT NOT NULL,
			seq INTEGER NOT NULL,
			event_json TEXT NOT NULL,
			created_at INTEGER NOT NULL,
			PRIMARY KEY (session_id, seq)
		) STRICT;
	`)
	require.NoError(t, err)
	events := []string{
		`{"type":"session","version":3,"id":"` + sessionID + `","timestamp":"2026-09-22T10:00:00Z","cwd":"/workspace/project-a"}`,
		`{"type":"message","id":"m1","timestamp":"2026-09-22T10:00:01Z","message":{"role":"user","content":"hello","timestamp":"2026-09-22T10:00:01Z"}}`,
		`{"type":"message","id":"m2","timestamp":"2026-09-22T10:00:02Z","message":{"role":"assistant","content":[{"type":"text","text":"old response"}],"timestamp":"2026-09-22T10:00:02Z"}}`,
	}
	for seq, event := range events {
		_, err = database.ExecContext(t.Context(),
			`INSERT INTO transcript_events(session_id, seq, event_json, created_at) VALUES (?, ?, ?, ?)`,
			sessionID, seq, event, 1_700_000_000_000+seq,
		)
		require.NoError(t, err)
	}
	require.NoError(t, database.Close())
	return dbPath
}

func AddOpenClawSyncSQLiteSession(t *testing.T, dbPath, sessionID string) {
	t.Helper()
	database, err := sql.Open("sqlite3", dbPath)
	require.NoError(t, err)
	events := []string{
		`{"type":"session","version":3,"id":"` + sessionID + `","timestamp":"2026-09-22T10:00:00Z","cwd":"/workspace/project-a"}`,
		`{"type":"message","id":"m1","timestamp":"2026-09-22T10:00:01Z","message":{"role":"user","content":"hello","timestamp":"2026-09-22T10:00:01Z"}}`,
		`{"type":"message","id":"m2","timestamp":"2026-09-22T10:00:02Z","message":{"role":"assistant","content":[{"type":"text","text":"old response"}],"timestamp":"2026-09-22T10:00:02Z"}}`,
	}
	for seq, event := range events {
		_, err = database.ExecContext(t.Context(),
			`INSERT INTO transcript_events(session_id, seq, event_json, created_at) VALUES (?, ?, ?, ?)`,
			sessionID, seq, event, 1_700_000_000_000+seq,
		)
		require.NoError(t, err)
	}
	require.NoError(t, database.Close())
}
