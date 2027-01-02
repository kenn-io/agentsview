package ingest_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/ingest"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parser/opencode"
)

func TestReconcileProviderHistoryPreservesOpenCodeV1ArchiveOnLossyV2OnlyParse(t *testing.T) {
	t.Parallel()
	const virtualPath = "/workspace/.local/share/opencode/opencode.db#ses_1"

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
			Ordinal: 2, Role: "user", Content: "/review\nReview diff", ContentLength: 19,
			SourceUUID: "msg_3", Timestamp: "2026-10-01T10:00:02Z",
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
		ID:            "opencode:ses_1",
		Agent:         string(parser.AgentOpenCode),
		SourceVersion: opencode.SourceVersionV1,
		FilePath:      new(virtualPath),
		FileHash:      new("opencode-child:v1:500:500:0:4:8:0000"),
		StartedAt:     new("2026-10-01T10:00:00Z"),
		EndedAt:       new("2026-10-01T10:00:05Z"),
	}

	lossyV2 := ingest.Candidate{
		Parsed: parser.ParseResult{
			Session: parser.ParsedSession{
				ID:            "opencode:ses_1",
				Agent:         parser.AgentOpenCode,
				SourceVersion: opencode.SourceVersionV2,
				File:          parser.FileInfo{Path: virtualPath, Hash: "opencode-child:v1:1000:1000:0:3:0:aaaa"},
			},
		},
		Session: db.Session{
			ID:            "opencode:ses_1",
			Agent:         string(parser.AgentOpenCode),
			SourceVersion: opencode.SourceVersionV2,
			FilePath:      new(virtualPath),
			FileHash:      new("opencode-child:v1:1000:1000:0:3:0:aaaa"),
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
		},
	}

	// Full storage preserves the richer archived v1 transcript.
	resFull, err := ingest.ReconcileProviderHistory(
		t.Context(), lossyV2,
		&ingest.PriorSession{Session: priorSession, Messages: priorMsgs},
		ingest.ContentOptions{},
	)
	require.NoError(t, err)
	assert.Equal(t, ingest.HistoryPreserve, resFull.Action)
	assert.True(t, resFull.PriorContributed)
	assert.Len(t, resFull.Candidate.Messages, len(priorMsgs))

	// Usage-only storage preserves the richer archived v1 usage rows.
	usageOpts := ingest.ContentOptions{ArchiveContent: config.ArchiveContentUsage}
	usagePriorSess, usagePriorMsgs := db.ProjectSessionForStoragePolicy(priorSession, priorMsgs, config.ArchiveContentUsage)
	resUsage, err := ingest.ReconcileProviderHistory(
		t.Context(), lossyV2,
		&ingest.PriorSession{Session: usagePriorSess, Messages: usagePriorMsgs},
		usageOpts,
	)
	require.NoError(t, err)
	assert.Equal(t, ingest.HistoryPreserve, resUsage.Action)
	assert.True(t, resUsage.PriorContributed)

	// Native pure-v2 sessions allow normal v2 updates and reverts without
	// triggering the v1 retention guard.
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
	assert.False(t, resRevert.PriorContributed)
}

func TestReconcileProviderHistoryPreservesCompactionUsageAcrossRoleChange(t *testing.T) {
	t.Parallel()
	const virtualPath = "/workspace/.local/share/opencode/opencode.db#ses_compact"

	priorMsgs := []db.Message{
		{Ordinal: 0, Role: "user", Content: "Check repo", ContentLength: 10, SourceUUID: "msg_1", Timestamp: "2026-10-01T10:00:00Z"},
		{
			Ordinal: 1, Role: "assistant", Content: "Initial answer", ContentLength: 14,
			SourceUUID: "msg_2", Timestamp: "2026-10-01T10:00:01Z",
			Model: "claude-sonnet-4-5", OutputTokens: 300, HasOutputTokens: true,
			TokenUsage: []byte(`{"input_tokens":100,"output_tokens":300,"recorded_cost_microdollars":13500}`),
		},
		{
			Ordinal: 2, Role: "assistant", Content: "Compacted summary", ContentLength: 17,
			IsSystem: true, IsCompactBoundary: true,
			SourceUUID: "msg_compact", Timestamp: "2026-10-01T10:00:05Z",
			Model: "claude-sonnet-4-5", OutputTokens: 6000, HasOutputTokens: true,
			TokenUsage: []byte(`{"input_tokens":500,"output_tokens":6000,"recorded_cost_microdollars":400000}`),
		},
	}
	priorSession := db.Session{
		ID:            "opencode:ses_compact",
		Agent:         string(parser.AgentOpenCode),
		SourceVersion: opencode.SourceVersionV2V1,
		FilePath:      new(virtualPath),
		FileHash:      new("opencode-child:v1:500:500:0:3:6:0000"),
	}

	// Same message count (3), but OpenCode's migration replaced the assistant
	// compaction summary (6,000 tokens + $0.40) with a user compaction boundary
	// carrying zero usage.
	lossySameCount := ingest.Candidate{
		Parsed: parser.ParseResult{
			Session: parser.ParsedSession{
				ID:            "opencode:ses_compact",
				Agent:         parser.AgentOpenCode,
				SourceVersion: opencode.SourceVersionV2,
				File:          parser.FileInfo{Path: virtualPath, Hash: "opencode-child:v1:1000:1000:0:3:0:aaaa"},
			},
		},
		Session: db.Session{
			ID:            "opencode:ses_compact",
			Agent:         string(parser.AgentOpenCode),
			SourceVersion: opencode.SourceVersionV2,
			FilePath:      new(virtualPath),
			FileHash:      new("opencode-child:v1:1000:1000:0:3:0:aaaa"),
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
				SourceUUID: "msg_compact", Timestamp: "2026-10-01T10:00:05Z",
			},
		},
	}

	for _, policy := range []config.ArchiveContent{config.ArchiveContentFull, config.ArchiveContentUsage} {
		t.Run(string(policy), func(t *testing.T) {
			t.Parallel()
			pSess, pMsgs := priorSession, priorMsgs
			if policy == config.ArchiveContentUsage {
				pSess, pMsgs = db.ProjectSessionForStoragePolicy(priorSession, priorMsgs, policy)
			}
			res, err := ingest.ReconcileProviderHistory(
				t.Context(), lossySameCount,
				&ingest.PriorSession{Session: pSess, Messages: pMsgs},
				ingest.ContentOptions{ArchiveContent: policy},
			)
			require.NoError(t, err)
			assert.Equal(t, ingest.HistoryPreserve, res.Action)
			assert.True(t, res.PriorContributed)
		})
	}
}

func TestReconcileProviderHistoryAllowsRevertOnPre295NativeV2Archive(t *testing.T) {
	t.Parallel()
	const virtualPath = "/workspace/.local/share/opencode/opencode.db#ses_beta"

	// Pre-295 native v2 archive had empty SourceVersion and opencode-child:v1: hash.
	priorSession := db.Session{
		ID:            "opencode:ses_beta",
		Agent:         string(parser.AgentOpenCode),
		SourceVersion: "",
		FilePath:      new(virtualPath),
		FileHash:      new("opencode-child:v1:500:500:0:5:0:1111"),
	}
	priorMsgs := []db.Message{
		{Ordinal: 0, Role: "user", Content: "First", ContentLength: 5, SourceUUID: "m1", Timestamp: "2026-10-01T10:00:00Z"},
		{Ordinal: 1, Role: "assistant", Content: "Reply 1", ContentLength: 7, SourceUUID: "m2", Timestamp: "2026-10-01T10:00:01Z"},
		{Ordinal: 2, Role: "user", Content: "Second", ContentLength: 6, SourceUUID: "m3", Timestamp: "2026-10-01T10:00:02Z"},
		{Ordinal: 3, Role: "assistant", Content: "Reverted", ContentLength: 8, SourceUUID: "m4", Timestamp: "2026-10-01T10:00:03Z"},
		{Ordinal: 4, Role: "user", Content: "Reverted 2", ContentLength: 10, SourceUUID: "m5", Timestamp: "2026-10-01T10:00:04Z"},
	}
	reverted := ingest.Candidate{
		Parsed: parser.ParseResult{
			Session: parser.ParsedSession{
				ID:            "opencode:ses_beta",
				Agent:         parser.AgentOpenCode,
				SourceVersion: opencode.SourceVersionV2,
				File:          parser.FileInfo{Path: virtualPath, Hash: "opencode-child:v1:900:900:0:3:0:2222"},
			},
		},
		Session: db.Session{
			ID:            "opencode:ses_beta",
			Agent:         string(parser.AgentOpenCode),
			SourceVersion: opencode.SourceVersionV2,
			FilePath:      new(virtualPath),
			FileHash:      new("opencode-child:v1:900:900:0:3:0:2222"),
		},
		Messages: priorMsgs[:3],
	}

	for _, policy := range []config.ArchiveContent{config.ArchiveContentFull, config.ArchiveContentUsage} {
		t.Run(string(policy), func(t *testing.T) {
			t.Parallel()
			pSess, pMsgs := priorSession, priorMsgs
			if policy == config.ArchiveContentUsage {
				pSess, pMsgs = db.ProjectSessionForStoragePolicy(priorSession, priorMsgs, policy)
			}
			res, err := ingest.ReconcileProviderHistory(
				t.Context(), reverted,
				&ingest.PriorSession{Session: pSess, Messages: pMsgs},
				ingest.ContentOptions{ArchiveContent: policy},
			)
			require.NoError(t, err)
			assert.Equal(t, ingest.HistoryReplace, res.Action)
			assert.False(t, res.PriorContributed)
		})
	}
}

func TestReconcileProviderHistoryAllowsAppendsWhenV1PromptModelOmittedInV2(t *testing.T) {
	t.Parallel()
	const virtualPath = "/workspace/.local/share/opencode/opencode.db#ses_prompt_model"

	priorSession := db.Session{
		ID:            "opencode:ses_prompt_model",
		Agent:         string(parser.AgentOpenCode),
		SourceVersion: opencode.SourceVersionV1,
		FilePath:      new(virtualPath),
		FileHash:      new("opencode-child:v1:500:500:0:2:2:1111"),
	}
	priorMsgs := []db.Message{
		{
			Ordinal: 0, Role: "user", Content: "Check repo", ContentLength: 10,
			SourceUUID: "msg_1", Timestamp: "2026-10-01T10:00:00Z",
			Model: "claude-sonnet-4-5",
		},
		{
			Ordinal: 1, Role: "assistant", Content: "Initial answer", ContentLength: 14,
			SourceUUID: "msg_2", Timestamp: "2026-10-01T10:00:01Z",
			Model: "claude-sonnet-4-5", OutputTokens: 300, HasOutputTokens: true,
			TokenUsage: []byte(`{"input_tokens":100,"output_tokens":300}`),
		},
	}

	appendedV2 := ingest.Candidate{
		Parsed: parser.ParseResult{
			Session: parser.ParsedSession{
				ID:            "opencode:ses_prompt_model",
				Agent:         parser.AgentOpenCode,
				SourceVersion: opencode.SourceVersionV2,
				File:          parser.FileInfo{Path: virtualPath, Hash: "opencode-child:v1:1000:1000:0:4:0:2222"},
			},
		},
		Session: db.Session{
			ID:            "opencode:ses_prompt_model",
			Agent:         string(parser.AgentOpenCode),
			SourceVersion: opencode.SourceVersionV2,
			FilePath:      new(virtualPath),
			FileHash:      new("opencode-child:v1:1000:1000:0:4:0:2222"),
		},
		Messages: []db.Message{
			{
				Ordinal: 0, Role: "user", Content: "Check repo", ContentLength: 10,
				SourceUUID: "msg_1", Timestamp: "2026-10-01T10:00:00Z",
			},
			{
				Ordinal: 1, Role: "assistant", Content: "Initial answer", ContentLength: 14,
				SourceUUID: "msg_2", Timestamp: "2026-10-01T10:00:01Z",
				Model: "claude-sonnet-4-5", OutputTokens: 300, HasOutputTokens: true,
				TokenUsage: []byte(`{"input_tokens":100,"output_tokens":300}`),
			},
			{
				Ordinal: 2, Role: "user", Content: "Follow-up", ContentLength: 9,
				SourceUUID: "msg_3", Timestamp: "2026-10-01T10:00:02Z",
			},
			{
				Ordinal: 3, Role: "assistant", Content: "New reply", ContentLength: 9,
				SourceUUID: "msg_4", Timestamp: "2026-10-01T10:00:03Z",
				Model: "claude-sonnet-4-5", OutputTokens: 120, HasOutputTokens: true,
				TokenUsage: []byte(`{"input_tokens":40,"output_tokens":120}`),
			},
		},
	}

	res, err := ingest.ReconcileProviderHistory(
		t.Context(), appendedV2,
		&ingest.PriorSession{Session: priorSession, Messages: priorMsgs},
		ingest.ContentOptions{},
	)
	require.NoError(t, err)
	assert.Equal(t, ingest.HistoryReplace, res.Action)
	assert.False(t, res.PriorContributed)
	assert.Len(t, res.Candidate.Messages, 4)
}
