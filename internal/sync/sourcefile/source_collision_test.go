package sourcefile

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/dbtest"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parser/providers"
)

// A result moved to a derived id keeps its retry flag, so an incomplete
// parse is not stamped current under the new id.
func TestSourceCollisionKeepsRetryFlag(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	chats := filepath.Join(root, "tmp", "hash", "chats")
	require.NoError(t, os.MkdirAll(chats, 0o755))
	owner := filepath.Join(chats, "session-2026-01-01T09-00-owner.json")
	other := filepath.Join(chats, "session-2026-01-01T10-00-other.json")
	for _, path := range []string{owner, other} {
		require.NoError(t, os.WriteFile(path, []byte("{}"), 0o644))
	}
	database := dbtest.OpenTestDB(t)
	const id = "gemini:shared"
	require.NoError(t, database.UpsertSession(t.Context(), db.Session{
		ID: id, Project: "p", Machine: "local", Agent: string(parser.AgentGemini), FilePath: &owner,
	}))
	provider, ok := providers.New(parser.AgentGemini, parser.ProviderConfig{Roots: []string{root}})
	require.True(t, ok)
	e := newTestProcessor(t, database, testConfig{
		AgentDirs: map[parser.AgentType][]string{parser.AgentGemini: {root}}, Machine: "local",
	})

	res := Result{
		Results: []parser.ParseResult{{Session: parser.ParsedSession{
			ID: id, Agent: parser.AgentGemini, File: parser.FileInfo{Path: other},
			ParentSessionID: "gemini:spawner", RelationshipType: parser.RelSubagent,
		}}},
		RetrySessionIDs: map[string]bool{id: true},
	}
	e.applyProviderFilePathPolicies(t.Context(), provider, parser.AgentGemini, other, &res, e.Writer.IDPrefix)

	require.Len(t, res.Results, 1)
	altID := parser.AltSessionID(id, other)
	assert.Equal(t, altID, res.Results[0].Session.ID)
	assert.True(t, res.NeedsRetryForSession(altID))
	// The derived session links to the session it shares an id with, even
	// when its parser recorded another parent.
	assert.Equal(t, id, res.Results[0].Session.ParentSessionID)
	assert.Equal(t, parser.RelContinuation, res.Results[0].Session.RelationshipType)
}

// A failed ownership lookup skips the source this pass so it retries, rather
// than treating the id as unowned.
func TestSourceCollisionLookupErrorSkipsSource(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	path := filepath.Join(root, "tmp", "hash", "chats", "session-2026-01-01T10-00-a.json")
	provider, ok := providers.New(parser.AgentGemini, parser.ProviderConfig{Roots: []string{root}})
	require.True(t, ok)
	e := newTestProcessor(t, dbtest.OpenTestDB(t), testConfig{
		AgentDirs: map[parser.AgentType][]string{parser.AgentGemini: {root}}, Machine: "local",
	})
	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	res := Result{Results: []parser.ParseResult{{Session: parser.ParsedSession{
		ID: "gemini:shared", Agent: parser.AgentGemini, File: parser.FileInfo{Path: path},
	}}}}
	e.applyProviderFilePathPolicies(ctx, provider, parser.AgentGemini, path, &res, e.Writer.IDPrefix)

	require.Error(t, res.Err)
	assert.Contains(t, res.Err.Error(), "session path records")
	assert.True(t, res.NoCacheSkip)
	assert.Empty(t, res.Results)
}
