package commandcode

import (
	"fmt"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parsertest"
	"go.kenn.io/agentsview/internal/parsertest/testkit"
)

func TestCommandCodeProjectRootMemoRoute(t *testing.T) {
	root, cwd := parsertest.ProjectRootMemoProviderFixture(t)
	path := filepath.Join(root, "project", "command-session.jsonl")
	testkit.WriteSourceFile(t, path, fmt.Sprintf(
		`{"id":"m1","timestamp":"2026-06-01T10:00:00Z","sessionId":"command-session","role":"user","content":[{"type":"text","text":"Question"}],"metadata":{"cwd":%q}}
{"id":"m2","timestamp":"2026-06-01T10:00:03Z","sessionId":"command-session","role":"assistant","content":[{"type":"text","text":"Answer"}]}`,
		cwd,
	))
	provider, ok := newTestProvider(parser.AgentCommandCode, parser.ProviderConfig{Roots: []string{root}})
	require.True(t, ok)
	sources, err := provider.Discover(t.Context())
	require.NoError(t, err)
	require.Len(t, sources, 1)
	parsertest.AssertProjectRootMemoProviderRoute(t, provider, parser.ParseRequest{Source: sources[0]})
}
