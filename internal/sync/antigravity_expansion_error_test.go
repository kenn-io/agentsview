package sync

import (
	"bytes"
	"log"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parser/antigravity"
)

func TestAntigravityTitleRootsReportsExpansionError(t *testing.T) {
	root := t.TempDir()
	healthy := filepath.Join(root, "healthy")
	blocked := filepath.Join(root, "blocked")
	require.NoError(t, os.MkdirAll(filepath.Join(healthy, "conversations"), 0o700))
	require.NoError(t, os.Mkdir(blocked, 0o700))
	require.NoError(t, os.Chmod(blocked, 0))
	t.Cleanup(func() { _ = os.Chmod(blocked, 0o700) })
	_, err := antigravity.ExpandAntigravityRoot(root)
	if err == nil {
		t.Skip("filesystem does not enforce directory permissions")
	}
	var output bytes.Buffer
	previous := log.Writer()
	log.SetOutput(&output)
	t.Cleanup(func() { log.SetOutput(previous) })
	roots := antigravityTitleRoots(parser.AgentAntigravity, []string{root})
	assert.Contains(t, roots, healthy)
	assert.Contains(t, output.String(), blocked)
}
