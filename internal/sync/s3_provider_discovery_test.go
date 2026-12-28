package sync

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/sync/syncfixture"
)

func TestDiscoverProviderSourcesThreadsS3TranscriptMetadata(t *testing.T) {
	t.Parallel()
	const root = "s3://bucket/remote-box/raw/claude"
	const uri = root + "/proj/session.jsonl"
	e := NewEngine(t.Context(), openTestDB(t), EngineConfig{
		AgentDirs: map[parser.AgentType][]string{
			parser.AgentClaude: {root},
		},
		Machine: "central",
		ProviderFactories: []parser.ProviderFactory{
			syncfixture.S3ProviderFactory{URI: uri},
		},
		ProviderMigrationModes: map[parser.AgentType]parser.ProviderMigrationMode{
			parser.AgentClaude: parser.ProviderMigrationProviderAuthoritative,
		},
	})
	t.Cleanup(e.Close)

	files, failures, permDenials, discoveryErr := e.discoverProviderSources(t.Context(), nil, nil)
	require.NoError(t, discoveryErr)
	require.Empty(t, failures)
	require.Empty(t, permDenials)
	require.Len(t, files, 1)
	assert.Equal(t, int64(2048), files[0].TranscriptSize)
	assert.Equal(t, int64(1779012020000)*1_000_000, files[0].TranscriptMtime)
}
