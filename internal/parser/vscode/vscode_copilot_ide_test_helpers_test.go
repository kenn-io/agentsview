package vscode

import (
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/parser"
)

// newVSCodeCopilotTestProvider builds a concrete vscodeCopilotProvider for the
// given roots so package tests can exercise the folded parse, discovery, and
// source-lookup behavior directly through provider-owned methods.
func newVSCodeCopilotTestProvider(
	t *testing.T, roots ...string,
) *vscodeCopilotProvider {
	t.Helper()
	provider, ok := newTestProvider(parser.AgentVSCodeCopilot, parser.ProviderConfig{
		Roots:   roots,
		Machine: "local",
	})
	require.True(t, ok)
	p, ok := provider.(*vscodeCopilotProvider)
	require.True(t, ok)
	return p
}

// parseVSCodeCopilotTestSession parses a VSCode Copilot session file through
// the provider-owned parse method, replacing the removed package-level
// ParseVSCodeCopilotSession entrypoint.
func parseVSCodeCopilotTestSession(
	t *testing.T, path, project, machine string,
) (*parser.ParsedSession, []parser.ParsedMessage, error) {
	t.Helper()
	return newVSCodeCopilotTestProvider(t).parseSession(path, project, machine)
}

// discoverVSCodeCopilotTestSessions discovers VSCode Copilot session files
// under root through the provider source set, returning the legacy
// DiscoveredFile shape the tests assert against.
func discoverVSCodeCopilotTestSessions(
	t *testing.T, root string,
) []parser.DiscoveredFile {
	t.Helper()
	return newVSCodeCopilotTestProvider(t, root).sources.discoverSessionFiles(root)
}

// findVSCodeCopilotTestSourceFile resolves a raw VSCode Copilot session ID to a
// session file through the provider source set, replacing the removed
// FindVSCodeCopilotSourceFile.
func findVSCodeCopilotTestSourceFile(
	t *testing.T, root, rawID string,
) string {
	t.Helper()
	return newVSCodeCopilotTestProvider(t, root).sources.findSourceFile(root, rawID)
}
