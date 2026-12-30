package sourcefile

import (
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/dbtest"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/sync/sessionwrite"
)

// TestShouldSkipProviderSourceByDBIgnoresNonCodexFormat keeps the DB-aware
// skip scoped to the Codex format family.
func TestShouldSkipProviderSourceByDBIgnoresNonCodexFormat(t *testing.T) {
	t.Parallel()
	e := &Processor{Writer: &sessionwrite.Writer{}}
	assert.False(t, e.shouldSkipProviderSourceByDB(t.Context(),
		parser.DiscoveredFile{Agent: parser.AgentGemini, Path: "/tmp/x.jsonl"},
		parser.SourceFingerprint{},
		parser.ProviderSyncSemantics{},
	))
}

func TestShouldSkipProviderSourceByDBScopesCodexFormatAgent(t *testing.T) {
	t.Parallel()
	database := dbtest.OpenTestDB(t)
	path := filepath.Join(t.TempDir(), "rollout.jsonl")
	require.NoError(t, database.UpsertSession(t.Context(), db.Session{
		ID:        "codex:shared",
		Agent:     string(parser.AgentCodex),
		FilePath:  sessionwrite.StrPtr(path),
		FileSize:  sessionwrite.Int64Ptr(128),
		FileMtime: sessionwrite.Int64Ptr(456),
	}))
	require.NoError(t, database.SetSessionDataVersion(t.Context(),
		"codex:shared", db.CurrentDataVersion(),
	))

	e := &Processor{Writer: &sessionwrite.Writer{DB: database}}
	assert.False(t, e.shouldSkipProviderSourceByDB(t.Context(),
		parser.DiscoveredFile{Agent: parser.AgentTraeX, Path: path},
		parser.SourceFingerprint{Size: 128, MTimeNS: 456},
		parser.ProviderSyncSemantics{},
	), "Codex row must not satisfy TraeX database freshness")
}
