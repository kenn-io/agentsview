package postgres

import (
	"slices"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/ingest"
)

func TestRawTranscriptPrefixClaudeOutputCorrectionExtendsCorrectedCapture(t *testing.T) {
	t.Parallel()
	corrected := ingest.PreparedSession{
		Session: db.Session{
			ID: "claude:split", Agent: "claude",
			TotalOutputTokens: 465, HasTotalOutputTokens: true,
		},
		Messages: []db.Message{
			{
				Ordinal: 0, Role: "assistant", Content: "part", HasOutputTokens: true,
				OutputTokens: 460, ClaudeMessageID: "msg-a", ClaudeRequestID: "req-1",
			},
			{
				Ordinal: 1, Role: "assistant", Content: "all", HasOutputTokens: true,
				OutputTokens: 465, ClaudeMessageID: "msg-a", ClaudeRequestID: "req-1",
			},
		},
	}
	old := corrected
	old.Session.TotalOutputTokens = 925

	matches, err := rawTranscriptPrefix(old, corrected)
	require.NoError(t, err)
	assert.True(t, matches, "a pre-fix capture extends the corrected capture")
	reverse, err := rawTranscriptPrefix(corrected, old)
	require.NoError(t, err)
	assert.False(t, reverse, "the corrected capture never extends the stale aggregate")

	conflict := corrected
	conflict.Session.TotalOutputTokens = 925
	conflict.Messages = slices.Clone(corrected.Messages)
	conflict.Messages[1].Content = "different reply"
	matches, err = rawTranscriptPrefix(conflict, corrected)
	require.NoError(t, err)
	assert.False(t, matches, "genuine message conflicts stay separate")
}
