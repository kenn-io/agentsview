package postgres

import (
	"slices"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/ingest"
)

func TestNormalizeRetainedClaudeOutputTotalCountsEachResponseOnce(t *testing.T) {
	session := db.Session{Agent: "claude", TotalOutputTokens: 925, HasTotalOutputTokens: true}
	messages := []db.Message{
		{Ordinal: 0, Role: "user", Content: "hi"},
		// One split Claude response stored as two snapshots.
		{
			Ordinal: 1, Role: "assistant", Content: "part", HasOutputTokens: true,
			OutputTokens: 460, ClaudeMessageID: "msg-a", ClaudeRequestID: "req-1",
		},
		{
			Ordinal: 2, Role: "assistant", Content: "all", HasOutputTokens: true,
			OutputTokens: 465, ClaudeMessageID: "msg-a", ClaudeRequestID: "req-1",
		},
		// Output-only rows without usage details or a Claude response key
		// still contribute to the total.
		{
			Ordinal: 3, Role: "assistant", Content: "plain", HasOutputTokens: true,
			OutputTokens: 12,
		},
		{Ordinal: 4, Role: "assistant", Content: "no output"},
	}
	assert.True(t, normalizeRetainedClaudeOutputTotal(&session, messages))
	assert.Equal(t, 477, session.TotalOutputTokens)
	assert.True(t, session.HasTotalOutputTokens)

	other := db.Session{Agent: "codex", TotalOutputTokens: 100, HasTotalOutputTokens: true}
	assert.False(t, normalizeRetainedClaudeOutputTotal(&other, messages))
	assert.Equal(t, 100, other.TotalOutputTokens)
}

func TestRawTranscriptPrefixClaudeOutputCorrectionExtendsCorrectedCapture(t *testing.T) {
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
