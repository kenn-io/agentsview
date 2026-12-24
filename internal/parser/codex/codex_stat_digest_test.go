package codex

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parsertest/testkit"
)

func TestCodexProviderComputesMultiFileStatHash(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	provider := newCodexTestProvider(t, root)
	hasher, ok := any(provider).(parser.MultiFileStatHasher)
	require.True(t, ok, "codex provider must implement MultiFileStatHasher")
	assert.Equal(t, parser.CapabilitySupported,
		provider.Capabilities().Source.MultiFileStatHash,
		"codex must declare MultiFileStatHash so the engine registers the hasher")

	path := filepath.Join(root, "sessions", "rollout-2026-01-01.jsonl")
	testkit.WriteStatDigestFile(t, path, "{}\n")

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
		"digest must be stable while transcript and index stats are unchanged")

	// A session_index.jsonl change (e.g. a thread title rename) must break
	// the digest even when the transcript itself is untouched, so the warm
	// short-circuit can never mask an index-only metadata refresh.
	indexPath := filepath.Join(root, parser.CodexSessionIndexFilename)
	testkit.WriteStatDigestFile(t, indexPath, `{"id":"x","name":"Renamed"}`+"\n")
	withIndex := hasher.ComputeMultiFileStatHash(path)
	indexInfo, err := os.Stat(indexPath)
	require.NoError(t, err)
	if _, changeTimeOK := parser.CodexIndexChangeTime(
		indexPath, indexInfo,
	); !changeTimeOK {
		assert.Zero(t, withIndex,
			"an existing sidecar without change-time must disable the digest")
		return
	}
	assert.NotEqual(t, first, withIndex,
		"an appearing session index must change the digest")

	future := time.Now().Add(2 * time.Second)
	require.NoError(t, os.Chtimes(indexPath, future, future))
	assert.NotEqual(t, withIndex, hasher.ComputeMultiFileStatHash(path),
		"an index mtime change must change the digest")
}
