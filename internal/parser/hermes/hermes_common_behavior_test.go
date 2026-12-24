package hermes

import (
	"database/sql"
	"fmt"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parsertest"
)

func TestHermesStreamsLargeArchives(t *testing.T) {
	const sessions = 130
	root := t.TempDir()
	createHermesStateDB(t, root)
	db, err := sql.Open("sqlite3", filepath.Join(root, "state.db"))
	require.NoError(t, err)
	for i := 1; i < sessions; i++ {
		id := fmt.Sprintf("session-%03d", i)
		_, err = db.ExecContext(t.Context(), `INSERT INTO sessions
			(id, source, started_at, estimated_cost_usd, actual_cost_usd)
			VALUES (?, 'cli', ?, 0, 0)`, id, i)
		require.NoError(t, err)
		_, err = db.ExecContext(t.Context(), `INSERT INTO messages (session_id, role, content, timestamp)
			VALUES (?, 'user', 'hello', ?)`, id, i)
		require.NoError(t, err)
	}
	require.NoError(t, db.Close())
	provider, ok := newTestProvider(parser.AgentHermes, parser.ProviderConfig{Roots: []string{root}})
	require.True(t, ok)
	parsertest.CheckStreamsLargeArchive(t, provider, sessions, 0)
}
