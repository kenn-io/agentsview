package sync

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/parser"
)

func TestStoredMessageCountsAfterToolPairing(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		agent parser.AgentType
		id    string
		count int
	}{
		{parser.AgentCrush, "crush:session", 2},
		{parser.AgentDeepSeekHarness, "deepseek-harness:watch-id", 4},
	} {
		t.Run(string(tc.agent), func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			require.NoError(t, os.CopyFS(dir, os.DirFS(filepath.Join("..", "parser", "testdata", "data-version-corpus", string(tc.agent)))))
			database := openTestDB(t)
			engine := NewEngine(t.Context(), database, EngineConfig{AgentDirs: map[parser.AgentType][]string{tc.agent: {dir}}, Machine: "local"})
			t.Cleanup(engine.Close)
			engine.SyncAll(t.Context(), nil)
			session, err := database.GetSession(t.Context(), tc.id)
			require.NoError(t, err)
			require.NotNil(t, session)
			messages, err := database.GetAllMessages(t.Context(), tc.id)
			require.NoError(t, err)
			require.Len(t, messages, tc.count)
			assert.Equal(t, len(messages), session.MessageCount)
		})
	}
}
