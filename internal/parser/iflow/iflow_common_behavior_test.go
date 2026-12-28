package iflow

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parser/sourceset"
	"go.kenn.io/agentsview/internal/parsertest"
)

func TestIflowRetainsDialogueProjection(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "session-dialogue.jsonl")
	body := `{"type":"assistant","uuid":"a","sessionId":"dialogue","timestamp":"2026-05-01T10:00:00Z","message":{"role":"assistant","content":` + parsertest.DialogueBlocks + `}}`
	require.NoError(t, os.WriteFile(path, []byte(body), 0o600))
	provider, ok := newTestProvider(parser.AgentIflow, parser.ProviderConfig{Roots: []string{root}, Machine: "local"})
	require.True(t, ok)
	outcome, err := provider.Parse(t.Context(), parser.ParseRequest{Source: parser.SourceRef{Provider: parser.AgentIflow, DisplayPath: path, Opaque: sourceset.JSONLSource{Root: root, Path: path}}})
	require.NoError(t, err)
	require.Len(t, outcome.Results, 1)
	require.Len(t, outcome.Results[0].Result.Messages, 1)
	parsertest.CheckDialogueText(t, outcome.Results[0].Result.Messages[0])
}
