package aider

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parsertest"
)

func TestAiderStreamsLargeArchives(t *testing.T) {
	const aiderSessions, aiderBatchSize = 5, 2
	root := t.TempDir()
	for i := range aiderSessions {
		dir := filepath.Join(root, fmt.Sprintf("project-%03d", i))
		require.NoError(t, os.MkdirAll(dir, 0o755))
		require.NoError(t, os.WriteFile(
			filepath.Join(dir, parser.AiderHistoryFile),
			[]byte("# aider chat started at 2026-07-14 12:00:00\n#### hello  \nworld\n"),
			0o600,
		))
	}
	provider, ok := newTestProvider(parser.AgentAider, parser.ProviderConfig{Roots: []string{root}})
	require.True(t, ok)
	parsertest.CheckStreamsLargeArchive(t, provider, aiderSessions, aiderBatchSize)
}
