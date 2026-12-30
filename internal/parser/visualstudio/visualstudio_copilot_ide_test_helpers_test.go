package visualstudio

import (
	"testing"

	"go.kenn.io/agentsview/internal/parser"
)

// parseVisualStudioCopilotTestConversation parses one Visual Studio Copilot
// conversation through the folded free function, replacing the removed
// package-level ParseVisualStudioCopilotConversation entrypoint.
func parseVisualStudioCopilotTestConversation(
	t *testing.T, tracePath, conversationID, project, machine string,
) (*parser.ParsedSession, []parser.ParsedMessage, error) {
	t.Helper()
	return parseVisualStudioCopilotConversation(
		t.Context(),
		tracePath, conversationID, project, machine,
	)
}

// parseVisualStudioCopilotTestSession reproduces the removed package-level
// ParseVisualStudioCopilotSession entrypoint. The path may be a real trace file
// or a <traceFile>#<conversationID> virtual path; a real trace file resolves to
// its first conversation.
func parseVisualStudioCopilotTestSession(
	t *testing.T, path, project, machine string,
) (*parser.ParsedSession, []parser.ParsedMessage, error) {
	t.Helper()
	if tracePath, conversationID, ok := parser.SplitVisualStudioCopilotVirtualPath(path); ok {
		return parseVisualStudioCopilotConversation(
			t.Context(),
			tracePath, conversationID, project, machine,
		)
	}
	if !parser.IsVisualStudioCopilotTraceFile(path) {
		return nil, nil, nil
	}
	ids, err := VisualStudioCopilotFileConversationIDs(path)
	if err != nil {
		return nil, nil, err
	}
	if len(ids) == 0 {
		return nil, nil, nil
	}
	return parseVisualStudioCopilotConversation(
		t.Context(), path, ids[0], project, machine)
}

// discoverVisualStudioCopilotTestSessions discovers Visual Studio Copilot
// session work items under root, replacing the removed
// DiscoverVisualStudioCopilotSessions.
func discoverVisualStudioCopilotTestSessions(
	t *testing.T, root string,
) []parser.DiscoveredFile {
	t.Helper()
	return discoverVisualStudioCopilotSessionFilesUnderRoot(root)
}

// findVisualStudioCopilotTestSourceFile resolves a raw Visual Studio Copilot
// conversation ID to a conversation-scoped virtual path, replacing the removed
// FindVisualStudioCopilotSourceFile.
func findVisualStudioCopilotTestSourceFile(
	t *testing.T, root, rawID string,
) string {
	t.Helper()
	return findVisualStudioCopilotSourceFile(root, rawID)
}
