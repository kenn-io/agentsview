package ingest_test

import (
	"strings"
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
		FileHash:  new("opencode-child:v1:500:500:0:6:10:0000"),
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
				Ordinal: 5, Role: "assistant", Content: "Working on a very long streaming draft reply...", ContentLength: 47,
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
	assert.Equal(t, "Working on a very long streaming draft reply...", res1.Candidate.Messages[7].Content)
	assert.Equal(t, 300+1000+6000, res1.Candidate.Session.TotalOutputTokens)
	assert.Equal(t, int64(400000), gjson.GetBytes(res1.Candidate.Messages[5].TokenUsage, "recorded_cost_microdollars").Int())

	// Sync 2: msg_8 finishes streaming with a SHORTER final answer and 150
	// output tokens. Repeated merge must update msg_8 rather than freezing
	// the longer 0-token draft.
	v2Candidate2 := v2Candidate1
	v2Candidate2.Parsed.Session.File.Hash = childHash2
	v2Candidate2.Session.FileHash = new(childHash2)
	v2Candidate2.Messages = append([]db.Message(nil), v2Candidate1.Messages...)
	v2Candidate2.Messages[5] = db.Message{
		Ordinal: 5, Role: "assistant", Content: "Done.", ContentLength: 5,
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
	assert.Equal(t, "Done.", res2.Candidate.Messages[7].Content)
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
			FilePath: new(virtualPath), FileHash: new("opencode-child:v1:500:500:0:6:10:0000"),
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

	// Pre-PR native v2 archive (empty SourceVersion, child digest with 0 legacy
	// parts) must also allow reverts without resurrecting deleted turns.
	legacyPureV2Prior := pureV2Prior
	legacyPureV2Prior.SourceVersion = ""
	legacyPureV2Prior.FileHash = new("opencode-child:v1:100:100:0:2:0:1111")
	resLegacyPureV2Revert, err := ingest.ReconcileProviderHistory(
		t.Context(), pureV2Reverted,
		&ingest.PriorSession{Session: legacyPureV2Prior, Messages: pureV2PriorMsgs},
		ingest.ContentOptions{},
	)
	require.NoError(t, err)
	assert.Equal(t, ingest.HistoryReplace, resLegacyPureV2Revert.Action)
	assert.Len(t, resLegacyPureV2Revert.Candidate.Messages, 1)

	// When an older v1 archive stored only a filename placeholder inline and v2
	// now expands the Markdown attachment body into :attached, keep the richer
	// v2 unit with the searchable body rather than regressing to the placeholder.
	oldAttachPrior := db.Session{
		ID:       "opencode:ses_md",
		Agent:    string(parser.AgentOpenCode),
		FilePath: new("/workspace/.local/share/opencode/opencode.db#ses_md"),
		FileHash: new("opencode-child:v1:100:100:0:2:4:1111"),
	}
	oldAttachPriorMsgs := []db.Message{
		{Ordinal: 0, Role: "user", Content: "Read notes\n[Attachment: notes.md]", ContentLength: 33, SourceUUID: "m1", Timestamp: "2026-10-01T10:00:00Z"},
		{Ordinal: 1, Role: "assistant", Content: "Review task", ContentLength: 11, SourceUUID: "m2_subtask", Timestamp: "2026-10-01T10:00:01Z", Model: "claude-sonnet-4-5", OutputTokens: 200, HasOutputTokens: true, TokenUsage: []byte(`{"input_tokens":10,"output_tokens":200}`)},
	}
	newAttachCand := ingest.Candidate{
		Parsed: parser.ParseResult{
			Session: parser.ParsedSession{
				ID:            "opencode:ses_md",
				Agent:         parser.AgentOpenCode,
				SourceVersion: opencode.SourceVersionV2,
				File:          parser.FileInfo{Path: "/workspace/.local/share/opencode/opencode.db#ses_md", Hash: "opencode-child:v1:200:200:0:2:0:2222"},
			},
		},
		Session: db.Session{
			ID:            "opencode:ses_md",
			Agent:         string(parser.AgentOpenCode),
			SourceVersion: opencode.SourceVersionV2,
			FilePath:      new("/workspace/.local/share/opencode/opencode.db#ses_md"),
			FileHash:      new("opencode-child:v1:200:200:0:2:0:2222"),
		},
		Messages: []db.Message{
			{Ordinal: 0, Role: "user", Content: "Read notes", ContentLength: 10, SourceUUID: "m1", Timestamp: "2026-10-01T10:00:00Z"},
			{Ordinal: 1, Role: "tool", Content: "[Attachment: notes.md]\n# Notes\nSearchable body\n", ContentLength: 47, SourceUUID: "m1:attached", SourceSubtype: parser.SourceSubtypeToolResult, Timestamp: "2026-10-01T10:00:00Z"},
		},
	}
	resAttach, err := ingest.ReconcileProviderHistory(
		t.Context(), newAttachCand,
		&ingest.PriorSession{Session: oldAttachPrior, Messages: oldAttachPriorMsgs},
		ingest.ContentOptions{},
	)
	require.NoError(t, err)
	assert.Equal(t, ingest.HistoryMerge, resAttach.Action)
	require.Len(t, resAttach.Candidate.Messages, 3)
	assert.Equal(t, "m1:attached", resAttach.Candidate.Messages[1].SourceUUID)
	assert.Contains(t, resAttach.Candidate.Messages[1].Content, "Searchable body")
	assert.Equal(t, "m2_subtask", resAttach.Candidate.Messages[2].SourceUUID)

	// When the older v1 archive ALREADY has a synthetic :attached row (such as
	// OpenCode v1.18.25's "Called the Read tool..." synthetic text) alongside
	// the filename placeholder, upgrading to v2 must preserve BOTH the decoded
	// Markdown body from v2 and the prior synthetic note without duplicating
	// the split synthetic row.
	usedMD := map[string]struct{}{"m1": {}, "m2_subtask": {}}
	splitSynthMD := opencode.V1SyntheticID("m1", usedMD)
	oldSynthAttachPriorMsgs := []db.Message{
		{Ordinal: 0, Role: "user", Content: "Read notes\n[Attachment: notes.md]", ContentLength: 33, SourceUUID: "m1", Timestamp: "2026-10-01T10:00:00Z"},
		{Ordinal: 1, Role: "tool", Content: `Called the Read tool with the following input: {"filePath":"/workspace/notes.md"}`, ContentLength: 79, SourceUUID: "m1:attached", SourceSubtype: parser.SourceSubtypeToolResult, Timestamp: "2026-10-01T10:00:00Z"},
		{Ordinal: 2, Role: "assistant", Content: "Review task", ContentLength: 11, SourceUUID: "m2_subtask", Timestamp: "2026-10-01T10:00:01Z", Model: "claude-sonnet-4-5", OutputTokens: 200, HasOutputTokens: true, TokenUsage: []byte(`{"input_tokens":10,"output_tokens":200}`)},
	}
	newSynthAttachCand := newAttachCand
	newSynthAttachCand.Messages = append(append([]db.Message(nil), newAttachCand.Messages...), db.Message{
		Ordinal: 2, Role: "user", IsSystem: true,
		Content: `Called the Read tool with the following input: {"filePath":"/workspace/notes.md"}`, ContentLength: 79,
		SourceUUID: splitSynthMD, Timestamp: "2026-10-01T10:00:00Z",
	})
	resSynthAttach, err := ingest.ReconcileProviderHistory(
		t.Context(), newSynthAttachCand,
		&ingest.PriorSession{Session: oldAttachPrior, Messages: oldSynthAttachPriorMsgs},
		ingest.ContentOptions{},
	)
	require.NoError(t, err)
	assert.Equal(t, ingest.HistoryMerge, resSynthAttach.Action)
	require.Len(t, resSynthAttach.Candidate.Messages, 3)
	assert.Equal(t, "m1:attached", resSynthAttach.Candidate.Messages[1].SourceUUID)
	assert.Contains(t, resSynthAttach.Candidate.Messages[1].Content, "Searchable body")
	assert.Contains(t, resSynthAttach.Candidate.Messages[1].Content, "Called the Read tool")
	assert.Equal(t, "m2_subtask", resSynthAttach.Candidate.Messages[2].SourceUUID)

	// When prior's synthetic :attached row ALREADY carries the plain-text file
	// body (OpenCode v1 Read-tool output), reconciling against v2's decoded
	// "[Attachment: plain.txt]\n<body>" must not duplicate the body.
	oldPlainPriorMsgs := []db.Message{
		{Ordinal: 0, Role: "user", Content: "Read plain\n[Attachment: plain.txt]", ContentLength: 34, SourceUUID: "m1", Timestamp: "2026-10-01T10:00:00Z"},
		{Ordinal: 1, Role: "tool", Content: "Called the Read tool with the following input: {\"filePath\":\"/workspace/plain.txt\"}\nplain file body", ContentLength: 97, SourceUUID: "m1:attached", SourceSubtype: parser.SourceSubtypeToolResult, Timestamp: "2026-10-01T10:00:00Z"},
		{Ordinal: 2, Role: "assistant", Content: "Review task", ContentLength: 11, SourceUUID: "m2_subtask", Timestamp: "2026-10-01T10:00:01Z", Model: "claude-sonnet-4-5", OutputTokens: 200, HasOutputTokens: true, TokenUsage: []byte(`{"input_tokens":10,"output_tokens":200}`)},
	}
	newPlainCand := newAttachCand
	newPlainCand.Messages = []db.Message{
		{Ordinal: 0, Role: "user", Content: "Read plain", ContentLength: 10, SourceUUID: "m1", Timestamp: "2026-10-01T10:00:00Z"},
		{Ordinal: 1, Role: "tool", Content: "[Attachment: plain.txt]\nplain file body\n", ContentLength: 40, SourceUUID: "m1:attached", SourceSubtype: parser.SourceSubtypeToolResult, Timestamp: "2026-10-01T10:00:00Z"},
		{Ordinal: 2, Role: "user", IsSystem: true, Content: "Called the Read tool with the following input: {\"filePath\":\"/workspace/plain.txt\"}\n\nplain file body", ContentLength: 98, SourceUUID: splitSynthMD, Timestamp: "2026-10-01T10:00:00Z"},
	}
	resPlain, err := ingest.ReconcileProviderHistory(
		t.Context(), newPlainCand,
		&ingest.PriorSession{Session: oldAttachPrior, Messages: oldPlainPriorMsgs},
		ingest.ContentOptions{},
	)
	require.NoError(t, err)
	assert.Equal(t, ingest.HistoryMerge, resPlain.Action)
	require.Len(t, resPlain.Candidate.Messages, 3)
	assert.Equal(t, 1, strings.Count(resPlain.Candidate.Messages[1].Content, "plain file body"))
}
