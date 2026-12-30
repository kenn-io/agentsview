package syncfixture

import (
	"database/sql"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

func WriteDevinFixture(
	t *testing.T,
	root string,
	sessionID string,
	assistantReply string,
	createdAtSec int64,
	lastActivityAtSec int64,
) (string, string) {
	t.Helper()

	cliDir := filepath.Join(root, "cli")
	transcriptsDir := filepath.Join(cliDir, "transcripts")
	require.NoError(t, os.MkdirAll(transcriptsDir, 0o755))
	dbPath := filepath.Join(cliDir, "sessions.db")
	database, err := sql.Open("sqlite3", dbPath)
	require.NoError(t, err)
	_, err = database.ExecContext(t.Context(), `
		CREATE TABLE sessions (
			id TEXT PRIMARY KEY,
			title TEXT,
			working_directory TEXT,
			model TEXT,
			created_at INTEGER,
			last_activity_at INTEGER,
			main_chain_id INTEGER,
			hidden INTEGER NOT NULL DEFAULT 0
		);
	`)
	require.NoError(t, err)
	_, err = database.ExecContext(t.Context(),
		`INSERT INTO sessions
			(id, title, working_directory, model, created_at, last_activity_at, hidden)
		 VALUES (?, ?, ?, ?, ?, ?, 0)`,
		sessionID,
		"Devin fixture",
		"/Users/devbox/src/agentsview",
		"devin-1",
		createdAtSec,
		lastActivityAtSec,
	)
	require.NoError(t, err)
	require.NoError(t, database.Close())
	transcriptPath := filepath.Join(transcriptsDir, sessionID+".json")
	WriteDevinTranscript(t, transcriptPath, assistantReply)
	return dbPath, transcriptPath
}

func WriteDevinTranscript(
	t *testing.T,
	transcriptPath string,
	assistantReply string,
) {
	t.Helper()
	require.NoError(t, os.WriteFile(transcriptPath, []byte(`{
		"created_at":"2024-01-01T00:00:00Z",
		"updated_at":"2024-01-01T00:00:05Z",
		"agent":{"model_name":"devin-1"},
		"steps":[
			{
				"step_id":"step-user",
				"source":"user",
				"timestamp":"2024-01-01T00:00:01Z",
				"message":"Ship it"
			},
			{
				"step_id":"step-agent",
				"source":"agent",
				"timestamp":"2024-01-01T00:00:05Z",
				"message":"`+assistantReply+`"
			}
		]
	}`), 0o644))
}
