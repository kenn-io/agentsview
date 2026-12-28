package parsediff

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/dbtest"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/sync"
	"go.kenn.io/agentsview/internal/sync/syncfixture"
)

func TestParseDiffDiscoversProviderSources(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	sourcePath := filepath.Join(root, "provider-only.jsonl")
	require.NoError(t, os.WriteFile(sourcePath, []byte("{}\n"), 0o644))
	info, err := os.Stat(sourcePath)
	require.NoError(t, err)

	provider := syncfixture.SingleSourceProvider{
		SourcePath: sourcePath,
		Mtime:      info.ModTime(),
		Size:       info.Size(),
	}
	engine := sync.NewDiffEngine(t.Context(), dbtest.OpenTestDB(t), sync.EngineConfig{
		AgentDirs: map[parser.AgentType][]string{
			parser.AgentClaude: {root},
		},
		Machine: "devbox",
		ProviderFactories: []parser.ProviderFactory{
			syncfixture.SingleSourceFactory{Provider: provider},
		},
		ProviderMigrationModes: map[parser.AgentType]parser.ProviderMigrationMode{
			parser.AgentClaude: parser.ProviderMigrationProviderAuthoritative,
		},
	})

	report, err := Run(t.Context(), engine, Options{
		Agents: []parser.AgentType{parser.AgentClaude},
	})

	require.NoError(t, err)
	require.NotNil(t, report)
	assert.Equal(t, 1, report.FilesExamined)
	assert.Equal(t, Totals{NewOnDisk: 1, Examined: 0}, report.Totals)
	if assert.Len(t, report.Sessions, 1) {
		assert.Equal(t, DiffNewOnDisk, report.Sessions[0].Class)
		assert.Equal(t, "provider-discovered", report.Sessions[0].SessionID)
		assert.Equal(t, sourcePath, report.Sessions[0].FilePath)
	}
}

func TestParseDiffSupportedAgentsAreDiscoverable(t *testing.T) {
	t.Parallel()
	engine := sync.NewDiffEngine(t.Context(), dbtest.OpenTestDB(t), sync.EngineConfig{})
	for _, agent := range []parser.AgentType{
		parser.AgentGptme,
		parser.AgentPi,
		parser.AgentOMP,
		parser.AgentWorkBuddy,
		parser.AgentCortex,
		parser.AgentKimi,
		parser.AgentQwenPaw,
		parser.AgentOpenHands,
		parser.AgentCursor,
		parser.AgentDevin,
		parser.AgentVibe,
		parser.AgentClaude,
		parser.AgentCowork,
		parser.AgentHermes,
		// DB-backed provider-authoritative agents: discoverable through
		// their providers even though FileBased is false.
		parser.AgentForge,
		parser.AgentPiebald,
		parser.AgentWarp,
	} {
		def, ok := parser.AgentByType(agent)
		require.True(t, ok, "agent %s", agent)
		assert.True(t, differOf(t, engine).parseDiffAgentDiscoverable(def),
			"parse-diff engine must include %s", agent)
	}
}

// TestParseDiffDBBackedAgentsAreDiscoverable pins the specific contract this
// change adds: the DB-backed provider-authoritative agents are FileBased=false
// yet still admitted by the parse-diff discoverability gate, because the gate
// keys on the provider factory, not FileBased.
func TestParseDiffDBBackedAgentsAreDiscoverable(t *testing.T) {
	t.Parallel()
	engine := sync.NewDiffEngine(t.Context(), dbtest.OpenTestDB(t), sync.EngineConfig{})
	for _, agent := range []parser.AgentType{
		parser.AgentForge,
		parser.AgentDevin,
		parser.AgentPiebald,
		parser.AgentWarp,
	} {
		def, ok := parser.AgentByType(agent)
		require.True(t, ok, "agent %s", agent)
		assert.False(t, def.FileBased,
			"%s is expected to be DB-backed (FileBased=false)", agent)
		assert.True(t, differOf(t, engine).parseDiffAgentDiscoverable(def),
			"DB-backed %s must be discoverable by parse-diff", agent)
	}

	// Import-only agents are still rejected: they are not
	// provider-authoritative and have no source to re-parse.
	for _, agent := range []parser.AgentType{
		parser.AgentClaudeAI,
		parser.AgentChatGPT,
	} {
		def, ok := parser.AgentByType(agent)
		require.True(t, ok, "agent %s", agent)
		assert.False(t, differOf(t, engine).parseDiffAgentDiscoverable(def),
			"import-only %s must not be discoverable by parse-diff", agent)
	}
}

func TestParseDiffProviderSourcesThreadsS3Metadata(t *testing.T) {
	t.Parallel()
	const uri = "s3://bucket/host/raw/claude/proj/session.jsonl"
	engine := sync.NewDiffEngine(t.Context(), dbtest.OpenTestDB(t), sync.EngineConfig{
		AgentDirs: map[parser.AgentType][]string{
			parser.AgentClaude: {"s3://bucket/host/raw/claude"},
		},
		Machine: "devbox",
		ProviderFactories: []parser.ProviderFactory{
			syncfixture.S3ProviderFactory{URI: uri},
		},
		ProviderMigrationModes: map[parser.AgentType]parser.ProviderMigrationMode{
			parser.AgentClaude: parser.ProviderMigrationProviderAuthoritative,
		},
	})

	files, err := differOf(t, engine).parseDiffProviderSources(t.Context(), parser.AgentClaude)
	require.NoError(t, err)
	require.Len(t, files, 1)

	// The S3 discovery metadata must be threaded onto the DiscoveredFile so
	// parse-diff ordering uses the real mtime instead of a zero value (which
	// would treat the S3 session as oldest and skew --limit selection).
	f := files[0]
	assert.Equal(t, uri, f.Path)
	assert.Equal(t, "remote-box", f.Machine)
	assert.Equal(t, int64(4096), f.SourceSize)
	assert.Equal(t, int64(1779012030000)*1_000_000, f.SourceMtime)
	assert.Equal(t, "s3-fingerprint", f.SourceFingerprint)
	assert.Equal(t, int64(2048), f.TranscriptSize)
	assert.Equal(t, int64(1779012020000)*1_000_000, f.TranscriptMtime)
	assert.Equal(t, "myproj", f.Project)
}

func TestParseDiffSourceReliableForRacedDevinVirtualPath(t *testing.T) {
	t.Parallel()
	engine := sync.NewDiffEngine(t.Context(), dbtest.OpenTestDB(t), sync.EngineConfig{})
	assert.False(
		t,
		differOf(t, engine).parseDiffSourceReliableForRaced(
			parser.AgentDevin,
			filepath.Join("/tmp", "devin", "cli", "sessions.db")+"#session-001",
		),
	)
}
