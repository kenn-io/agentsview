package pi_test

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/ingest"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parser/providers"
	"go.kenn.io/agentsview/internal/parser/sourceset"
	"go.kenn.io/agentsview/internal/signals"
)

func TestPiToolResultStatus(t *testing.T) {
	const session = `{"type":"session","version":3,"id":"status","cwd":"/project"}
{"type":"message","id":"a","message":{"role":"assistant","content":[{"type":"toolCall","id":"one","name":"bash","arguments":{}},{"type":"toolCall","id":"two","name":"bash","arguments":{}},{"type":"toolCall","id":"three","name":"bash","arguments":{}}]}}
{"type":"message","id":"b","parentId":"a","message":{"role":"toolResult","toolName":"bash","toolCallId":"one","isError":false,"content":[{"type":"text","text":"Manual: demo: command not found"}]}}
{"type":"message","id":"c","parentId":"b","message":{"role":"toolResult","toolName":"bash","toolCallId":"two","isError":true,"content":[{"type":"text","text":"unavailable"}]}}
{"type":"message","id":"d","parentId":"c","message":{"role":"toolResult","toolName":"bash","toolCallId":"three","content":"bash: demo: command not found"}}
`
	root := t.TempDir()
	path := filepath.Join(root, "status.jsonl")
	require.NoError(t, os.WriteFile(path, []byte(session), 0o600))
	agents := []parser.AgentType{
		parser.AgentPi, parser.AgentOMP, parser.AgentOMO,
		parser.AgentStepCode, parser.AgentDirectAPI, parser.AgentPrimeAgent,
	}
	assert.ElementsMatch(t, agents, db.ScopedDataVersionProviders(240, 241))
	for _, agent := range agents {
		t.Run(string(agent), func(t *testing.T) {
			provider, ok := providers.New(agent, parser.ProviderConfig{Roots: []string{root}, Machine: "local"})
			require.True(t, ok)
			ctx := parser.WithoutFilesystemProjectDiscovery(t.Context())
			outcome, err := provider.Parse(ctx, parser.ParseRequest{
				Source: parser.SourceRef{
					Provider: agent, Key: path, DisplayPath: path, FingerprintKey: path,
					Opaque: sourceset.JSONLSource{Root: root, Path: path},
				},
				Machine: "local",
			})
			require.NoError(t, err)
			require.Len(t, outcome.Results, 1)
			result := outcome.Results[0].Result
			assert.Equal(t, provider.Definition().IDPrefix+"status", result.Session.ID)
			assert.Equal(t, path, result.Session.File.Path)
			candidate, err := ingest.PrepareCandidate(ctx, result, ingest.ContentOptions{})
			require.NoError(t, err)
			prepared, err := ingest.FinalizeRows(ctx, candidate, ingest.ContentOptions{})
			require.NoError(t, err)
			rows := ingest.ExtractToolCallRows(prepared.Messages)
			require.Len(t, rows, 3)
			assert.Equal(t, "completed", rows[0].EventStatus)
			assert.False(t, signals.IsFailure(rows[0]))
			assert.Equal(t, "errored", rows[1].EventStatus)
			assert.True(t, signals.IsFailure(rows[1]))
			assert.Empty(t, rows[2].EventStatus)
			assert.True(t, signals.IsFailure(rows[2]))
		})
	}
}
