package ingest_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/ingest"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parser/opencode"
)

func TestReconcileProviderHistoryPreservesOpenCodeV1ArchiveAcrossV2OnlyUpgrade(t *testing.T) {
	t.Parallel()
	const virtualPath = "/workspace/.local/share/opencode/opencode.db#ses_1"
	const childHash1 = "opencode-child:v1:1000:1000:0:5:0:aaaa"
	const childHash2 = "opencode-child:v1:2000:2000:0:5:0:bbbb"
	const childHash3 = "opencode-child:v1:3000:3000:0:4:0:cccc"

	// Multipart synthetic text in v1 is joined by "\n", whereas OpenCode's
	// v1-migration joins synthetic parts by "\n\n" under V1SyntheticID("msg_1").
	used := map[string]struct{}{
		"msg_1": {}, "msg_2": {}, "msg_3": {}, "msg_4": {}, "msg_6": {},
	}
	splitSynthID := opencode.V1SyntheticID("msg_1", used)

	priorMsgs := []db.Message{
		{
			Ordinal: 0, Role: "user", Content: "Check repo", ContentLength: 10,
			SourceUUID: "msg_1", Timestamp: "2026-10-01T10:00:00Z",
		},
		{
			Ordinal: 1, Role: "tool", Content: "Reminder A\nReminder B", ContentLength: 21,
			SourceUUID: "msg_1:attached", SourceSubtype: parser.SourceSubtypeToolResult,
			Timestamp: "2026-10-01T10:00:00Z",
		},
		{
			Ordinal: 2, Role: "assistant", Content: "Initial answer", ContentLength: 14,
			SourceUUID: "msg_2", Timestamp: "2026-10-01T10:00:01Z",
			Model: "claude-sonnet-4-5", OutputTokens: 300, HasOutputTokens: true,
			TokenUsage: []byte(`{"input_tokens":100,"output_tokens":300,"recorded_cost_microdollars":13500}`),
		},
		{
			Ordinal: 3, Role: "user", Content: "/review\nReview diff", ContentLength: 19,
			SourceUUID: "msg_3", Timestamp: "2026-10-01T10:00:02Z",
		},
		{
			Ordinal: 4, Role: "assistant", Content: "Review complete", ContentLength: 15,
			SourceUUID: "msg_4", Timestamp: "2026-10-01T10:00:03Z",
			Model: "claude-sonnet-4-5", OutputTokens: 1000, HasOutputTokens: true, HasToolUse: true,
			TokenUsage: []byte(`{"input_tokens":200,"output_tokens":1000,"recorded_cost_microdollars":65000}`),
		},
		{
			Ordinal: 5, Role: "assistant", Content: "Compacted summary", ContentLength: 17,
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
		FileHash:  new("opencode-child:v1:500:500:0:6:0:0000"),
		StartedAt: new("2026-10-01T10:00:00Z"),
		EndedAt:   new("2026-10-01T10:00:05Z"),
	}

	// Sync 1 after upgrading to v2 when v1 tables are absent:
	// - msg_1 synthetic text split into splitSynthID with "\n\n"
	// - msg_3 & msg_4 dropped by migration
	// - msg_6 replaced by tokenless compaction msg_5
	// - msg_7 & msg_8 (streaming draft, 0 tokens) appended in v2
	v2Candidate1 := ingest.Candidate{
		Parsed: parser.ParseResult{
			Session: parser.ParsedSession{
				ID:            "opencode:ses_1",
				Agent:         parser.AgentOpenCode,
				SourceVersion: opencode.SourceVersionV2,
				File:          parser.FileInfo{Path: virtualPath, Hash: childHash1},
			},
		},
		Session: db.Session{
			ID:            "opencode:ses_1",
			Agent:         string(parser.AgentOpenCode),
			SourceVersion: opencode.SourceVersionV2,
			FilePath:      new(virtualPath),
			FileHash:      new(childHash1),
			StartedAt:     new("2026-10-01T10:00:00Z"),
			EndedAt:       new("2026-10-01T10:01:00Z"),
		},
		Messages: []db.Message{
			{Ordinal: 0, Role: "user", Content: "Check repo", ContentLength: 10, SourceUUID: "msg_1", Timestamp: "2026-10-01T10:00:00Z"},
			{Ordinal: 1, Role: "user", IsSystem: true, Content: "Reminder A\n\nReminder B", ContentLength: 22, SourceUUID: splitSynthID, Timestamp: "2026-10-01T10:00:00Z"},
			{
				Ordinal: 2, Role: "assistant", Content: "Initial answer", ContentLength: 14,
				SourceUUID: "msg_2", Timestamp: "2026-10-01T10:00:01Z",
				Model: "claude-sonnet-4-5", OutputTokens: 300, HasOutputTokens: true,
				TokenUsage: []byte(`{"input_tokens":100,"output_tokens":300,"recorded_cost_microdollars":13500}`),
			},
			{
				Ordinal: 3, Role: "user", Content: "Compacted summary", ContentLength: 17,
				IsSystem: true, IsCompactBoundary: true,
				SourceUUID: "msg_5", Timestamp: "2026-10-01T10:00:04Z",
			},
			{Ordinal: 4, Role: "user", Content: "Follow up in v2", ContentLength: 15, SourceUUID: "msg_7", Timestamp: "2026-10-01T10:00:50Z"},
			{
				Ordinal: 5, Role: "assistant", Content: "Working...", ContentLength: 10,
				SourceUUID: "msg_8", Timestamp: "2026-10-01T10:01:00Z",
				Model: "claude-sonnet-4-5",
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
	// Child digest FileHash must stay intact for freshness checks.
	require.NotNil(t, res1.Candidate.Session.FileHash)
	assert.Equal(t, childHash1, *res1.Candidate.Session.FileHash)
	_, _, _, _, ok := opencode.ParseSourceVersionV2WithV1(res1.Candidate.Session.SourceVersion)
	assert.True(t, ok, "merged session must record v2+v1 provenance in SourceVersion")

	var uuids1 []string
	for _, m := range res1.Candidate.Messages {
		uuids1 = append(uuids1, m.SourceUUID)
	}
	assert.Equal(t, []string{"msg_1", "msg_1:attached", "msg_2", "msg_3", "msg_4", "msg_6", "msg_7", "msg_8"}, uuids1)
	assert.Equal(t, "Working...", res1.Candidate.Messages[7].Content)
	assert.Equal(t, 300+1000+6000, res1.Candidate.Session.TotalOutputTokens)
	assert.Equal(t, int64(400000), gjson.GetBytes(res1.Candidate.Messages[5].TokenUsage, "recorded_cost_microdollars").Int())

	// Sync 2: msg_8 finishes streaming with final text and tokens. Repeated
	// merge must update msg_8 rather than freezing the draft.
	v2Candidate2 := v2Candidate1
	v2Candidate2.Parsed.Session.File.Hash = childHash2
	v2Candidate2.Session.FileHash = new(childHash2)
	v2Candidate2.Messages = append([]db.Message(nil), v2Candidate1.Messages...)
	v2Candidate2.Messages[5] = db.Message{
		Ordinal: 5, Role: "assistant", Content: "Final v2 reply", ContentLength: 14,
		SourceUUID: "msg_8", Timestamp: "2026-10-01T10:01:00Z",
		Model: "claude-sonnet-4-5", OutputTokens: 150, HasOutputTokens: true,
		TokenUsage: []byte(`{"input_tokens":50,"output_tokens":150,"recorded_cost_microdollars":10000}`),
	}
	res2, err := ingest.ReconcileProviderHistory(
		t.Context(), v2Candidate2,
		&ingest.PriorSession{Session: res1.Candidate.Session, Messages: res1.Candidate.Messages},
		ingest.ContentOptions{},
	)
	require.NoError(t, err)
	assert.Equal(t, ingest.HistoryMerge, res2.Action)
	require.Len(t, res2.Candidate.Messages, 8)
	assert.Equal(t, "Final v2 reply", res2.Candidate.Messages[7].Content)
	assert.Equal(t, 300+1000+6000+150, res2.Candidate.Session.TotalOutputTokens)

	// Sync 3: user reverts msg_7 and msg_8 in OpenCode v2. The reverted
	// post-upgrade turn must disappear while v1 history stays intact.
	v2Candidate3 := v2Candidate1
	v2Candidate3.Parsed.Session.File.Hash = childHash3
	v2Candidate3.Session.FileHash = new(childHash3)
	v2Candidate3.Session.EndedAt = new("2026-10-01T10:00:05Z")
	v2Candidate3.Messages = append([]db.Message(nil), v2Candidate1.Messages[:4]...)
	res3, err := ingest.ReconcileProviderHistory(
		t.Context(), v2Candidate3,
		&ingest.PriorSession{Session: res2.Candidate.Session, Messages: res2.Candidate.Messages},
		ingest.ContentOptions{},
	)
	require.NoError(t, err)
	assert.Equal(t, ingest.HistoryMerge, res3.Action)
	var uuids3 []string
	for _, m := range res3.Candidate.Messages {
		uuids3 = append(uuids3, m.SourceUUID)
	}
	assert.Equal(t, []string{"msg_1", "msg_1:attached", "msg_2", "msg_3", "msg_4", "msg_6"}, uuids3)
	assert.Equal(t, 300+1000+6000, res3.Candidate.Session.TotalOutputTokens)
	require.NotNil(t, res3.Candidate.Session.EndedAt)
	assert.Equal(t, "2026-10-01T10:00:05Z", *res3.Candidate.Session.EndedAt)

	// Usage-only mode must preserve all v1 tokens/cost and report the exact
	// same message count as full storage without duplicating user boundaries.
	usageOpts := ingest.ContentOptions{ArchiveContent: config.ArchiveContentUsage}
	usagePriorSession, usagePriorMsgs := db.ProjectSessionForStoragePolicy(
		db.Session{
			ID: "opencode:ses_1", Agent: string(parser.AgentOpenCode),
			FilePath: new(virtualPath), FileHash: new("opencode-child:v1:500:500:0:6:0:0000"),
			StartedAt: new("2026-10-01T10:00:00Z"), EndedAt: new("2026-10-01T10:00:05Z"),
			MessageCount: len(priorMsgs), UserMessageCount: 2,
		},
		priorMsgs,
		config.ArchiveContentUsage,
	)
	resUsage, err := ingest.ReconcileProviderHistory(
		t.Context(), v2Candidate3,
		&ingest.PriorSession{Session: usagePriorSession, Messages: usagePriorMsgs},
		usageOpts,
	)
	require.NoError(t, err)
	assert.Equal(t, ingest.HistoryMerge, resUsage.Action)
	assert.Equal(t, len(res3.Candidate.Messages), resUsage.Candidate.Session.MessageCount)
	assert.Equal(t, res3.Candidate.Session.UserMessageCount, resUsage.Candidate.Session.UserMessageCount)
	assert.Equal(t, 300+1000+6000, resUsage.Candidate.Session.TotalOutputTokens)

	// Pure v2 session (both stored and current SourceVersion == "opencode-v2")
	// must allow normal v2 reverts without resurrecting reverted messages.
	pureV2Prior := db.Session{
		ID:            "opencode:ses_v2",
		Agent:         string(parser.AgentOpenCode),
		SourceVersion: opencode.SourceVersionV2,
		FilePath:      new("/workspace/.local/share/opencode/opencode.db#ses_v2"),
		FileHash:      new("opencode-child:v1:100:100:0:2:0:1111"),
	}
	pureV2PriorMsgs := []db.Message{
		{Ordinal: 0, Role: "user", Content: "First", ContentLength: 5, SourceUUID: "m1", Timestamp: "2026-10-01T10:00:00Z"},
		{Ordinal: 1, Role: "assistant", Content: "Reverted reply", ContentLength: 14, SourceUUID: "m2", Timestamp: "2026-10-01T10:00:01Z"},
	}
	pureV2Reverted := ingest.Candidate{
		Parsed: parser.ParseResult{
			Session: parser.ParsedSession{
				ID:            "opencode:ses_v2",
				Agent:         parser.AgentOpenCode,
				SourceVersion: opencode.SourceVersionV2,
				File:          parser.FileInfo{Path: "/workspace/.local/share/opencode/opencode.db#ses_v2", Hash: "opencode-child:v1:200:200:0:1:0:2222"},
			},
		},
		Session: db.Session{
			ID:            "opencode:ses_v2",
			Agent:         string(parser.AgentOpenCode),
			SourceVersion: opencode.SourceVersionV2,
			FilePath:      new("/workspace/.local/share/opencode/opencode.db#ses_v2"),
			FileHash:      new("opencode-child:v1:200:200:0:1:0:2222"),
		},
		Messages: []db.Message{
			{Ordinal: 0, Role: "user", Content: "First", ContentLength: 5, SourceUUID: "m1", Timestamp: "2026-10-01T10:00:00Z"},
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
