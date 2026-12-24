package visualstudio

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parsertest"
)

func TestVisualStudioCopilotStreamsLargeArchives(t *testing.T) {
	const sessions = 130
	root := t.TempDir()
	path := filepath.Join(root, "20260714T120000_00000000_VSGitHubCopilot_traces.jsonl")
	var data strings.Builder
	for i := range sessions {
		id := fmt.Sprintf("00000000-0000-0000-0000-%012x", i)
		data.WriteString(vsCopilotTraceLineJSON(id, "chat", "1", "2", map[string]string{
			"gen_ai.operation.name": "chat",
		}))
		data.WriteByte('\n')
	}
	require.NoError(t, os.WriteFile(path, []byte(data.String()), 0o600))
	provider, ok := newTestProvider(parser.AgentVSCopilot, parser.ProviderConfig{Roots: []string{root}})
	require.True(t, ok)
	parsertest.CheckStreamsLargeArchive(t, provider, sessions, 0)
}

func TestVisualStudioCopilotReconciliationCacheAvoidsPerMemberRescans(t *testing.T) {
	const sessions = 300
	root := t.TempDir()
	path := filepath.Join(root, "20260714T120000_00000000_VSGitHubCopilot_traces.jsonl")
	var data strings.Builder
	for i := range sessions {
		id := fmt.Sprintf("00000000-0000-0000-0000-%012x", i)
		data.WriteString(vsCopilotTraceLineJSON(id, "chat", "1", "2", map[string]string{
			"gen_ai.operation.name": "chat",
		}))
		data.WriteByte('\n')
	}
	require.NoError(t, os.WriteFile(path, []byte(data.String()), 0o600))
	provider, ok := newTestProvider(parser.AgentVSCopilot, parser.ProviderConfig{Roots: []string{root}})
	require.True(t, ok)
	parsertest.CheckSharedContainerScannedOnce(t, provider, sessions)
}

func TestVisualStudioCopilotStoredSourceHintScopes(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	visualStudio, ok := newTestProvider(parser.AgentVSCopilot, parser.ProviderConfig{Roots: []string{root}})
	require.True(t, ok)
	visualStudioScopes := visualStudio.(parser.StoredSourceHintScopeProvider)
	conversationID := "4a8f63f6-7626-4416-a874-fc7bd2c3f005"
	container := filepath.Join(
		root, ".vs", "SampleApp", "copilot-chat", "thread", "sessions",
		conversationID,
	)
	assert.Equal(t, []parser.StoredSourceHintScope{{
		Path: container, IncludeVirtualMembers: true,
	}}, visualStudioScopes.StoredSourceHintScopes(parser.ChangedPathRequest{Path: container}))
	member := parser.VisualStudioCopilotVirtualPath(container, conversationID)
	assert.Equal(t, []parser.StoredSourceHintScope{{Path: member}},
		visualStudioScopes.StoredSourceHintScopes(parser.ChangedPathRequest{Path: member}))
}
