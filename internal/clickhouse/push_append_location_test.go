package clickhouse

import (
	"testing"

	"github.com/stretchr/testify/assert"

	"go.kenn.io/agentsview/internal/db"
)

func TestMessageFingerprintRowLocation(t *testing.T) {
	plain := db.Message{SessionID: "s", Ordinal: 1, Role: "assistant", Content: "reply"}
	// A message without a location hashes the row it had before the columns
	// existed: every earlier column, then the push version.
	legacy := []any{
		plain.ID, plain.SessionID, int64(plain.Ordinal), plain.Role, plain.Content, plain.ThinkingText, (*string)(nil),
		timeValue(plain.Timestamp), plain.HasThinking, plain.HasToolUse, int64(plain.ContentLength),
		plain.IsSystem, plain.Model, plain.ReasoningEffort, string(plain.TokenUsage),
		int64(plain.ContextTokens), int64(plain.OutputTokens), plain.ProviderID,
		plain.HasContextTokens, plain.HasOutputTokens, plain.ClaudeMessageID, plain.ClaudeRequestID,
		plain.SourceType, plain.SourceSubtype, plain.PromptSource, plain.SourceUUID, plain.SourceParentUUID,
		plain.IsSidechain, plain.IsCompactBoundary,
		uint64(0),
	}
	assert.Equal(t, legacy, messageFingerprintRow(plain))

	located := plain
	located.Cwd, located.GitBranch = "/work/app", "main"
	assert.Equal(t, messageRow(located, 0), messageFingerprintRow(located))
	assert.NotEqual(t, messageFingerprintRow(plain), messageFingerprintRow(located))
}
