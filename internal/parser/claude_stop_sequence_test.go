package parser

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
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
			writeSourceFile(t, path, prompt+reply(tc.model))

			results, _, err := claudeParseFile(t.Context(), path, "project", "local", claudeParseOptions{claudeCode: true})
			require.NoError(t, err)
			require.Len(t, results, 1)
			assert.Equal(t, tc.want, results[0].Session.TerminationStatus, "full parse")
			assert.Equal(t, "stop_sequence", results[0].Messages[1].StopReason, "stored stop reason")

			provider, ok := NewProvider(AgentClaude, ProviderConfig{Roots: []string{root}, Machine: "local"})
			require.True(t, ok)
			source, found, err := provider.FindSource(t.Context(), FindSourceRequest{RawSessionID: "stop"})
			require.NoError(t, err)
			require.True(t, found)
			info, err := os.Stat(path)
			require.NoError(t, err)
			outcome, status, err := provider.ParseIncremental(t.Context(), IncrementalRequest{
				Source: source, Fingerprint: SourceFingerprint{Key: path, Size: info.Size()},
				SessionID: "stop", Offset: int64(len(prompt)), StartOrdinal: 1,
				LastEntryUUID: "u1", StoredUserMessageCount: 1,
			})
			require.NoError(t, err)
			require.Equal(t, IncrementalApplied, status)
			require.NotNil(t, outcome.TerminationStatus, "incremental parse")
			assert.Equal(t, tc.want, *outcome.TerminationStatus, "incremental parse")
		})
	}

	// Only Claude Code was observed writing the "<synthetic>" notice. Other
	// producers of this transcript format keep the generic reading.
	path := filepath.Join(t.TempDir(), "project", "stop.jsonl")
	writeSourceFile(t, path, prompt+reply("<synthetic>"))
	for name, parse := range map[string]func(context.Context) ([]ParseResult, []string, error){
		"cowork": func(ctx context.Context) ([]ParseResult, []string, error) {
			return parseCoworkSession(ctx, path, "local")
		},
		"qoder": func(ctx context.Context) ([]ParseResult, []string, error) {
			return ParseQoderSessionWithExclusions(ctx, path, "project", "local")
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

// An append without an assistant message can't tell whether every tool call
// has finished, so it reports the status as unknown.
func TestClaudeAppendedToolResultTerminationIsUnknown(t *testing.T) {
	outcome := claudeAppendOutcome([]ParsedMessage{
		{Role: RoleUser, ToolResults: []ParsedToolResult{{ToolUseID: "toolu_1"}}},
	})

	require.NotNil(t, outcome.TerminationStatus)
	assert.Empty(t, *outcome.TerminationStatus)
}
