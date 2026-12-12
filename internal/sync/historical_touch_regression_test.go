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

// A first import or reparse of an old call finds whatever checkout sits at the
// path today. That says nothing about the checkout the call ran in, so the
// touch stays unproven; a call observed as it happens keeps its identity.
func TestHistoricalImportDoesNotProveTouchedCheckout(t *testing.T) {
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
	observe := func(timestamp string) []export.ProjectReference {
		msgs := []db.Message{{Timestamp: timestamp, ToolCalls: []db.ToolCall{
			{ToolName: "Edit", FilePath: filepath.Join(root, "local", "file")},
			{ToolName: "Edit", FilePath: filepath.Join(root, "remote", "file")},
		}}}
		require.NoError(t, e.observeRepositoryTouches(t.Context(), db.Session{ID: "s", Agent: "claude", Machine: "local", Cwd: root}, msgs))
		var refs []export.ProjectReference
		for _, call := range msgs[0].ToolCalls {
			require.Len(t, call.RepositoryTouches, 1)
			refs = append(refs, export.WithholdUnprovenTouchIdentities(call.RepositoryTouches)...)
		}
		return refs
	}

	historical := observe("2024-01-01T10:00:00Z")
	assert.Nil(t, historical[0].Identity, "a checkout found today does not identify the folder an old call touched")
	assert.Equal(t, export.ProjectResolutionUnknown, historical[0].Resolution)
	require.NotNil(t, historical[1].Identity)
	assert.Equal(t, "example.com/team/remote", historical[1].Identity.NormalizedRemote, "a supported remote stays")
	assert.Empty(t, historical[1].Identity.RootKey, "today's checkout root is not the root the call ran in")
	assert.Empty(t, historical[1].LocalAncestorRootKeys)

	live := observe(time.Now().UTC().Format(time.RFC3339Nano))
	require.NotNil(t, live[0].Identity)
	assert.NotEmpty(t, live[0].Identity.RootKey)
	require.NotNil(t, live[1].Identity)
	assert.NotEmpty(t, live[1].Identity.RootKey)
}
