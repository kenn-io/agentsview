package sync

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/export"
)

// Ingesting a call reads whatever checkout sits at the path today. Nothing
// ties it to the checkout the call ran in, however recent the call is, so
// shared output keeps a local touch unknown and a remote touch's remote without its local keys.
func TestObservedTouchesStayUnknownInSharedOutput(t *testing.T) {
	database := openTestDB(t)
	root := t.TempDir()
	for name, remote := range map[string]string{"local": "", "remote": "https://example.com/team/remote.git"} {
		repo := filepath.Join(root, name)
		require.NoError(t, os.MkdirAll(filepath.Join(repo, ".git"), 0o755))
		if remote != "" {
			require.NoError(t, os.WriteFile(filepath.Join(repo, ".git", "config"), []byte("[remote \"origin\"]\nurl = "+remote+"\n"), 0o644))
		}
	}
	e := NewEngine(t.Context(), database, EngineConfig{Machine: "local"})
	t.Cleanup(e.Close)
	for _, timestamp := range []string{"2024-01-01T10:00:00Z", time.Now().UTC().Format(time.RFC3339Nano)} {
		msgs := []db.Message{{Timestamp: timestamp, ToolCalls: []db.ToolCall{
			{ToolName: "Edit", FilePath: filepath.Join(root, "local", "file")},
			{ToolName: "Edit", FilePath: filepath.Join(root, "remote", "file")},
		}}}
		require.NoError(t, e.observeRepositoryTouches(t.Context(), db.Session{ID: "s", Agent: "claude", Machine: "local", Cwd: root}, msgs))
		var refs []export.ProjectReference
		for _, call := range msgs[0].ToolCalls {
			require.Len(t, call.RepositoryTouches, 1)
			require.NotEmpty(t, call.RepositoryTouches[0].Identity.RootKey, "the archive keeps what it saw")
			refs = append(refs, export.WithholdLocalTouchEvidence(call.RepositoryTouches)...)
		}
		assert.Nil(t, refs[0].Identity, timestamp)
		assert.Equal(t, export.ProjectResolutionUnknown, refs[0].Resolution)
		require.NotNil(t, refs[1].Identity)
		assert.Equal(t, "example.com/team/remote", refs[1].Identity.NormalizedRemote)
		assert.Empty(t, refs[1].Identity.RootKey)
		assert.Empty(t, refs[1].LocalAncestorRootKeys)
	}
}
