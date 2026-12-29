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
	"go.kenn.io/agentsview/internal/sync/syncfixture"
)

func TestOmnigentContainerSkipCacheEntryFreshWithoutStoredRow(t *testing.T) {
	t.Parallel()
	database := dbtest.OpenTestDB(t)
	container := filepath.Join(t.TempDir(), "chat.db")
	memberPath := container + "#member"
	processor := &Processor{Writer: &sessionwrite.Writer{DB: database}}
	providerSemantics := parser.ProviderSyncSemantics{
		FingerprintHashInCacheKey:           true,
		FingerprintHashRequiredForFreshness: true,
	}

	containerFresh, containerHashVerified := processor.providerSkipCacheEntryFreshInDB(t.Context(),
		parser.DiscoveredFile{Path: container, Agent: parser.AgentOmnigent},
		parser.SourceRef{
			Provider: parser.AgentOmnigent, Key: container,
			DisplayPath: container, FingerprintKey: container,
		},
		parser.SourceFingerprint{Key: container, Hash: "container-hash"},
		providerSemantics,
	)
	memberFresh, _ := processor.providerSkipCacheEntryFreshInDB(t.Context(),
		parser.DiscoveredFile{Path: memberPath, Agent: parser.AgentOmnigent},
		parser.SourceRef{
			Provider: parser.AgentOmnigent, Key: memberPath,
			DisplayPath: memberPath, FingerprintKey: memberPath,
		},
		parser.SourceFingerprint{Key: memberPath, Hash: "member-hash"},
		providerSemantics,
	)

	assert.True(t, containerFresh,
		"a whole-container entry needs no stored physical-path row")
	assert.False(t, containerHashVerified,
		"container identity freshness never compares a stored row hash, "+
			"so it must not authorize a stat-digest stamp")
	assert.False(t, memberFresh,
		"a virtual member entry must still validate against its stored row")
}

func TestSyncSemanticsUnchangedResultPolicies(t *testing.T) {
	t.Parallel()
	database := dbtest.OpenTestDB(t)
	path := filepath.Join(t.TempDir(), "shared.db#member")
	size := int64(10)
	mtime := int64(5678)
	storedHash := "stored-hash"
	require.NoError(t, database.UpsertSession(t.Context(), db.Session{
		ID: "semantic:member", Agent: string(syncfixture.SemanticTestAgent),
		Machine: "devbox", FilePath: &path, FileSize: &size,
		FileMtime: &mtime, FileHash: &storedHash,
	}))
	require.NoError(t, database.SetSessionDataVersion(t.Context(),
		"semantic:member", db.CurrentDataVersion(),
	))
	result := syncfixture.FixtureResult(
		"semantic:member", syncfixture.SemanticTestAgent, "semantic-project", path,
		parser.SourceFingerprint{
			Key: path, Size: size, MTimeNS: mtime, Hash: "changed-hash",
		},
	)
	result.Session.File.Hash = "changed-hash"
	processor := &Processor{Writer: &sessionwrite.Writer{DB: database}}
	file := parser.DiscoveredFile{Agent: syncfixture.SemanticTestAgent, Path: path}

	mtimeOnly := processor.dropUnchangedSharedSQLiteResults(t.Context(),
		file, []parser.ParseResult{result}, parser.UnchangedResultMTime,
	)
	mtimeAndHash := processor.dropUnchangedSharedSQLiteResults(t.Context(),
		file, []parser.ParseResult{result},
		parser.UnchangedResultMTimeAndHash,
	)
	processor.ForceFullParse = true
	forced := processor.dropUnchangedSharedSQLiteResults(t.Context(),
		file, []parser.ParseResult{result}, parser.UnchangedResultMTime,
	)

	assert.Empty(t, mtimeOnly)
	require.Len(t, mtimeAndHash, 1)
	assert.Equal(t, "semantic:member", mtimeAndHash[0].Session.ID)
	require.Len(t, forced, 1)
	assert.Equal(t, "semantic:member", forced[0].Session.ID)
}
