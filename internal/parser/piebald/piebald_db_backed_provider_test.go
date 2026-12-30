package piebald

import (
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parsertest"
)

func TestPiebaldProviderSourceMethodsAndParse(t *testing.T) {
	t.Parallel()
	dbPath := newPiebaldTestDB(t)
	seedPiebaldProviderBasicChat(t, dbPath)
	root := filepath.Dir(dbPath)

	provider, ok := newTestProvider(parser.AgentPiebald, parser.ProviderConfig{
		Roots:   []string{root},
		Machine: "devbox",
	})
	require.True(t, ok)

	parsertest.AssertDBBackedWatchPlan(t, provider, root, PiebaldDBFilename)
	parsertest.AssertDBBackedDiscoverFindFingerprint(
		t, provider, root, dbPath, "42",
	)

	source, ok, err := provider.FindSource(t.Context(), parser.FindSourceRequest{
		FullSessionID: "host~piebald:42",
	})
	require.NoError(t, err)
	require.True(t, ok)
	forkSource, ok, err := provider.FindSource(t.Context(), parser.FindSourceRequest{
		RawSessionID: "42-7",
	})
	require.NoError(t, err)
	require.True(t, ok)
	assert.Equal(t, source.DisplayPath, forkSource.DisplayPath)

	outcome, err := provider.Parse(t.Context(), parser.ParseRequest{
		Source: source,
	})
	require.NoError(t, err)
	require.True(t, outcome.ResultSetComplete)
	require.True(t, outcome.ForceReplace)
	require.Len(t, outcome.Results, 1)
	result := outcome.Results[0]
	assert.Equal(t, parser.DataVersionCurrent, result.DataVersion)
	assert.Equal(t, "piebald:42", result.Result.Session.ID)
	assert.Equal(t, "devbox", result.Result.Session.Machine)
	assert.Len(t, result.Result.Messages, 2)
}

func seedPiebaldProviderBasicChat(t *testing.T, dbPath string) {
	t.Helper()
	execPiebaldTestSQL(t, dbPath,
		`INSERT INTO projects (id, directory, name) VALUES (1, '/repo/app', 'app')`)
	execPiebaldTestSQL(t, dbPath,
		`INSERT INTO chats
		 (id, title, created_at, updated_at, is_deleted, message_count, current_directory, branch_name, project_id)
		 VALUES (42, 'Fix bug', '2026-05-01T10:00:00Z', '2026-05-01T10:05:00Z', 0, 2, '/repo/app', 'main', 1)`)
	execPiebaldTestSQL(t, dbPath,
		`INSERT INTO messages
		 (id, parent_chat_id, role, model, created_at, updated_at, status)
		 VALUES (100, 42, 'user', '', '2026-05-01T10:00:01Z', '2026-05-01T10:00:01Z', 'completed')`)
	seedPiebaldTextPart(t, dbPath, 200, 100, 0, "Please fix this", false)
	execPiebaldTestSQL(t, dbPath,
		`INSERT INTO messages
		 (id, parent_chat_id, role, model, created_at, updated_at, status, finish_reason)
		 VALUES (101, 42, 'assistant', 'claude-test', '2026-05-01T10:00:02Z', '2026-05-01T10:00:03Z', 'completed', 'end_turn')`)
	seedPiebaldTextPart(t, dbPath, 201, 101, 0, "I fixed it", false)
}
