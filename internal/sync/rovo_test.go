package sync

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/parser"
)

func writeRovoSession(t *testing.T, root, id, reply string) string {
	t.Helper()
	path := filepath.Join(root, id, "session_context.json")
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
	require.NoError(t, os.WriteFile(path, fmt.Appendf(nil,
		`{"id":%q,"timestamp":1796115600,"prompts":["hi"],"workspace_path":"/home/dev/app","message_history":[
			{"kind":"request","parts":[{"part_kind":"user-prompt","content":"hi","timestamp":"2026-12-01T09:00:00Z"}]},
			{"kind":"response","timestamp":"2026-12-01T09:00:05Z","parts":[{"part_kind":"text","content":%q}]}]}`,
		id, reply), 0o644))
	return path
}

// Rovo CLI copies a Rovo Dev session into its own folder under the same ID
// and leaves the original behind. The archive must keep one session that
// follows the Rovo CLI copy, whichever file changes later.
func TestRovoSyncFollowsSessionCopiedFromRovoDev(t *testing.T) {
	t.Parallel()
	base := t.TempDir()
	cli := filepath.Join(base, ".rovo", "sessions")
	legacy := filepath.Join(base, ".rovodev", "sessions")
	require.NoError(t, os.MkdirAll(cli, 0o755))
	const id = "11111111-2222-4333-8444-555555555555"
	legacyPath := writeRovoSession(t, legacy, id, "from rovo dev")
	database := openTestDB(t)
	engine := NewEngine(t.Context(), database, EngineConfig{
		AgentDirs: map[parser.AgentType][]string{parser.AgentRovo: {cli, legacy}},
		Machine:   "local", DisableSignalRecomputation: true,
	})
	t.Cleanup(engine.Close)

	assertArchived := func(path, reply string) {
		t.Helper()
		session, err := database.GetSessionFull(t.Context(), "rovo:"+id)
		require.NoError(t, err)
		require.NotNil(t, session)
		require.NotNil(t, session.FilePath)
		assert.Equal(t, path, *session.FilePath)
		messages, err := database.GetAllMessages(t.Context(), "rovo:"+id)
		require.NoError(t, err)
		require.Len(t, messages, 2)
		assert.Equal(t, reply, messages[1].Content)
	}

	engine.SyncAll(t.Context(), nil)
	assertArchived(legacyPath, "from rovo dev")

	cliPath := writeRovoSession(t, cli, id, "continued in rovo")
	engine.SyncPaths([]string{cliPath})
	assertArchived(cliPath, "continued in rovo")

	writeRovoSession(t, legacy, id, "a later write to the old copy")
	engine.SyncPaths([]string{legacyPath})
	engine.SyncAll(t.Context(), nil)
	assertArchived(cliPath, "continued in rovo")
}
