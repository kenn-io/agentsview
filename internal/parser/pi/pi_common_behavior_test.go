package pi

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parser/sourceset"
	"go.kenn.io/agentsview/internal/parsertest"
	"go.kenn.io/agentsview/internal/parsertest/testkit"
)

func TestInferPiSkillNameValidatesReadToolPaths(t *testing.T) {
	parsertest.CheckSkillReadPaths(t, func(ctx context.Context, input string) string {
		return inferPiSkillName(ctx, "read", input, "/work")
	})
}

func TestPiRetainsDialogueProjection(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "session-dialogue.jsonl")
	body := `{"type":"session","version":3,"id":"dialogue","timestamp":"2026-05-01T10:00:00Z"}
{"type":"message","id":"a","message":{"role":"assistant","content":[{"type":"text","text":"Literal [Read: quokka.txt] [Thinking] quotation"},{"type":"thinking","thinking":"reasoningneedle"},{"type":"toolCall","id":"call-a","name":"read","arguments":{"file_path":"quokka.txt"}}]}}`
	require.NoError(t, os.WriteFile(path, []byte(body), 0o600))
	provider, ok := newTestProvider(parser.AgentPi, parser.ProviderConfig{Roots: []string{root}, Machine: "local"})
	require.True(t, ok)
	outcome, err := provider.Parse(t.Context(), parser.ParseRequest{Source: parser.SourceRef{Provider: parser.AgentPi, DisplayPath: path, Opaque: sourceset.JSONLSource{Root: root, Path: path}}})
	require.NoError(t, err)
	require.Len(t, outcome.Results, 1)
	require.Len(t, outcome.Results[0].Result.Messages, 1)
	parsertest.CheckDialogueText(t, outcome.Results[0].Result.Messages[0])
}

func TestPiProviderDiscoversTranscriptInTauRoot(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	project := filepath.Join(root, "project")
	require.NoError(t, os.MkdirAll(project, 0o755))
	testkit.WriteSourceFile(t, filepath.Join(project, "pi-session.jsonl"),
		`{"type":"session","id":"pi-session","cwd":"/tmp/project"}`+"\n")

	provider, ok := newTestProvider(parser.AgentPi, parser.ProviderConfig{Roots: []string{root}})
	require.True(t, ok)
	sources, err := provider.Discover(t.Context())
	require.NoError(t, err)
	assert.Len(t, sources, 1)
}
