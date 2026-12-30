package sourcefile

import (
	"os"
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

func TestVerifiedSourceGateLegacyClaudeRowMustEstablishFingerprint(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	path := filepath.Join(root, "legacy-session.jsonl")
	require.NoError(t, os.WriteFile(path, []byte("session\n"), 0o600))
	info, err := os.Stat(path)
	require.NoError(t, err)

	database := dbtest.OpenTestDB(t)
	fileSize := info.Size()
	fileMtime := info.ModTime().UnixNano()
	require.NoError(t, database.UpsertSession(t.Context(), db.Session{
		ID: "claude:legacy-session", Project: "project", Machine: "host",
		Agent: string(parser.AgentClaude), FilePath: &path,
		FileSize: &fileSize, FileMtime: &fileMtime,
	}))
	require.NoError(t, database.SetSessionDataVersion(t.Context(),
		"claude:legacy-session", db.CurrentDataVersion(),
	))

	provider := &syncfixture.VerifiedSourceCountingProvider{
		Def: parser.AgentDef{
			Type: parser.AgentClaude, DisplayName: "Claude",
			IDPrefix: "claude:", FileBased: true,
		},
		Caps: parser.Capabilities{
			Source: parser.SourceCapabilities{
				IncrementalAppend: parser.CapabilitySupported,
				VerifiedLocalStat: parser.CapabilitySupported,
			},
			Sync: parser.ProviderSyncSemantics{
				FingerprintHashInCacheKey:           true,
				FingerprintHashRequiredForFreshness: true,
			},
		},
		Root:    root,
		Sources: make(map[string]parser.SourceRef),
	}
	processor := newTestProcessor(t, database, testConfig{
		AgentDirs: map[parser.AgentType][]string{
			parser.AgentClaude: {root},
		},
		Machine:           "host",
		ProviderFactories: []parser.ProviderFactory{syncfixture.VerifiedSourceCountingFactory{Provider: provider}},
		ProviderMigrationModes: map[parser.AgentType]parser.ProviderMigrationMode{
			parser.AgentClaude: parser.ProviderMigrationProviderAuthoritative,
		},
	})
	source := parser.SourceRef{
		Provider: parser.AgentClaude, Key: path,
		DisplayPath: path, FingerprintKey: path,
		ProjectHint: "project",
	}
	res := processor.Process(t.Context(), parser.DiscoveredFile{
		Path: path, Agent: parser.AgentClaude,
		ProviderSource: &source, ProviderProcess: true,
	})

	require.ErrorContains(t, res.Err,
		"unexpected parse after seeding stored source state")
	assert.Equal(t, 1, provider.FingerprintCalls,
		"a legacy row without file_hash must not keep taking the stat-only skip")
	record, ok := processor.VerifiedSources[sessionwrite.VerifiedSourceKey{
		Agent: parser.AgentClaude, Path: path,
	}]
	require.True(t, ok)
	assert.False(t, record.trusted,
		"failed parsing must not promote source trust")
}
