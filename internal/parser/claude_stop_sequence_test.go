package parser

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/parsertest/testkit"
)

// Claude Code ends a run it can't continue with a message it writes itself.
// A real model's stop_sequence doesn't show that the turn is finished.
func TestClaudeStopSequenceTermination(t *testing.T) {
	prompt := `{"type":"user","uuid":"u1","timestamp":"2024-01-01T10:00:00Z","message":{"role":"user","content":"Summarize the open issues"}}` + "\n"
	reply := func(model string) string {
		return `{"type":"assistant","uuid":"a1","parentUuid":"u1","timestamp":"2024-01-01T10:00:02Z","message":{"id":"msg_a1","role":"assistant","model":"` + model + `","stop_reason":"stop_sequence","content":[{"type":"text","text":"Not logged in."}]}}` + "\n"
	}
	for _, tc := range []struct {
		model string
		want  TerminationStatus
	}{
		{"<synthetic>", TerminationAwaitingUser},
		{"claude-x", TerminationClean},
	} {
		t.Run(tc.model, func(t *testing.T) {
			root := t.TempDir()
			path := filepath.Join(root, "project", "stop.jsonl")
			testkit.WriteSourceFile(t, path, prompt+reply(tc.model))

			provider, ok := newTestProvider(AgentClaude, ProviderConfig{Roots: []string{root}, Machine: "local"})
			require.True(t, ok)
			source, found, err := provider.FindSource(t.Context(), FindSourceRequest{RawSessionID: "stop"})
			require.NoError(t, err)
			require.True(t, found)
			full, err := provider.Parse(t.Context(), ParseRequest{Source: source, Machine: "local"})
			require.NoError(t, err)
			require.Len(t, full.Results, 1)
			assert.Equal(t, tc.want, full.Results[0].Result.Session.TerminationStatus, "full parse")
			assert.Equal(t, "stop_sequence", full.Results[0].Result.Messages[1].StopReason, "stored stop reason")
		})
	}

	// Only Claude Code was observed writing the "<synthetic>" notice. Other
	// producers of this transcript format keep the generic reading.
	path := filepath.Join(t.TempDir(), "project", "stop.jsonl")
	testkit.WriteSourceFile(t, path, prompt+reply("<synthetic>"))
	for name, parse := range map[string]func(context.Context) ([]ParseResult, []string, error){
		"cowork": func(ctx context.Context) ([]ParseResult, []string, error) {
			return parseCoworkSession(ctx, path, "local")
		},
		"icodemate": func(ctx context.Context) ([]ParseResult, []string, error) {
			return parseIcodemateCLISession(ctx, path, "project", "local", nil)
		},
	} {
		t.Run(name, func(t *testing.T) {
			results, _, err := parse(t.Context())
			require.NoError(t, err)
			require.Len(t, results, 1)
			assert.Equal(t, TerminationClean, results[0].Session.TerminationStatus)
		})
	}
}
