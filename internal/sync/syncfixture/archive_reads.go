package syncfixture

import (
	"testing"

	"go.kenn.io/agentsview/internal/archivedb"

	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/parser"
)

func MessageContents(t *testing.T, database *archivedb.DB, id string) []string {
	t.Helper()
	messages, err := database.GetAllMessages(t.Context(), id)
	require.NoError(t, err)
	texts := make([]string, 0, len(messages))
	for _, m := range messages {
		texts = append(texts, m.Content)
	}
	return texts
}

// CodexParityTranscript is the deterministic dual-path fixture: a session
// meta, one token-counted turn with a secret-bearing output, a
// status-errored output, and a status-less content-failure output.
// WriteCodexParityRoot writes the dual-path fixture into a fresh codex
// session root and returns the root path.
func WriteCodexParityRoot(t *testing.T, uuid string) string {
	t.Helper()
	return WriteCodexTranscriptRoot(t, uuid, CodexParityTranscript(uuid))
}

func NewPiebaldProcessFixtureProvider(
	source parser.SourceRef,
	fingerprint parser.SourceFingerprint,
	outcome parser.ParseOutcome,
) *FixtureProvider {
	provider := NewFixtureProvider(source, fingerprint, outcome)
	provider.Def.Type = parser.AgentPiebald
	provider.Def.DisplayName = "Piebald"
	provider.Def.IDPrefix = "piebald:"
	return provider
}
