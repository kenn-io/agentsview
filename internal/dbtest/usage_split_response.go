package dbtest

import (
	"encoding/json/jsontext"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/archivedb"
	"go.kenn.io/agentsview/internal/db"
)

// SplitResponseSessionID is the session SeedSplitResponseSession writes.
const SplitResponseSessionID = "split-response-session"

// SeedSplitResponseSession writes a session whose Claude response is split by
// a tool result. Both assistant rows repeat the response's cumulative output
// (460 then 465), while the stored session total counts the response once.
func SeedSplitResponseSession(tb testing.TB, local *archivedb.DB) {
	tb.Helper()
	started := "2026-12-01T09:00:00Z"
	at := "2026-12-01T09:01:00Z"
	_, err := local.WriteSessionBatchAtomic(tb.Context(), []db.SessionBatchWrite{{
		Session: db.Session{
			ID: SplitResponseSessionID, Project: "split-response", Machine: "local",
			Agent: "claude", StartedAt: &started, EndedAt: &at,
			MessageCount: 2, UserMessageCount: 0,
			TotalOutputTokens: 465, HasTotalOutputTokens: true,
		},
		DataVersion: db.CurrentDataVersion(),
		Messages: []db.Message{
			{
				SessionID: SplitResponseSessionID, Ordinal: 0, Role: "assistant",
				Timestamp: at, Model: "claude-opus-4-6",
				ClaudeMessageID: "msg-split", ClaudeRequestID: "req-1",
				HasOutputTokens: true, OutputTokens: 460,
				TokenUsage: jsontext.Value(`{"output_tokens":460}`),
			},
			{
				SessionID: SplitResponseSessionID, Ordinal: 1, Role: "assistant",
				Timestamp: at, Model: "claude-opus-4-6",
				ClaudeMessageID: "msg-split", ClaudeRequestID: "req-1",
				HasOutputTokens: true, OutputTokens: 465,
				TokenUsage: jsontext.Value(`{"output_tokens":465}`),
			},
		},
	}})
	require.NoError(tb, err, "seed split-response session")
}

// AssertSplitResponseSession checks that a store reports the split response's
// output once rather than subtracting a snapshot that is no longer in the
// stored total.
func AssertSplitResponseSession(t *testing.T, store archivedb.Store) {
	t.Helper()
	got, err := store.GetSessionUsage(t.Context(), SplitResponseSessionID, false)
	require.NoError(t, err)
	require.NotNil(t, got)
	assert.Equal(t, 465, got.TotalOutputTokens)
}
