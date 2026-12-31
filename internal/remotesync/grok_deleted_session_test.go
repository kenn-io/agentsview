package remotesync

import (
	"database/sql"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/parser"
)

func TestRemoteGrokDeletedSessionRetiresJournal(t *testing.T) {
	remote := newMirrorTestRemote(t)
	remote.targets.Dirs = map[parser.AgentType][]string{parser.AgentGrok: {remote.dir}}
	project := "D%3A%5CRepos"
	index, err := sql.Open("sqlite3", filepath.Join(remote.dir, "session_search.sqlite"))
	require.NoError(t, err)
	_, err = index.ExecContext(t.Context(), `CREATE TABLE sessions (id TEXT, cwd TEXT); INSERT INTO sessions VALUES ('session-1', 'D%3A%5CRepos')`)
	require.NoError(t, err)
	require.NoError(t, index.Close())
	for _, id := range []string{"session-1", "session-2"} {
		dir := filepath.Join(remote.dir, project, id)
		require.NoError(t, os.MkdirAll(dir, 0o755))
		require.NoError(t, os.WriteFile(filepath.Join(dir, "summary.json"), []byte(`{"info":{"id":"`+id+`","cwd":"/workspace/project"},"created_at":"2026-07-02T15:11:00Z","updated_at":"2026-07-02T15:12:00Z"}`), 0o644))
		require.NoError(t, os.WriteFile(filepath.Join(dir, "chat_history.jsonl"), []byte(`{"type":"user","content":"archived `+id+`"}`+"\n"), 0o644))
	}
	database, host := newMirrorSync(t, remote, t.TempDir())
	first, err := host.Run(t.Context())
	require.NoError(t, err)
	require.Equal(t, 2, first.SessionsSynced)
	require.NoError(t, os.RemoveAll(filepath.Join(remote.dir, project, "session-1")))

	prepared, err := host.Prepare(t.Context())
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, prepared.Close()) })
	journalPath := mirrorJournalPath(MirrorDir(host.DataDir, host.Host))
	journal, err := loadMirrorChangeJournal(journalPath)
	require.NoError(t, err)
	require.False(t, journal.FullImport)
	deletedSummary, err := mirrorRelativeLocalChangePath(MirrorDir(host.DataDir, host.Host), remappedRemotePath(MirrorDir(host.DataDir, host.Host), filepath.Join(remote.dir, project, "session-1", "summary.json")))
	require.NoError(t, err)
	assert.Contains(t, journal.Entries, MirrorChangeEntry{Path: deletedSummary})
	stats, err := prepared.ImportActive(t.Context())
	require.NoError(t, err)
	assert.Zero(t, stats.Failed)
	assert.Equal(t, JournalRetired, stats.JournalOutcome)
	assert.NoFileExists(t, journalPath)
	for _, id := range []string{"session-1", "session-2"} {
		sessionID := "devbox~grok:" + id
		session, err := database.GetSession(t.Context(), sessionID)
		require.NoError(t, err)
		require.NotNil(t, session)
		assert.Nil(t, session.DeletedAt)
		messages, err := database.GetAllMessages(t.Context(), sessionID)
		require.NoError(t, err)
		require.Len(t, messages, 1)
		assert.Equal(t, "archived "+id, messages[0].Content)
	}
}
