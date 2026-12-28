package claude

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/parser"
)

func TestClaudePersistedToolResultUTF8(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	resultPath := filepath.Join(dir, "session", "tool-results", "large.txt")
	require.NoError(t, os.MkdirAll(filepath.Dir(resultPath), 0o755))
	prefix := strings.Repeat("a", parser.MaxPersistedToolResultSize-1)
	require.NoError(t, os.WriteFile(resultPath, []byte(prefix+"\u65e5"), 0o644))
	got, ok, err := ReadClaudePersistedToolResultContext(t.Context(), filepath.Join(dir, "session.jsonl"), resultPath)
	require.NoError(t, err)
	require.True(t, ok)
	assert.Equal(t, prefix+"\n\n[agentsview: persisted tool result truncated at 16 MiB]", got)
}
