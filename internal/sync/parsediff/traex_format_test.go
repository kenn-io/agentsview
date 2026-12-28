package parsediff

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/parser"
)

func TestTraeXUsesIncrementalAppend(t *testing.T) {
	t.Parallel()
	assert.True(t, usesIncrementalAppend(string(parser.AgentTraeX)))
	assert.True(t, usesIncrementalAppend(string(parser.AgentCodex)))
	assert.False(t, usesIncrementalAppend(string(parser.AgentGemini)))
}

// TestParseDiffLiveMtimeTraeXUsesTranscriptStat pins TraeX to the same
// transcript-only live mtime Codex uses for the parse-diff raced guard.
func TestParseDiffLiveMtimeTraeXUsesTranscriptStat(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "rollout-2026-08-01T18-07-03-x.jsonl")
	require.NoError(t, os.WriteFile(path, []byte("{}\n"), 0o644))
	info, err := os.Stat(path)
	require.NoError(t, err)

	got, err := parseDiffLiveMtime(t.Context(), parser.AgentTraeX, path)
	require.NoError(t, err)
	assert.Equal(t, info.ModTime().UnixNano(), got)
}
