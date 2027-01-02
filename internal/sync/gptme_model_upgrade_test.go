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
	"go.kenn.io/agentsview/internal/db/usagedb"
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
{"role":"assistant","content":"hello","timestamp":"2026-10-19T10:00:01","metadata":{"model":"gpt-5.4","usage":{"input_tokens":50,"output_tokens":100}}}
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
			if tc.version == 261 {
				seededMsgs, err := database.GetAllMessages(t.Context(), sessionID)
				require.NoError(t, err)
				require.Len(t, seededMsgs, 2)
				note := "keep upgraded pin"
				_, err = database.PinMessage(t.Context(), sessionID, seededMsgs[1].ID, &note)
				require.NoError(t, err)
			}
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

				livePins, err := reopened.ListPinnedMessages(t.Context(), sessionID, "")
				require.NoError(t, err)
				require.Len(t, livePins, 1, "unchanged v261->262 timestamp upgrade must preserve live pin in place")
				assert.Equal(t, 1, livePins[0].Ordinal)
				trashed, err := reopened.ListTrashedSessions(t.Context())
				require.NoError(t, err)
				assert.Empty(t, trashed, "unchanged v261->262 timestamp upgrade must not create a spurious Trash copy")
				daily, err := reopened.GetDailyUsage(t.Context(), usagedb.UsageFilter{
					From: "2026-10-19", To: "2026-10-19", Timezone: "UTC",
				})
				require.NoError(t, err)
				assert.Equal(t, 100, daily.Totals.OutputTokens)

				// Also verify ResyncAll on a v261 archive preserves the live pin and avoids Trash copies.
				_, err = reopened.Writer().Exec(t.Context(), "UPDATE messages SET timestamp = CASE role WHEN 'user' THEN ? ELSE ? END WHERE session_id = ?", "2026-10-19T10:00:00Z", "2026-10-19T10:00:01Z", sessionID)
				require.NoError(t, err)
				_, err = reopened.Writer().Exec(t.Context(), "UPDATE sessions SET data_version = 261 WHERE id = ?", sessionID)
				require.NoError(t, err)
				res := upgraded.ResyncAll(t.Context(), nil)
				require.Equal(t, 1, res.Synced)
				require.Empty(t, res.RebuildRefused)
				livePins, err = reopened.ListPinnedMessages(t.Context(), sessionID, "")
				require.NoError(t, err)
				require.Len(t, livePins, 1, "ResyncAll on unchanged v261 archive must preserve live pin")
				trashed, err = reopened.ListTrashedSessions(t.Context())
				require.NoError(t, err)
				assert.Empty(t, trashed, "ResyncAll on unchanged v261 archive must not create a spurious Trash copy")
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
