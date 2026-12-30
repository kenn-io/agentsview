package claude

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parsertest/testkit"
)

func TestClaudeProviderComputesMultiFileStatHash(t *testing.T) {
	t.Parallel()
	provider, ok := newTestProvider(parser.AgentClaude, parser.ProviderConfig{
		Machine: "local",
	})
	require.True(t, ok)
	hasher, ok := provider.(parser.MultiFileStatHasher)
	require.True(t, ok, "claude provider must implement MultiFileStatHasher")
	assert.Equal(t, parser.CapabilitySupported,
		provider.Capabilities().Source.MultiFileStatHash,
		"claude must declare MultiFileStatHash so the engine registers the hasher")

	path := filepath.Join(t.TempDir(), "session.jsonl")
	testkit.WriteStatDigestFile(t, path, "line one\n")

	first := hasher.ComputeMultiFileStatHash(path)
	info, err := os.Stat(path)
	require.NoError(t, err)
	if _, changeTimeOK := parser.CodexIndexChangeTime(path, info); !changeTimeOK {
		assert.Zero(t, first,
			"unavailable change-time must disable the stat digest")
		return
	}
	require.NotZero(t, first)
	assert.Equal(t, first, hasher.ComputeMultiFileStatHash(path),
		"digest must be stable while the transcript stat is unchanged")

	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o644)
	require.NoError(t, err)
	_, err = f.WriteString("line two\n")
	require.NoError(t, err)
	require.NoError(t, f.Close())
	assert.NotEqual(t, first, hasher.ComputeMultiFileStatHash(path),
		"an appended transcript must change the digest")
}
