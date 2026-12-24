package db

import (
	"encoding/json/jsontext"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestGetSessionUsageSplitResponseTotal checks the stored session total
// alongside the same two cumulative snapshots. New parses store the response
// once; pre-285 sessions still need the duplicate snapshot removed on read.
func TestGetSessionUsageSplitResponseTotal(t *testing.T) {
	for _, tc := range []struct {
		name        string
		dataVersion int
		stored      int
	}{
		{name: "normalized session", dataVersion: ClaudeSplitResponseDataVersion, stored: 465},
		{name: "pre-dedup session", dataVersion: ClaudeSplitResponseDataVersion - 1, stored: 925},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := testDB(t)
			ctx := t.Context()
			insertSession(t, d, "claude:split", "proj", func(s *Session) {
				s.Agent = "claude-code"
				s.TotalOutputTokens = tc.stored
				s.HasTotalOutputTokens = true
			})
			require.NoError(t, d.SetSessionDataVersion(ctx, "claude:split", tc.dataVersion))
			insertMessages(t, d,
				Message{
					SessionID: "claude:split", Ordinal: 0, Role: "assistant",
					Model:           "claude-opus-4-6",
					HasOutputTokens: true, OutputTokens: 460,
					ClaudeMessageID: "msg-split", ClaudeRequestID: "req-1",
					TokenUsage: jsontext.Value(`{"output_tokens":460}`),
				},
				Message{
					SessionID: "claude:split", Ordinal: 1, Role: "assistant",
					Model:           "claude-opus-4-6",
					HasOutputTokens: true, OutputTokens: 465,
					ClaudeMessageID: "msg-split", ClaudeRequestID: "req-1",
					TokenUsage: jsontext.Value(`{"output_tokens":465}`),
				},
			)
			got, err := d.GetSessionUsage(ctx, "claude:split", false)
			require.NoError(t, err)
			require.NotNil(t, got)
			assert.Equal(t, 465, got.TotalOutputTokens)
		})
	}
}

func TestSessionOutputTotalForUsage(t *testing.T) {
	for _, tc := range []struct {
		name         string
		stored       int
		deduplicated int
		dataVersion  int
		want         int
	}{
		{name: "normalized keeps stored total", stored: 465, deduplicated: 460, dataVersion: ClaudeSplitResponseDataVersion, want: 465},
		{name: "reparse marker keeps stored total", stored: 465, deduplicated: 460, dataVersion: dataVersion - 1, want: 465},
		{name: "legacy removes duplicate snapshot", stored: 925, deduplicated: 460, dataVersion: ClaudeSplitResponseDataVersion - 1, want: 465},
		{name: "legacy clamps to zero", stored: 5, deduplicated: 460, dataVersion: 0, want: 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, SessionOutputTotalForUsage(tc.stored, tc.deduplicated, tc.dataVersion))
		})
	}
}

// TestRestoreSessionSplitResponseOutputTotal checks that restoring a Claude
// session keeps a pre-285 session at its older version, where readers still
// remove the duplicate snapshot, while a normalized session gets the stale
// marker and keeps the total it already stored.
func TestRestoreSessionSplitResponseOutputTotal(t *testing.T) {
	for _, tc := range []struct {
		name        string
		dataVersion int
		stored      int
		wantVersion int
	}{
		{
			name:        "pre-dedup session keeps its version",
			dataVersion: ClaudeSplitResponseDataVersion - 1,
			stored:      925,
			wantVersion: ClaudeSplitResponseDataVersion - 1,
		},
		{
			name:        "normalized session gets the stale marker",
			dataVersion: dataVersion,
			stored:      465,
			wantVersion: dataVersion - 1,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := testDB(t)
			ctx := t.Context()
			insertSession(t, d, "claude:split", "proj", func(s *Session) {
				s.Agent = "claude-code"
				s.TotalOutputTokens = tc.stored
				s.HasTotalOutputTokens = true
			})
			require.NoError(t, d.SetSessionDataVersion(ctx, "claude:split", tc.dataVersion))
			insertMessages(t, d,
				Message{
					SessionID: "claude:split", Ordinal: 0, Role: "assistant",
					Model:           "claude-opus-4-6",
					HasOutputTokens: true, OutputTokens: 460,
					ClaudeMessageID: "msg-split", ClaudeRequestID: "req-1",
					TokenUsage: jsontext.Value(`{"output_tokens":460}`),
				},
				Message{
					SessionID: "claude:split", Ordinal: 1, Role: "assistant",
					Model:           "claude-opus-4-6",
					HasOutputTokens: true, OutputTokens: 465,
					ClaudeMessageID: "msg-split", ClaudeRequestID: "req-1",
					TokenUsage: jsontext.Value(`{"output_tokens":465}`),
				},
			)
			require.NoError(t, d.SoftDeleteSession(ctx, "claude:split"))
			n, err := d.RestoreSession(ctx, "claude:split")
			require.NoError(t, err)
			assert.EqualValues(t, 1, n)

			restoredVersion := d.GetSessionDataVersion(ctx, "claude:split")
			assert.Equal(t, tc.wantVersion, restoredVersion)
			assert.Less(t, restoredVersion, CurrentDataVersion())

			got, err := d.GetSessionUsage(ctx, "claude:split", false)
			require.NoError(t, err)
			require.NotNil(t, got)
			assert.Equal(t, 465, got.TotalOutputTokens)
		})
	}
}

// TestSetExistingSessionDataVersionsCapsAtStoredVersion checks that staging
// sessions before a DAG write leaves a pre-dedup session below the split
// version, so its split total is still corrected on read if the write fails,
// while a normalized session is only lowered to the stale marker.
func TestSetExistingSessionDataVersionsCapsAtStoredVersion(t *testing.T) {
	for _, tc := range []struct {
		name        string
		dataVersion int
		stored      int
		wantVersion int
	}{
		{
			name:        "pre-dedup session keeps its version",
			dataVersion: ClaudeSplitResponseDataVersion - 1,
			stored:      925,
			wantVersion: ClaudeSplitResponseDataVersion - 1,
		},
		{
			name:        "normalized session is lowered to the stale marker",
			dataVersion: dataVersion,
			stored:      465,
			wantVersion: dataVersion - 1,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := testDB(t)
			ctx := t.Context()
			insertSession(t, d, "claude:split", "proj", func(s *Session) {
				s.Agent = "claude-code"
				s.TotalOutputTokens = tc.stored
				s.HasTotalOutputTokens = true
			})
			require.NoError(t, d.SetSessionDataVersion(ctx, "claude:split", tc.dataVersion))
			insertMessages(t, d,
				Message{
					SessionID: "claude:split", Ordinal: 0, Role: "assistant",
					Model:           "claude-opus-4-6",
					HasOutputTokens: true, OutputTokens: 460,
					ClaudeMessageID: "msg-split", ClaudeRequestID: "req-1",
					TokenUsage: jsontext.Value(`{"output_tokens":460}`),
				},
				Message{
					SessionID: "claude:split", Ordinal: 1, Role: "assistant",
					Model:           "claude-opus-4-6",
					HasOutputTokens: true, OutputTokens: 465,
					ClaudeMessageID: "msg-split", ClaudeRequestID: "req-1",
					TokenUsage: jsontext.Value(`{"output_tokens":465}`),
				},
			)
			require.NoError(t, d.SetExistingSessionDataVersions(
				ctx, []string{"claude:split", "not-inserted-yet"}, ClaudeSplitResponseDataVersion,
			))
			assert.Equal(t, tc.wantVersion, d.GetSessionDataVersion(ctx, "claude:split"))
			got, err := d.GetSessionUsage(ctx, "claude:split", false)
			require.NoError(t, err)
			require.NotNil(t, got)
			assert.Equal(t, 465, got.TotalOutputTokens)
		})
	}
}
