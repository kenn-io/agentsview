package claude

import (
	"bytes"
	"context"
	"errors"
	"testing"

	_ "github.com/mattn/go-sqlite3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parsertest/testkit"
)

// Timestamp constants for test data.
const (
	tsZero   = "2024-01-01T00:00:00Z"
	tsZeroS1 = "2024-01-01T00:00:01Z"
	tsZeroS2 = "2024-01-01T00:00:02Z"
)

func assertLogEmpty(t *testing.T, buf *bytes.Buffer) {
	t.Helper()
	assert.Zero(t, buf.Len(), "expected no log output, got: %q", buf.String())
}

func parseClaudeTestFile(
	t *testing.T, name, content, project string,
) (parser.ParsedSession, []parser.ParsedMessage) {
	t.Helper()
	path := testkit.CreateFile(t, name, content)
	results, err := parseClaudeSession(
		path, project, "local",
	)
	require.NoError(t, err, "parseClaudeSession")
	require.NotEmpty(t, results, "parseClaudeSession returned no results")
	return results[0].Session, results[0].Messages
}

// parseClaudeSession parses a standalone Claude transcript through the Claude
// provider's upload entry point, honoring the explicit project. It is the
// test harness replacement for the former ParseClaudeSession free function,
// exercising the same provider-owned parse body that production uploads use.
func parseClaudeSession(
	path, project, machine string,
) ([]parser.ParseResult, error) {
	provider, ok := newTestProvider(parser.AgentClaude, parser.ProviderConfig{Machine: machine})
	if !ok {
		return nil, errors.New("claude provider unavailable")
	}
	uploader, ok := provider.(ClaudeUploadParser)
	if !ok {
		return nil, errors.New("claude provider does not support upload parsing")
	}
	return uploader.ParseUploadedTranscript(context.Background(), path, project, machine)
}
