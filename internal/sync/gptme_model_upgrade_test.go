package sync

import (
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/archivedb"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/parser"
)

func TestGptmeUpgradeReparsesUnchangedSource(t *testing.T) {
	const name = "2026-10-19-upgrade"
	const sessionID = "gptme:" + name
	for _, tc := range []struct {
		name    string
		version int
		log     string
	}{
		{"model", 139, `{"role":"user","content":"hi","timestamp":"2026-10-19T10:00:00.000000"}
{"role":"assistant","content":"hello","timestamp":"2026-10-19T10:00:01.000000","metadata":{"model":"openrouter/z-ai/glm-5.3-flash@z-ai","usage":{"input_tokens":10,"output_tokens":2}}}
`},
		{"tool output", 243, `{"role":"user","content":"/shell ls"}
{"role":"system","content":"hello.py"}
`},
		{"timestamp", 261, `{"role":"user","content":"hi","timestamp":"2026-10-19T10:00:00"}
{"role":"assistant","content":"hello","timestamp":"2026-10-19T10:00:01"}
`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.version == 261 {
				local := time.Local                            //nolint:forbidigo // Old gptme timestamps are parsed as process-local wall time.
				t.Cleanup(func() { time.Local = local })       //nolint:forbidigo // Old gptme timestamps are parsed as process-local wall time.
				time.Local = time.FixedZone("UTC-4", -4*60*60) //nolint:forbidigo // Old gptme timestamps are parsed as process-local wall time.
			}
			content := []byte(tc.log)
			root := t.TempDir()
			path := filepath.Join(root, name, "conversation.jsonl")
			require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
			require.NoError(t, os.WriteFile(path, content, 0o600))
			infoBefore, err := os.Stat(path)
			require.NoError(t, err)
			archivePath := filepath.Join(t.TempDir(), "archive.db")
			database, err := archivedb.Wrap(db.Open(t.Context(), archivePath))
			require.NoError(t, err)
			config := EngineConfig{
				AgentDirs: map[parser.AgentType][]string{parser.AgentGptme: {root}},
				Machine:   "local",
			}
			engine := NewEngine(t.Context(), database, config)
			require.Equal(t, 1, engine.SyncAll(t.Context(), nil).Synced)
			before, err := database.GetSessionFull(t.Context(), sessionID)
			require.NoError(t, err)
			hashBefore, ok := database.GetSessionFileHash(t.Context(), sessionID)
			require.True(t, ok)
			require.NotEmpty(t, hashBefore)
			engine.Close()
			require.NoError(t, database.Close())

			conn, err := sql.Open("agentsview_archive_sqlite3", archivePath)
			require.NoError(t, err)
			switch tc.version {
			case 139:
				_, err = conn.ExecContext(t.Context(), "UPDATE messages SET model = ? WHERE session_id = ? AND role = 'assistant'", "openrouter/z-ai/glm-5.3-flash@z-ai", sessionID)
			case 243:
				_, err = conn.ExecContext(t.Context(), "DELETE FROM messages WHERE session_id = ? AND source_subtype = ?", sessionID, parser.SourceSubtypeToolResult)
				require.NoError(t, err)
				_, err = conn.ExecContext(t.Context(), "UPDATE sessions SET message_count = 1 WHERE id = ?", sessionID)
			case 261:
				// The old parser stored local wall times as UTC.
				_, err = conn.ExecContext(t.Context(), "UPDATE sessions SET started_at = ?, ended_at = ? WHERE id = ?", "2026-10-19T10:00:00Z", "2026-10-19T10:00:01Z", sessionID)
				require.NoError(t, err)
				_, err = conn.ExecContext(t.Context(), "UPDATE messages SET timestamp = CASE role WHEN 'user' THEN ? ELSE ? END WHERE session_id = ?", "2026-10-19T10:00:00Z", "2026-10-19T10:00:01Z", sessionID)
			}
			require.NoError(t, err)
			_, err = conn.ExecContext(t.Context(), "UPDATE sessions SET data_version = ? WHERE id = ?", tc.version, sessionID)
			require.NoError(t, err)
			_, err = conn.ExecContext(t.Context(), fmt.Sprintf("PRAGMA user_version = %d", tc.version))
			require.NoError(t, err)
			require.NoError(t, conn.Close())

			assert.Contains(t, db.ScopedDataVersionProviders(tc.version, tc.version+1), parser.AgentGptme,
				"the repair must reparse only gptme sources in place")
			reopened, err := archivedb.Wrap(db.Open(t.Context(), archivePath))
			require.NoError(t, err)
			defer func() { require.NoError(t, reopened.Close()) }()
			upgraded := NewEngine(t.Context(), reopened, config)
			defer upgraded.Close()

			require.Equal(t, 1, upgraded.SyncAll(t.Context(), nil).Synced,
				"the version bump must bypass freshness checks on unchanged sources")

			after, err := reopened.GetSessionFull(t.Context(), sessionID)
			require.NoError(t, err)
			assert.Equal(t, before.ID, after.ID)
			assert.Equal(t, before.FilePath, after.FilePath)
			hashAfter, ok := reopened.GetSessionFileHash(t.Context(), sessionID)
			require.True(t, ok)
			assert.Equal(t, hashBefore, hashAfter)
			messages, err := reopened.GetAllMessages(t.Context(), sessionID)
			require.NoError(t, err)
			require.Len(t, messages, 2)
			switch tc.version {
			case 139:
				assert.Equal(t, "openrouter/z-ai/glm-5.3-flash", messages[1].Model)
			case 243:
				assert.Equal(t, "hello.py", messages[1].Content)
			case 261:
				require.NotNil(t, after.StartedAt)
				require.NotNil(t, after.EndedAt)
				assert.Equal(t, "2026-10-19T14:00:00Z", *after.StartedAt)
				assert.Equal(t, "2026-10-19T14:00:01Z", *after.EndedAt)
				assert.Equal(t, "2026-10-19T14:00:00Z", messages[0].Timestamp)
				assert.Equal(t, "2026-10-19T14:00:01Z", messages[1].Timestamp)
			}

			assert.Equal(t, db.CurrentDataVersion(), reopened.GetSessionDataVersion(t.Context(), sessionID))
			page, err := reopened.ListSessions(t.Context(), db.SessionFilter{Limit: 10})
			require.NoError(t, err)
			assert.Len(t, page.Sessions, 1, "the upgrade must not create a duplicate session")
			infoAfter, err := os.Stat(path)
			require.NoError(t, err)
			assert.Equal(t, infoBefore.ModTime(), infoAfter.ModTime())
			unchanged, err := os.ReadFile(path)
			require.NoError(t, err)
			assert.Equal(t, content, unchanged)
		})
	}
}
