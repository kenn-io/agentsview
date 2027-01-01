package ingest_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/ingest"
	"go.kenn.io/agentsview/internal/parser"
)

func TestReconcileProviderHistoryPreservesOpenCodeV1ArchiveAcrossV2OnlyUpgrade(t *testing.T) {
	t.Parallel()
	const virtualPath = "/workspace/.local/share/opencode/opencode.db#ses_1"
	const v1Hash = `{"session":{"id":"ses_1"},"messages":[{"id":"msg_1"},{"id":"msg_2"},{"id":"msg_4"},{"id":"msg_6"}]}`
	const v2Hash1 = "opencode-v2:aaaa1111"
	const v2Hash2 = "opencode-v2:bbbb2222"

	priorMsgs := []db.Message{
		{
			Ordinal: 0, Role: "user", Content: "Check repo", ContentLength: 10,
			SourceUUID: "msg_1", Timestamp: "2026-10-01T10:00:00Z",
		},
		{
			Ordinal: 1, Role: "assistant", Content: "Initial answer", ContentLength: 14,
			SourceUUID: "msg_2", Timestamp: "2026-10-01T10:00:01Z",
			Model: "claude-sonnet-4-5", OutputTokens: 300, HasOutputTokens: true,
			TokenUsage: []byte(`{"input_tokens":100,"output_tokens":300,"recorded_cost_microdollars":13500}`),
		},
		{
			Ordinal: 2, Role: "assistant", Content: "Review complete", ContentLength: 15,
			SourceUUID: "msg_4", Timestamp: "2026-10-01T10:00:03Z",
			Model: "claude-sonnet-4-5", OutputTokens: 1000, HasOutputTokens: true, HasToolUse: true,
			TokenUsage: []byte(`{"input_tokens":200,"output_tokens":1000,"recorded_cost_microdollars":65000}`),
		},
		{
			Ordinal: 3, Role: "assistant", Content: "Compacted summary", ContentLength: 17,
			IsSystem: true, IsCompactBoundary: true,
			SourceUUID: "msg_6", Timestamp: "2026-10-01T10:00:05Z",
			Model: "claude-sonnet-4-5", OutputTokens: 6000, HasOutputTokens: true,
			TokenUsage: []byte(`{"input_tokens":500,"output_tokens":6000,"recorded_cost_microdollars":400000}`),
		},
	}

	priorSession := db.Session{
		ID:        "opencode:ses_1",
		Agent:     string(parser.AgentOpenCode),
		FilePath:  new(virtualPath),
		FileHash:  new(v1Hash),
		StartedAt: new("2026-10-01T10:00:00Z"),
		EndedAt:   new("2026-10-01T10:00:05Z"),
	}

	// Sync 1 after upgrading to v2 when v1 tables are absent: msg_4 was dropped,
	// msg_6 was replaced by a tokenless compaction under user trigger msg_5,
	// and msg_7/msg_8 are brand-new post-upgrade v2 messages.
	v2Candidate1 := ingest.Candidate{
		Parsed: parser.ParseResult{
			Session: parser.ParsedSession{
				ID:    "opencode:ses_1",
				Agent: parser.AgentOpenCode,
				File:  parser.FileInfo{Path: virtualPath, Hash: v2Hash1},
			},
		},
		Session: db.Session{
			ID:        "opencode:ses_1",
			Agent:     string(parser.AgentOpenCode),
			FilePath:  new(virtualPath),
			FileHash:  new(v2Hash1),
			StartedAt: new("2026-10-01T10:00:00Z"),
			EndedAt:   new("2026-10-01T10:01:00Z"),
		},
		Messages: []db.Message{
			{Ordinal: 0, Role: "user", Content: "Check repo", ContentLength: 10, SourceUUID: "msg_1", Timestamp: "2026-10-01T10:00:00Z"},
			{
				Ordinal: 1, Role: "assistant", Content: "Initial answer", ContentLength: 14,
				SourceUUID: "msg_2", Timestamp: "2026-10-01T10:00:01Z",
				Model: "claude-sonnet-4-5", OutputTokens: 300, HasOutputTokens: true,
				TokenUsage: []byte(`{"input_tokens":100,"output_tokens":300,"recorded_cost_microdollars":13500}`),
			},
			{
				Ordinal: 2, Role: "user", Content: "Compacted summary", ContentLength: 17,
				IsSystem: true, IsCompactBoundary: true,
				SourceUUID: "msg_5", Timestamp: "2026-10-01T10:00:04Z",
			},
			{Ordinal: 3, Role: "user", Content: "Follow up in v2", ContentLength: 15, SourceUUID: "msg_7", Timestamp: "2026-10-01T10:00:50Z"},
			{
				Ordinal: 4, Role: "assistant", Content: "V2 reply", ContentLength: 8,
				SourceUUID: "msg_8", Timestamp: "2026-10-01T10:01:00Z",
				Model: "claude-sonnet-4-5", OutputTokens: 150, HasOutputTokens: true,
				TokenUsage: []byte(`{"input_tokens":50,"output_tokens":150,"recorded_cost_microdollars":10000}`),
			},
		},
	}

	res1, err := ingest.ReconcileProviderHistory(
		t.Context(), v2Candidate1,
		&ingest.PriorSession{Session: priorSession, Messages: priorMsgs},
		ingest.ContentOptions{},
	)
	require.NoError(t, err)
	assert.Equal(t, ingest.HistoryMerge, res1.Action)
	assert.True(t, res1.PriorContributed)
	require.NotNil(t, res1.Candidate.Session.FileHash)
	assert.Equal(t, "opencode-v2+v1:aaaa1111", *res1.Candidate.Session.FileHash)

	var uuids1 []string
	for _, m := range res1.Candidate.Messages {
		uuids1 = append(uuids1, m.SourceUUID)
	}
	assert.Equal(t, []string{"msg_1", "msg_2", "msg_4", "msg_6", "msg_7", "msg_8"}, uuids1)
	assert.Equal(t, 300+1000+6000+150, res1.Candidate.Session.TotalOutputTokens)
	assert.Equal(t, int64(400000), gjson.GetBytes(res1.Candidate.Messages[3].TokenUsage, "recorded_cost_microdollars").Int())

	// Sync 2 adds another v2 turn: archived v1 turns must remain preserved.
	v2Candidate2 := v2Candidate1
	v2Candidate2.Parsed.Session.File.Hash = v2Hash2
	v2Candidate2.Session.FileHash = new(v2Hash2)
	v2Candidate2.Messages = append(append([]db.Message(nil), v2Candidate1.Messages...), db.Message{
		Ordinal: 5, Role: "user", Content: "Second v2 turn", ContentLength: 14,
		SourceUUID: "msg_9", Timestamp: "2026-10-01T10:02:00Z",
	})
	res2, err := ingest.ReconcileProviderHistory(
		t.Context(), v2Candidate2,
		&ingest.PriorSession{Session: res1.Candidate.Session, Messages: res1.Candidate.Messages},
		ingest.ContentOptions{},
	)
	require.NoError(t, err)
	assert.Equal(t, ingest.HistoryMerge, res2.Action)
	var uuids2 []string
	for _, m := range res2.Candidate.Messages {
		uuids2 = append(uuids2, m.SourceUUID)
	}
	assert.Equal(t, []string{"msg_1", "msg_2", "msg_4", "msg_6", "msg_7", "msg_8", "msg_9"}, uuids2)

	// Pure v2 session (both stored and current hashes start with "opencode-v2:")
	// must allow normal v2 reverts without resurrecting reverted messages.
	pureV2Prior := db.Session{
		ID:       "opencode:ses_v2",
		Agent:    string(parser.AgentOpenCode),
		FilePath: new("/workspace/.local/share/opencode/opencode.db#ses_v2"),
		FileHash: new("opencode-v2:1111"),
	}
	pureV2PriorMsgs := []db.Message{
		{Ordinal: 0, Role: "user", Content: "First", ContentLength: 5, SourceUUID: "m1"},
		{Ordinal: 1, Role: "assistant", Content: "Reverted reply", ContentLength: 14, SourceUUID: "m2"},
	}
	pureV2Reverted := ingest.Candidate{
		Parsed: parser.ParseResult{
			Session: parser.ParsedSession{
				ID:    "opencode:ses_v2",
				Agent: parser.AgentOpenCode,
				File:  parser.FileInfo{Path: "/workspace/.local/share/opencode/opencode.db#ses_v2", Hash: "opencode-v2:2222"},
			},
		},
		Session: db.Session{
			ID:       "opencode:ses_v2",
			Agent:    string(parser.AgentOpenCode),
			FilePath: new("/workspace/.local/share/opencode/opencode.db#ses_v2"),
			FileHash: new("opencode-v2:2222"),
		},
		Messages: []db.Message{
			{Ordinal: 0, Role: "user", Content: "First", ContentLength: 5, SourceUUID: "m1"},
		},
	}
	resRevert, err := ingest.ReconcileProviderHistory(
		t.Context(), pureV2Reverted,
		&ingest.PriorSession{Session: pureV2Prior, Messages: pureV2PriorMsgs},
		ingest.ContentOptions{},
	)
	require.NoError(t, err)
	assert.Equal(t, ingest.HistoryReplace, resRevert.Action)
	assert.Len(t, resRevert.Candidate.Messages, 1)
}
