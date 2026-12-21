package ingest_test

import (
	"fmt"
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/ingest"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/timeutil"
)

func TestAntigravityHistoryKeepsUnavailablePreview(t *testing.T) {
	const preview = "[Antigravity CLI: decrypted transcript preview]\nreadable reply"
	prior := &ingest.PriorSession{Session: db.Session{TranscriptFidelity: parser.TranscriptFidelitySummary}, Messages: []db.Message{{Role: "assistant", Content: preview, Timestamp: "2026-01-02T00:00:00Z"}}}
	base := ingest.Candidate{
		Session:  db.Session{ID: "antigravity-cli:one", Agent: string(parser.AgentAntigravityCLI)},
		Messages: []db.Message{{Role: "user", Content: "new prompt", Timestamp: "2026-01-01T00:00:00Z"}},
		Parsed:   parser.ParseResult{Session: parser.ParsedSession{Agent: parser.AgentAntigravityCLI, TranscriptFidelity: parser.TranscriptFidelitySummary, File: parser.FileInfo{Path: "/instance/conversations/one.pb"}}},
	}
	for _, tc := range []struct {
		name string
		edit func(*ingest.Candidate)
		want ingest.HistoryAction
	}{
		{name: "preview unavailable", edit: func(*ingest.Candidate) {}, want: ingest.HistoryMerge},
		{name: "preview updated", edit: func(c *ingest.Candidate) {
			c.Messages = append(c.Messages, db.Message{Ordinal: 1, Role: "assistant", Content: preview + " updated"})
		}, want: ingest.HistoryMerge},
		{name: "preview shortened", edit: func(c *ingest.Candidate) {
			c.Messages = append(c.Messages, db.Message{Ordinal: 1, Role: "assistant", Content: "[Antigravity CLI: decrypted transcript preview]\nreadable"})
		}, want: ingest.HistoryMerge},
		{name: "full transcript", edit: func(c *ingest.Candidate) { c.Parsed.Session.TranscriptFidelity = parser.TranscriptFidelityFull }, want: ingest.HistoryReplace},
		{name: "partial database transcript", edit: func(c *ingest.Candidate) { c.Parsed.Session.File.Path = "/instance/conversations/one.db" }, want: ingest.HistoryMerge},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := base
			c.Messages = append([]db.Message(nil), base.Messages...)
			tc.edit(&c)
			got, err := ingest.ReconcileProviderHistory(t.Context(), c, prior, ingest.ContentOptions{})
			require.NoError(t, err)
			assert.Equal(t, tc.want, got.Action)
			if tc.want == ingest.HistoryMerge {
				if tc.name == "preview updated" || tc.name == "preview shortened" {
					require.Len(t, got.Candidate.Messages, 3)
				} else {
					require.Len(t, got.Candidate.Messages, 2)
				}
				assert.Equal(t, "new prompt", got.Candidate.Messages[len(got.Candidate.Messages)-2].Content)
				assert.Equal(t, preview, got.Candidate.Messages[len(got.Candidate.Messages)-1].Content)
				assert.True(t, got.PriorContributed)
			}
		})
	}
}

func TestAntigravityPartialWithOrdinalGap(t *testing.T) {
	prior := &ingest.PriorSession{Session: db.Session{TranscriptFidelity: parser.TranscriptFidelitySummary}, Messages: []db.Message{
		{Ordinal: 0, Role: "user", Content: "first", Timestamp: "2026-01-01T00:00:00Z"},
		{Ordinal: 2, Role: "assistant", Content: "reply", Timestamp: "2026-01-02T00:00:00Z"},
	}}
	candidate := ingest.Candidate{Messages: []db.Message{{Ordinal: 0, Role: "user", Content: "later", Timestamp: "2026-01-03T00:00:00Z"}}, Parsed: parser.ParseResult{Session: parser.ParsedSession{Agent: parser.AgentAntigravityCLI, TranscriptFidelity: parser.TranscriptFidelitySummary}, UsageEvents: []parser.ParsedUsageEvent{{MessageOrdinal: new(0)}}}}
	got, err := ingest.ReconcileProviderHistory(t.Context(), candidate, prior, ingest.ContentOptions{})
	require.NoError(t, err)
	require.Len(t, got.Candidate.Messages, 3)
	assert.Equal(t, 3, got.Candidate.Messages[2].Ordinal)
	assert.Equal(t, new(3), got.Candidate.Parsed.UsageEvents[0].MessageOrdinal)
}

func TestAntigravityPartialRetainsUsageWithoutMessages(t *testing.T) {
	prior := &ingest.PriorSession{Session: db.Session{TotalOutputTokens: 42, HasTotalOutputTokens: true}, UsageEvents: []db.UsageEvent{{DedupKey: "old", OutputTokens: 42}}}
	candidate := ingest.Candidate{Parsed: parser.ParseResult{Session: parser.ParsedSession{Agent: parser.AgentAntigravityCLI, TranscriptFidelity: parser.TranscriptFidelitySummary}}}
	got, err := ingest.ReconcileProviderHistory(t.Context(), candidate, prior, ingest.ContentOptions{})
	require.NoError(t, err)
	require.Len(t, got.Candidate.Parsed.UsageEvents, 1)
	assert.Equal(t, 42, got.Candidate.Session.TotalOutputTokens)
}

func TestAntigravityPreviewKeepsOtherArchivedMessages(t *testing.T) {
	const preview = "[Antigravity CLI: decrypted transcript preview]\nreply"
	prior := &ingest.PriorSession{Session: db.Session{TranscriptFidelity: parser.TranscriptFidelitySummary}, Messages: []db.Message{
		{Ordinal: 0, Role: "user", Content: "earlier prompt", Timestamp: "2026-01-01T00:00:00Z"},
		{Ordinal: 1, Role: "assistant", Content: preview, Timestamp: "2026-01-02T00:00:00Z"},
	}}
	candidate := ingest.Candidate{Parsed: parser.ParseResult{Session: parser.ParsedSession{Agent: parser.AgentAntigravityCLI, TranscriptFidelity: parser.TranscriptFidelitySummary}}}
	got, err := ingest.ReconcileProviderHistory(t.Context(), candidate, prior, ingest.ContentOptions{})
	require.NoError(t, err)
	require.Len(t, got.Candidate.Messages, 2)
	assert.Equal(t, "earlier prompt", got.Candidate.Messages[0].Content)
	assert.Equal(t, preview, got.Candidate.Messages[1].Content)
}

func TestAntigravityPartialPreservesFullArchive(t *testing.T) {
	for _, fidelity := range []string{"", parser.TranscriptFidelityFull} {
		t.Run("prior fidelity "+fidelity, func(t *testing.T) {
			prior := &ingest.PriorSession{Session: db.Session{TranscriptFidelity: fidelity}, Messages: []db.Message{{Ordinal: 0, Role: "assistant", Content: "full reply"}}}
			candidate := ingest.Candidate{Session: db.Session{SessionName: new("new name")}, Messages: []db.Message{{Ordinal: 0, Role: "assistant", Content: "partial"}}, Parsed: parser.ParseResult{Session: parser.ParsedSession{
				Agent: parser.AgentAntigravityCLI, TranscriptFidelity: parser.TranscriptFidelitySummary,
			}, UsageEvents: []parser.ParsedUsageEvent{{MessageOrdinal: new(0), OutputTokens: 42}}}}
			got, err := ingest.ReconcileProviderHistory(t.Context(), candidate, prior, ingest.ContentOptions{})
			require.NoError(t, err)
			assert.Equal(t, ingest.HistoryMerge, got.Action)
			assert.Equal(t, "full reply", got.Candidate.Messages[0].Content)
			assert.Equal(t, new("new name"), got.Candidate.Session.SessionName)
			assert.Equal(t, 42, got.Candidate.Parsed.UsageEvents[0].OutputTokens)
			assert.Nil(t, got.Candidate.Parsed.UsageEvents[0].MessageOrdinal)
		})
	}
}

func TestAntigravityPreviewRemapsUsageOrdinal(t *testing.T) {
	prior := &ingest.PriorSession{Session: db.Session{TranscriptFidelity: parser.TranscriptFidelitySummary}, Messages: []db.Message{{Role: "assistant", Content: "[Antigravity CLI: decrypted transcript preview]\nreply", Timestamp: "2026-01-01T00:00:00Z"}}}
	candidate := ingest.Candidate{
		Messages: []db.Message{{Ordinal: 0, Role: "assistant", Content: "partial", Timestamp: "2026-01-02T00:00:00Z"}},
		Parsed:   parser.ParseResult{Session: parser.ParsedSession{Agent: parser.AgentAntigravityCLI, TranscriptFidelity: parser.TranscriptFidelitySummary}, UsageEvents: []parser.ParsedUsageEvent{{MessageOrdinal: new(0)}}},
	}
	got, err := ingest.ReconcileProviderHistory(t.Context(), candidate, prior, ingest.ContentOptions{})
	require.NoError(t, err)
	require.Equal(t, ingest.HistoryMerge, got.Action)
	require.NotNil(t, got.Candidate.Parsed.UsageEvents[0].MessageOrdinal)
	assert.Equal(t, 1, *got.Candidate.Parsed.UsageEvents[0].MessageOrdinal)
	assert.Equal(t, 0, *candidate.Parsed.UsageEvents[0].MessageOrdinal)
}

func TestAntigravityPreviewRetainsArchivedUsage(t *testing.T) {
	const preview = "[Antigravity CLI: decrypted transcript preview]\nreply"
	for _, currentPreview := range []string{"", preview[:len(preview)-1], preview + " updated"} {
		t.Run(fmt.Sprintf("length %d", len(currentPreview)), func(t *testing.T) {
			prior := &ingest.PriorSession{
				Session:     db.Session{TranscriptFidelity: parser.TranscriptFidelitySummary},
				Messages:    []db.Message{{Ordinal: 0, Role: "assistant", Content: preview, Timestamp: "2026-01-01T00:00:00Z"}},
				UsageEvents: []db.UsageEvent{{Source: "generation", Model: "model", OccurredAt: "2026-01-01T00:00:00Z", OutputTokens: 10, MessageOrdinal: new(0)}, {Source: "generation", Model: "model", OccurredAt: "2026-01-02T00:00:00Z", OutputTokens: 20}},
			}
			candidate := ingest.Candidate{Messages: []db.Message{{Ordinal: 0, Role: "user", Content: "prompt", Timestamp: "2026-01-02T00:00:00Z"}}, Parsed: parser.ParseResult{Session: parser.ParsedSession{Agent: parser.AgentAntigravityCLI, TranscriptFidelity: parser.TranscriptFidelitySummary}, UsageEvents: []parser.ParsedUsageEvent{{Source: "sidecar", Model: "model", OccurredAt: "2026-01-02T00:00:00Z", OutputTokens: 20}}}}
			if currentPreview != "" {
				candidate.Messages = append(candidate.Messages, db.Message{Ordinal: 1, Role: "assistant", Content: currentPreview, Timestamp: "2026-01-01T00:00:00Z"})
			}
			got, err := ingest.ReconcileProviderHistory(t.Context(), candidate, prior, ingest.ContentOptions{})
			require.NoError(t, err)
			require.Len(t, got.Candidate.Parsed.UsageEvents, 2)
			assert.Equal(t, 30, got.Candidate.Session.TotalOutputTokens)
		})
	}
}

func TestReconcileProviderHistoryPreservesEmptyRooArchive(t *testing.T) {
	prior := &ingest.PriorSession{
		Session: db.Session{ID: "roocode:task-1", Agent: string(parser.AgentRooCode)},
		Messages: []db.Message{{
			SessionID: "roocode:task-1", Ordinal: 0, Role: "user",
			Content: "keep this", ContentLength: len("keep this"),
		}},
	}
	candidate := ingest.Candidate{
		Session: db.Session{ID: "roocode:task-1", Agent: string(parser.AgentRooCode)},
		Parsed: parser.ParseResult{Session: parser.ParsedSession{
			ID: "task-1", Agent: parser.AgentRooCode,
		}},
	}

	result, err := ingest.ReconcileProviderHistory(
		t.Context(), candidate, prior, ingest.ContentOptions{},
	)
	require.NoError(t, err)
	assert.Equal(t, ingest.HistoryPreserve, result.Action)
	assert.True(t, result.PriorContributed)
	require.Len(t, result.Candidate.Messages, 1)
	assert.Equal(t, "keep this", result.Candidate.Messages[0].Content)
}

func TestReconcileProviderHistoryPreservesGrokAgentHostOverLegacy(t *testing.T) {
	t.Parallel()
	prior := &ingest.PriorSession{
		Session:  db.Session{FilePath: new("/example/session/meta.json")},
		Messages: []db.Message{{Role: "assistant", Content: "newer 2.x reply"}},
	}
	legacyCandidate := ingest.Candidate{Parsed: parser.ParseResult{Session: parser.ParsedSession{
		Agent: parser.AgentGrok, File: parser.FileInfo{Path: "/example/workspace/session/summary.json"},
	}}}
	res, err := ingest.ReconcileProviderHistory(t.Context(), legacyCandidate, prior, ingest.ContentOptions{})
	require.NoError(t, err)
	assert.Equal(t, ingest.HistoryPreserve, res.Action)
	assert.True(t, res.PriorContributed)
	require.Len(t, res.Candidate.Messages, 1)
	assert.Equal(t, "newer 2.x reply", res.Candidate.Messages[0].Content)

	unifiedCandidate := legacyCandidate
	unifiedCandidate.Parsed.Session.File.Path = *prior.Session.FilePath
	resUnified, err := ingest.ReconcileProviderHistory(t.Context(), unifiedCandidate, prior, ingest.ContentOptions{})
	require.NoError(t, err)
	assert.Equal(t, ingest.HistoryReplace, resUnified.Action)
}

func TestReconcileProviderHistoryGrokAgentHostMerge(t *testing.T) {
	t.Parallel()
	metaPath := "/synthetic/grok/agent-host/sessions/00000000-0000-4000-8000-000000000009/meta.json"
	const sid = "grok:00000000-0000-4000-8000-000000000009"
	archivedFirst := "Run tests"
	archivedStart := "2026-12-01T10:00:00Z"
	archivedEnd := "2026-12-01T10:05:00Z"
	updatedTitle := "Renamed title"
	updatedEnd := "2026-12-01T10:10:00Z"

	priorFull := &ingest.PriorSession{
		Session: db.Session{
			ID: sid, Agent: string(parser.AgentGrok), FilePath: &metaPath,
			TranscriptFidelity: parser.TranscriptFidelityFull,
			SourceVersion:      "grok-agent-host-v1",
			FirstMessage:       &archivedFirst,
			StartedAt:          &archivedStart, EndedAt: &archivedEnd,
		},
		Messages: []db.Message{
			{SessionID: sid, Ordinal: 0, Role: "user", Content: archivedFirst, ContentLength: len(archivedFirst), SourceUUID: "blob-u0"},
			{SessionID: sid, Ordinal: 1, Role: "assistant", Content: "Failed.", ContentLength: len("Failed."), SourceUUID: "blob-a0"},
		},
	}

	t.Run("summary candidate merges archived full transcript", func(t *testing.T) {
		t.Parallel()
		cand := ingest.Candidate{
			Session: db.Session{
				ID: sid, Agent: string(parser.AgentGrok), FilePath: &metaPath,
				TranscriptFidelity: parser.TranscriptFidelitySummary,
				SourceVersion:      "grok-agent-host-summary-v1",
				FirstMessage:       &updatedTitle, SessionName: &updatedTitle,
				StartedAt: &archivedStart, EndedAt: &updatedEnd,
				TotalOutputTokens: 90, HasTotalOutputTokens: true,
			},
			Messages: []db.Message{{SessionID: sid, Ordinal: 0, Role: "user", Content: updatedTitle, ContentLength: len(updatedTitle)}},
			Parsed: parser.ParseResult{Session: parser.ParsedSession{
				ID: sid, Agent: parser.AgentGrok,
				TranscriptFidelity: parser.TranscriptFidelitySummary, CountsAuthoritative: true,
				File: parser.FileInfo{Path: metaPath},
			}},
		}
		res, err := ingest.ReconcileProviderHistory(t.Context(), cand, priorFull, ingest.ContentOptions{})
		require.NoError(t, err)
		assert.Equal(t, ingest.HistoryMerge, res.Action)
		assert.True(t, res.PriorContributed)
		require.Len(t, res.Candidate.Messages, 2)
		assert.Equal(t, parser.TranscriptFidelityFull, res.Candidate.Session.TranscriptFidelity)
		assert.Equal(t, &archivedFirst, res.Candidate.Session.FirstMessage)
		assert.Equal(t, &updatedTitle, res.Candidate.Session.SessionName)
		assert.Equal(t, 90, res.Candidate.Session.TotalOutputTokens)
		assert.Equal(t, 2, res.Candidate.Session.MessageCount)
		assert.Equal(t, 1, res.Candidate.Session.UserMessageCount)
		assert.False(t, res.Candidate.Parsed.Session.CountsAuthoritative)
	})

	t.Run("summary candidate preserves authoritative counts under usage-only archiving", func(t *testing.T) {
		t.Parallel()
		usagePrior := &ingest.PriorSession{
			Session: db.Session{
				ID: sid, Agent: string(parser.AgentGrok), FilePath: &metaPath,
				TranscriptFidelity: parser.TranscriptFidelityFull,
				SourceVersion:      "grok-agent-host-v1",
				StartedAt:          &archivedStart, EndedAt: &archivedEnd,
				MessageCount: 6, UserMessageCount: 3,
			},
			// Usage-only archiving retains assistant rows and drops user rows.
			Messages: []db.Message{
				{SessionID: sid, Ordinal: 1, Role: "assistant", SourceUUID: "blob-a0"},
				{SessionID: sid, Ordinal: 3, Role: "assistant", SourceUUID: "blob-a1"},
				{SessionID: sid, Ordinal: 5, Role: "assistant", SourceUUID: "blob-a2"},
			},
		}
		cand := ingest.Candidate{
			Session: db.Session{
				ID: sid, Agent: string(parser.AgentGrok), FilePath: &metaPath,
				TranscriptFidelity: parser.TranscriptFidelitySummary,
				SourceVersion:      "grok-agent-host-summary-v1",
				FirstMessage:       &updatedTitle, SessionName: &updatedTitle,
				StartedAt: &archivedStart, EndedAt: &updatedEnd,
				MessageCount: 2, UserMessageCount: 1,
				TotalOutputTokens: 125, HasTotalOutputTokens: true,
			},
			Messages: []db.Message{{SessionID: sid, Ordinal: 0, Role: "user", Content: updatedTitle, ContentLength: len(updatedTitle)}},
			Parsed: parser.ParseResult{
				Session: parser.ParsedSession{
					ID: sid, Agent: parser.AgentGrok,
					TranscriptFidelity: parser.TranscriptFidelitySummary, CountsAuthoritative: true,
					File: parser.FileInfo{Path: metaPath},
				},
				UsageEvents: []parser.ParsedUsageEvent{{
					SessionID: sid, Source: "session", Model: "grok-example",
					InputTokens: 400, OutputTokens: 125, OccurredAt: updatedEnd,
					DedupKey: "session:" + sid + ":turn-1:grok-example",
				}},
			},
		}
		opts := ingest.ContentOptions{ArchiveContent: config.ArchiveContentUsage}
		res, err := ingest.ReconcileProviderHistory(t.Context(), cand, usagePrior, opts)
		require.NoError(t, err)
		assert.Equal(t, ingest.HistoryMerge, res.Action)
		assert.True(t, res.PriorContributed)
		assert.Equal(t, 6, res.Candidate.Session.MessageCount)
		assert.Equal(t, 3, res.Candidate.Session.UserMessageCount)
		assert.True(t, res.Candidate.Parsed.Session.CountsAuthoritative)

		prepared, err := ingest.Finalize(t.Context(), res.Candidate, opts)
		require.NoError(t, err)
		assert.Equal(t, 6, prepared.Session.MessageCount)
		assert.Equal(t, 3, prepared.Session.UserMessageCount)
		assert.Equal(t, 125, prepared.Session.TotalOutputTokens)
		require.Len(t, prepared.UsageEvents, 1)
		assert.Equal(t, 125, prepared.UsageEvents[0].OutputTokens)
	})

	t.Run("compacted candidate stitches onto archived prefix and preserves identical replies", func(t *testing.T) {
		t.Parallel()
		compacted := ingest.Candidate{
			Session: db.Session{
				ID: sid, Agent: string(parser.AgentGrok), FilePath: &metaPath,
				TranscriptFidelity: parser.TranscriptFidelityFull,
				SourceVersion:      "grok-agent-host-v1",
				StartedAt:          &archivedStart, EndedAt: &updatedEnd,
			},
			Messages: []db.Message{
				{SessionID: sid, Ordinal: 0, Role: "user", Content: "Summary 1", IsSystem: true, IsCompactBoundary: true, SourceUUID: "blob-s1"},
				{SessionID: sid, Ordinal: 1, Role: "user", Content: archivedFirst, SourceUUID: "blob-u0"},
				{SessionID: sid, Ordinal: 2, Role: "user", Content: "Next turn", SourceUUID: "blob-u1"},
				// Identical reply after compaction carries the same content-addressed blob SourceUUID as blob-a0.
				{SessionID: sid, Ordinal: 3, Role: "assistant", Content: "Failed.", SourceUUID: "blob-a0"},
			},
			Parsed: parser.ParseResult{Session: parser.ParsedSession{
				ID: sid, Agent: parser.AgentGrok, TranscriptFidelity: parser.TranscriptFidelityFull,
				File: parser.FileInfo{Path: metaPath},
			}},
		}
		res1, err := ingest.ReconcileProviderHistory(t.Context(), compacted, priorFull, ingest.ContentOptions{})
		require.NoError(t, err)
		assert.Equal(t, ingest.HistoryMerge, res1.Action)
		require.Len(t, res1.Candidate.Messages, 5)
		for i, want := range []string{"blob-u0", "blob-a0", "blob-s1", "blob-u1", "blob-a0#2"} {
			assert.Equal(t, i, res1.Candidate.Messages[i].Ordinal)
			assert.Equal(t, want, res1.Candidate.Messages[i].SourceUUID)
		}

		// Follow-up sync with same boundary + a new turn stays idempotent.
		priorAfter1 := &ingest.PriorSession{Session: res1.Candidate.Session, Messages: res1.Candidate.Messages}
		compacted.Messages = append(compacted.Messages,
			db.Message{SessionID: sid, Ordinal: 4, Role: "user", Content: "Turn 2", SourceUUID: "blob-u2"},
		)
		res2, err := ingest.ReconcileProviderHistory(t.Context(), compacted, priorAfter1, ingest.ContentOptions{})
		require.NoError(t, err)
		assert.Equal(t, ingest.HistoryMerge, res2.Action)
		require.Len(t, res2.Candidate.Messages, 6)
		assert.Equal(t, "blob-a0#2", res2.Candidate.Messages[4].SourceUUID)
		assert.Equal(t, "blob-u2", res2.Candidate.Messages[5].SourceUUID)
		assert.Equal(t, 5, res2.Candidate.Messages[5].Ordinal)
	})
}

func TestGrokRecoveredHistory(t *testing.T) {
	t.Parallel()
	prompt := db.Message{Role: "user", Content: "g\x00o", SourceUUID: "u1"}
	call := db.Message{Role: "assistant", Content: "read", SourceUUID: "a1", ToolCalls: []db.ToolCall{{
		ToolUseID: "read", ResultContent: "denied", ResultEvents: []db.ToolResultEvent{{Status: "errored", Timestamp: "2026-12-01T10:00:00Z"}},
	}}}
	first := db.Message{Role: "assistant", IsCompactBoundary: true, IsSystem: true, SourceUUID: "s1"}
	second := db.Message{Role: "assistant", IsCompactBoundary: true, IsSystem: true, SourceUUID: "s2"}
	reply := db.Message{Role: "assistant", Content: "done", SourceUUID: "a2"}
	repeat := db.Message{Role: "user", Content: "go", SourceUUID: "u2"}
	pending := db.Message{Role: "assistant", Content: "read", SourceUUID: "a1", ToolCalls: []db.ToolCall{{ToolUseID: "read"}}}
	for _, tc := range []struct {
		name  string
		prior []db.Message
		want  []string
	}{
		{"legacy", []db.Message{{Role: "user", Content: "earlier"}, {Role: "user", Content: "go"}, {Role: "assistant", Content: "read"}, {Role: "user", Content: "go"}}, []string{"", "u1", "a1", "u2", "s1", "s2", "a2"}},
		{"unfinished", []db.Message{prompt, pending}, []string{"u1", "a1", "u2", "s1", "s2", "a2"}},
		{"refresh", []db.Message{prompt, pending, first}, []string{"u1", "a1", "u2", "s1", "s2", "a2"}},
		{"tail", []db.Message{second, reply}, []string{"u1", "a1", "u2", "s1", "s2", "a2"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			c := ingest.Candidate{Parsed: parser.ParseResult{Session: parser.ParsedSession{
				Agent: parser.AgentGrok, File: parser.FileInfo{Path: "/example/meta.json"},
			}}, Messages: []db.Message{prompt, call, repeat, first, second, reply}}
			got, err := ingest.ReconcileProviderHistory(t.Context(), c, &ingest.PriorSession{Messages: tc.prior}, ingest.ContentOptions{})
			require.NoError(t, err)
			require.Len(t, got.Candidate.Messages, len(tc.want))
			for i, m := range got.Candidate.Messages {
				assert.Equal(t, tc.want[i], m.SourceUUID)
				if m.SourceUUID == "a1" {
					assert.Equal(t, call.ToolCalls, m.ToolCalls)
				}
			}
		})
	}
}

func TestReconcileProviderHistoryHermesGroupKey(t *testing.T) {
	tests := []struct {
		name          string
		keepStored    bool
		noPrior       bool
		fresh, stored string
		want          string
	}{
		{name: "pruned ancestry", keepStored: true, stored: "job-a", want: "job-a"},
		{name: "no preservation intent", stored: "job-a"},
		{name: "resolved job", fresh: "job-b", stored: "job-a", want: "job-b"},
		{name: "first seen after prune", keepStored: true, noPrior: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			candidate := ingest.Candidate{
				Session: db.Session{ID: "hermes:middle", Agent: "hermes", Project: "ops", GroupKey: tt.fresh},
				Parsed: parser.ParseResult{Session: parser.ParsedSession{
					Agent: parser.AgentHermes, KeepStoredGroupKey: tt.keepStored,
				}},
			}
			prior := &ingest.PriorSession{Session: db.Session{GroupKey: tt.stored}}
			if tt.noPrior {
				prior = nil
			}
			result, err := ingest.ReconcileProviderHistory(t.Context(), candidate, prior, ingest.ContentOptions{})
			require.NoError(t, err)
			assert.Equal(t, tt.want, result.Candidate.Session.GroupKey)
			assert.Equal(t, "ops", result.Candidate.Session.Project)
			assert.Equal(t, ingest.HistoryReplace, result.Action)
			assert.Equal(t, tt.keepStored && !tt.noPrior, result.PriorContributed)
		})
	}
}

func TestReconcileProviderHistoryOpenCodeFingerprintAndContent(t *testing.T) {
	const storedFingerprint = `opencode-storage:v1:{"messages":[{"id":"message-1","time":1,"hash":"old"}]}`
	const currentFingerprint = `opencode-storage:v1:{"messages":[{"id":"message-1","time":1,"hash":"new"}]}`
	storedPath := "/synthetic/storage/session/session-1.json"
	prior := &ingest.PriorSession{
		Session: db.Session{
			ID: "opencode:session-1", Agent: string(parser.AgentOpenCode),
			FilePath: &storedPath, FileHash: new(storedFingerprint),
		},
		Messages: []db.Message{{
			Ordinal: 0, Role: "assistant", SourceUUID: "message-1",
			Content: "complete answer", ContentLength: len("complete answer"),
		}},
	}

	t.Run("missing fingerprint and weaker content preserves", func(t *testing.T) {
		candidate := openCodeHistoryCandidate("", "short")
		result, err := ingest.ReconcileProviderHistory(
			t.Context(), candidate, prior, ingest.ContentOptions{},
		)
		require.NoError(t, err)
		assert.Equal(t, ingest.HistoryPreserve, result.Action)
		assert.True(t, result.PriorContributed)
		assert.Equal(t, "complete answer", result.Candidate.Messages[0].Content)
	})

	t.Run("changed fingerprint with complete rewrite replaces", func(t *testing.T) {
		candidate := openCodeHistoryCandidate(currentFingerprint, "a longer rewritten answer")
		result, err := ingest.ReconcileProviderHistory(
			t.Context(), candidate, prior, ingest.ContentOptions{},
		)
		require.NoError(t, err)
		assert.Equal(t, ingest.HistoryReplace, result.Action)
		assert.False(t, result.PriorContributed)
		assert.Equal(t, "a longer rewritten answer", result.Candidate.Messages[0].Content)
	})
}

func TestReconcileProviderHistoryOpenCodeUsageOnlyComparesUsage(t *testing.T) {
	storedPath := "/synthetic/storage/session/session-1.json"
	prior := &ingest.PriorSession{
		Session: db.Session{
			ID: "opencode:session-1", Agent: string(parser.AgentOpenCode),
			FilePath: &storedPath,
		},
		Messages: []db.Message{{
			Ordinal: 0, Role: "assistant", SourceUUID: "message-1",
			Model:      "model-a",
			TokenUsage: []byte(`{"input_tokens":300,"output_tokens":200}`),
		}},
	}
	candidate := openCodeHistoryCandidate("", "content is projected away")
	candidate.Messages[0].Model = "model-a"
	candidate.Messages[0].TokenUsage = []byte(
		`{"input_tokens":300,"output_tokens":199}`,
	)

	result, err := ingest.ReconcileProviderHistory(
		t.Context(), candidate, prior, ingest.ContentOptions{
			ArchiveContent: config.ArchiveContentUsage,
		},
	)
	require.NoError(t, err)
	assert.Equal(t, ingest.HistoryPreserve, result.Action)
	assert.True(t, result.PriorContributed)
	assert.JSONEq(t, `{"input_tokens":300,"output_tokens":200}`,
		string(result.Candidate.Messages[0].TokenUsage))
}

func TestReconcileProviderHistoryMergesVisualStudioCopilotArchive(t *testing.T) {
	archivedFirst := "Archived prompt"
	archivedName := "Archived title"
	archivedStart := "2026-09-11T09:00:00Z"
	archivedEnd := "2026-09-11T09:30:00Z"
	prior := &ingest.PriorSession{
		Session: db.Session{
			ID: "copilot:conversation-1", Agent: string(parser.AgentVSCopilot),
			FirstMessage: &archivedFirst, SessionName: &archivedName,
			StartedAt: &archivedStart, EndedAt: &archivedEnd,
		},
		Messages: []db.Message{
			{
				SessionID: "copilot:conversation-1", Ordinal: 0, Role: "user",
				Content: archivedFirst, ContentLength: len(archivedFirst),
				Timestamp: archivedStart,
			},
			{
				SessionID: "copilot:conversation-1", Ordinal: 1, Role: "assistant",
				Content: "running", ContentLength: len("running"),
				Timestamp: "2026-09-11T09:10:00Z",
				ToolCalls: []db.ToolCall{{
					ToolUseID: "call-1", ToolName: "run_command_in_terminal",
				}},
			},
		},
	}
	candidate := ingest.Candidate{
		Session: db.Session{
			ID: "copilot:conversation-1", Agent: string(parser.AgentVSCopilot),
			StartedAt: new("2026-09-11T09:10:00Z"),
			EndedAt:   new("2026-09-11T09:20:00Z"),
		},
		Messages: []db.Message{
			{
				SessionID: "copilot:conversation-1", Ordinal: 0, Role: "assistant",
				Content: "running", ContentLength: len("running"),
				Timestamp: "2026-09-11T09:10:00Z", OutputTokens: 10,
				HasOutputTokens: true,
				ToolCalls: []db.ToolCall{{
					ToolUseID: "call-1", ToolName: "run_command_in_terminal",
					ResultEvents: []db.ToolResultEvent{{
						ToolUseID: "call-1", Status: "completed",
						Content: "passed", ContentLength: len("passed"),
					}},
				}},
			},
			{
				SessionID: "copilot:conversation-1", Ordinal: 1, Role: "assistant",
				Content: "new answer", ContentLength: len("new answer"),
				Timestamp: "2026-09-11T09:20:00Z", OutputTokens: 5,
				HasOutputTokens: true,
			},
		},
		Parsed: parser.ParseResult{Session: parser.ParsedSession{
			ID: "conversation-1", Agent: parser.AgentVSCopilot,
		}},
	}

	result, err := ingest.ReconcileProviderHistory(
		t.Context(), candidate, prior, ingest.ContentOptions{},
	)
	require.NoError(t, err)
	assert.Equal(t, ingest.HistoryMerge, result.Action)
	assert.True(t, result.PriorContributed)
	require.Len(t, result.Candidate.Messages, 3)
	assert.Equal(t, archivedFirst, result.Candidate.Messages[0].Content)
	require.Len(t, result.Candidate.Messages[1].ToolCalls, 1)
	require.Len(t, result.Candidate.Messages[1].ToolCalls[0].ResultEvents, 1)
	assert.Equal(t, "passed",
		result.Candidate.Messages[1].ToolCalls[0].ResultEvents[0].Content)
	assert.Equal(t, "new answer", result.Candidate.Messages[2].Content)
	assert.Equal(t, &archivedFirst, result.Candidate.Session.FirstMessage)
	assert.Equal(t, &archivedName, result.Candidate.Session.SessionName)
	assert.Equal(t, &archivedStart, result.Candidate.Session.StartedAt)
	assert.Equal(t, &archivedEnd, result.Candidate.Session.EndedAt)
	assert.Equal(t, 3, result.Candidate.Session.MessageCount)
	assert.Equal(t, 1, result.Candidate.Session.UserMessageCount)
	assert.Equal(t, 15, result.Candidate.Session.TotalOutputTokens)
	assert.True(t, result.Candidate.Session.HasTotalOutputTokens)
}

func TestProviderHistorySourceClassifiers(t *testing.T) {
	tests := []struct {
		name          string
		agent         parser.AgentType
		path          string
		claude        bool
		storage       bool
		sqliteVirtual bool
	}{
		{
			name: "claude transcript", agent: parser.AgentClaude,
			path: "/synthetic/project/session-1.jsonl", claude: true,
		},
		{
			name: "icodemate cli transcript", agent: parser.AgentIcodemate,
			path: "/synthetic/project/session-1.jsonl", claude: true,
		},
		{
			name: "icodemate storage json", agent: parser.AgentIcodemate,
			path: "/synthetic/storage/session/session-1.json", storage: true,
		},
		{
			name: "opencode sqlite member", agent: parser.AgentOpenCode,
			path: "/synthetic/opencode.db#session-1", sqliteVirtual: true,
		},
		{
			name: "kilo sqlite member", agent: parser.AgentKilo,
			path: "/synthetic/kilo.db#session-1", sqliteVirtual: true,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			assert.Equal(t, test.claude,
				ingest.IsClaudeFormatTranscript(test.agent, test.path))
			assert.Equal(t, test.storage,
				ingest.IsOpenCodeFormatStoragePath(test.agent, test.path))
			assert.Equal(t, test.sqliteVirtual,
				ingest.IsOpenCodeFormatSQLiteVirtualPath(test.agent, test.path))
		})
	}
}

func TestReconcileProviderHistoryClaudeRestoresSingleOccurrence(t *testing.T) {
	ts := time.Date(2026, 9, 11, 9, 0, 0, 0, time.UTC)
	tsStr := timeutil.Format(ts)
	otherTsStr := timeutil.Format(time.Date(2026, 9, 11, 10, 0, 0, 0, time.UTC))
	placeholder := "Full output saved to: /x/tool-results/a.txt"
	// Captured under a "keep" policy before this session's archive was
	// written under the live "drop" policy some cases below use.
	withImage := `[{"type":"input_image","image_url":"data:image/png;base64,aGVsbG8="}]`

	tests := []struct {
		name                 string
		priorTimestamp       string
		priorContent         string
		priorContentLength   int
		options              ingest.ContentOptions
		wantAction           ingest.HistoryAction
		wantPriorContributed bool
		check                func(t *testing.T, call db.ToolCall)
	}{
		{
			name: "plain restore", priorTimestamp: tsStr,
			priorContent: "full archived output", priorContentLength: len("full archived output"),
			wantAction: ingest.HistoryMerge, wantPriorContributed: true,
			check: func(t *testing.T, call db.ToolCall) {
				t.Helper()
				require.Len(t, call.ResultEvents, 1)
				assert.Equal(t, "full archived output", call.ResultEvents[0].Content)
				assert.Equal(t, len("full archived output"), call.ResultEvents[0].ContentLength)
				assert.Equal(t, "full archived output", call.ResultContent)
				assert.Equal(t, len("full archived output"), call.ResultContentLength)
			},
		},
		{
			// Accepted limit: when the archive held only a length
			// (ArchiveContentUsage/ArchiveContentTranscripts, or a blocked
			// category), restoration leaves the reparsed event alone rather
			// than reproducing "blank content, kept length" — that shape
			// already means something else (a deduped summary) to every
			// reader, so there's no way to restore just a length without
			// colliding with it. The placeholder stands and its length is
			// not recovered.
			name: "length only for blocked category: nothing to restore", priorTimestamp: tsStr,
			priorContent: "", priorContentLength: 500,
			options: ingest.ContentOptions{
				BlockedResultCategories: map[string]bool{"bash": true},
				ArchiveContent:          config.ArchiveContentUsage,
			},
			wantAction: ingest.HistoryReplace,
			check: func(t *testing.T, call db.ToolCall) {
				t.Helper()
				assert.Equal(t, placeholder, call.ResultEvents[0].Content)
			},
		},
		{
			name: "no unique match leaves it alone", priorTimestamp: otherTsStr,
			priorContent:       "archived under a different timestamp",
			priorContentLength: len("archived under a different timestamp"),
			wantAction:         ingest.HistoryReplace,
			check: func(t *testing.T, call db.ToolCall) {
				t.Helper()
				assert.Equal(t, placeholder, call.ResultEvents[0].Content)
			},
		},
		{
			name: "image policy reapplied after restore", priorTimestamp: tsStr,
			priorContent: withImage, priorContentLength: len(withImage),
			options:    ingest.ContentOptions{ToolResultImages: config.ToolResultImagesDrop},
			wantAction: ingest.HistoryMerge, wantPriorContributed: true,
			check: func(t *testing.T, call db.ToolCall) {
				t.Helper()
				assert.NotContains(t, call.ResultEvents[0].Content, "input_image")
				assert.NotContains(t, call.ResultEvents[0].Content, "aGVsbG8")
				assert.NotContains(t, call.ResultContent, "input_image")
				assert.NotContains(t, call.ResultContent, "aGVsbG8")
			},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			prior := &ingest.PriorSession{
				Messages: []db.Message{{
					Ordinal: 0, Role: "user", Timestamp: tc.priorTimestamp,
					ToolCalls: []db.ToolCall{{
						ToolUseID: "toolu_1", Category: "bash",
						ResultEvents: []db.ToolResultEvent{{
							ToolUseID: "toolu_1", Source: "tool_result", Timestamp: tc.priorTimestamp,
							Content: tc.priorContent, ContentLength: tc.priorContentLength,
						}},
					}},
				}},
			}
			candidate := ingest.Candidate{
				Session: db.Session{ID: "claude:session-1", Agent: string(parser.AgentClaude)},
				Messages: []db.Message{{
					Ordinal: 0, Role: "user", Timestamp: tsStr,
					ToolCalls: []db.ToolCall{{
						ToolUseID: "toolu_1", Category: "bash",
						ResultEvents: []db.ToolResultEvent{{
							ToolUseID: "toolu_1", Source: "tool_result", Timestamp: tsStr,
							Content: placeholder, ContentLength: len(placeholder),
						}},
					}},
				}},
				Parsed: parser.ParseResult{
					Session: parser.ParsedSession{
						ID: "session-1", Agent: parser.AgentClaude,
						File: parser.FileInfo{Path: "/synthetic/project/session-1.jsonl"},
					},
					Messages: []parser.ParsedMessage{{
						Ordinal: 0, Timestamp: ts,
						ToolResults: []parser.ParsedToolResult{{
							ToolUseID: "toolu_1", Source: "tool_result",
							PersistedOutputUnresolved: true,
						}},
					}},
				},
			}

			result, err := ingest.ReconcileProviderHistory(
				t.Context(), candidate, prior, tc.options,
			)
			require.NoError(t, err)
			assert.Equal(t, tc.wantAction, result.Action)
			assert.Equal(t, tc.wantPriorContributed, result.PriorContributed)
			tc.check(t, result.Candidate.Messages[0].ToolCalls[0])
		})
	}
}

func TestReconcileProviderHistoryClaudeRestoresOnlyFlaggedOccurrence(t *testing.T) {
	t1 := time.Date(2026, 9, 11, 9, 0, 0, 0, time.UTC)
	t2 := time.Date(2026, 9, 11, 9, 5, 0, 0, time.UTC)
	t1Str, t2Str := timeutil.Format(t1), timeutil.Format(t2)
	placeholder := "Full output saved to: /x/tool-results/a.txt"

	prior := &ingest.PriorSession{
		Messages: []db.Message{
			{
				Ordinal: 0, Role: "user", Timestamp: t1Str,
				ToolCalls: []db.ToolCall{{
					ToolUseID: "toolu_1", Category: "bash",
					ResultEvents: []db.ToolResultEvent{{
						ToolUseID: "toolu_1", Source: "tool_result", Timestamp: t1Str,
						Content: "archived first occurrence", ContentLength: len("archived first occurrence"),
					}},
				}},
			},
			{
				// A real archived counterpart at t2 with stale content. The
				// candidate's own t2 occurrence is unflagged (already
				// resolved with a correction), so this must never surface:
				// restoring it would silently undo a correction the current
				// parse already made.
				Ordinal: 1, Role: "user", Timestamp: t2Str,
				ToolCalls: []db.ToolCall{{
					ToolUseID: "toolu_1", Category: "bash",
					ResultEvents: []db.ToolResultEvent{{
						ToolUseID: "toolu_1", Source: "tool_result", Timestamp: t2Str,
						Content:       "stale archived second occurrence",
						ContentLength: len("stale archived second occurrence"),
					}},
				}},
			},
		},
	}
	candidate := ingest.Candidate{
		Session: db.Session{ID: "claude:session-1", Agent: string(parser.AgentClaude)},
		Messages: []db.Message{
			{
				Ordinal: 0, Role: "user", Timestamp: t1Str,
				ToolCalls: []db.ToolCall{{
					ToolUseID: "toolu_1", Category: "bash",
					ResultEvents: []db.ToolResultEvent{{
						ToolUseID: "toolu_1", Source: "tool_result", Timestamp: t1Str,
						Content: placeholder, ContentLength: len(placeholder),
					}},
				}},
			},
			{
				Ordinal: 1, Role: "user", Timestamp: t2Str,
				ToolCalls: []db.ToolCall{{
					ToolUseID: "toolu_1", Category: "bash",
					ResultEvents: []db.ToolResultEvent{{
						ToolUseID: "toolu_1", Source: "tool_result", Timestamp: t2Str,
						Content: "corrected retry output", ContentLength: len("corrected retry output"),
					}},
				}},
			},
		},
		Parsed: parser.ParseResult{
			Session: parser.ParsedSession{
				ID: "session-1", Agent: parser.AgentClaude,
				File: parser.FileInfo{Path: "/synthetic/project/session-1.jsonl"},
			},
			Messages: []parser.ParsedMessage{
				{
					Ordinal: 0, Timestamp: t1,
					ToolResults: []parser.ParsedToolResult{{
						ToolUseID: "toolu_1", Source: "tool_result",
						PersistedOutputUnresolved: true,
					}},
				},
				{
					Ordinal: 1, Timestamp: t2,
					ToolResults: []parser.ParsedToolResult{{
						ToolUseID: "toolu_1", Source: "tool_result",
						PersistedOutputUnresolved: false,
					}},
				},
			},
		},
	}

	result, err := ingest.ReconcileProviderHistory(
		t.Context(), candidate, prior, ingest.ContentOptions{},
	)
	require.NoError(t, err)
	assert.Equal(t, ingest.HistoryMerge, result.Action)
	require.Len(t, result.Candidate.Messages, 2)
	assert.Equal(t, "archived first occurrence",
		result.Candidate.Messages[0].ToolCalls[0].ResultEvents[0].Content)
	assert.Equal(t, "corrected retry output",
		result.Candidate.Messages[1].ToolCalls[0].ResultEvents[0].Content)
}

func TestReconcileProviderHistoryClaudeRestoreGuards(t *testing.T) {
	ts := time.Date(2026, 9, 11, 9, 0, 0, 0, time.UTC)
	tsStr := timeutil.Format(ts)
	placeholder := "Full output saved to: /x/tool-results/a.txt"
	event := func(id, content string, length int) db.ToolResultEvent {
		return db.ToolResultEvent{
			ToolUseID: id, Source: "tool_result", Timestamp: tsStr,
			Content: content, ContentLength: length,
		}
	}
	flaggedResult := parser.ParsedToolResult{
		ToolUseID: "toolu_1", Source: "tool_result",
		PersistedOutputUnresolved: true,
	}
	prior := &ingest.PriorSession{Messages: []db.Message{{
		Ordinal: 0, Role: "user", Timestamp: tsStr,
		ToolCalls: []db.ToolCall{{
			ToolUseID: "toolu_1", Category: "bash",
			ResultEvents: []db.ToolResultEvent{
				event("toolu_1", "full archived output", len("full archived output")),
			},
		}},
	}}}

	tests := []struct {
		name    string
		calls   []db.ToolCall
		options ingest.ContentOptions
		check   func(t *testing.T, calls []db.ToolCall)
	}{
		{
			name: "two current events sharing one identity are not restored",
			calls: []db.ToolCall{
				{ToolUseID: "toolu_1", Category: "bash", ResultEvents: []db.ToolResultEvent{
					event("toolu_1", placeholder, len(placeholder)),
				}},
				{ToolUseID: "toolu_1", Category: "bash", ResultEvents: []db.ToolResultEvent{
					event("toolu_1", placeholder, len(placeholder)),
				}},
			},
			check: func(t *testing.T, calls []db.ToolCall) {
				t.Helper()
				for _, call := range calls {
					assert.Equal(t, placeholder, call.ResultEvents[0].Content)
				}
			},
		},
		{
			name: "restore leaves an unrelated blocked call's length alone",
			calls: []db.ToolCall{
				{ToolUseID: "toolu_1", Category: "bash", ResultEvents: []db.ToolResultEvent{
					event("toolu_1", placeholder, len(placeholder)),
				}},
				{
					ToolUseID: "toolu_2", Category: "Read",
					ResultContentLength: 300,
					ResultEvents: []db.ToolResultEvent{
						event("toolu_2", "", 300),
					},
				},
			},
			options: ingest.ContentOptions{
				BlockedResultCategories: map[string]bool{"Read": true},
			},
			check: func(t *testing.T, calls []db.ToolCall) {
				t.Helper()
				assert.Equal(t, "full archived output", calls[0].ResultEvents[0].Content)
				assert.Equal(t, 300, calls[1].ResultContentLength)
				assert.Empty(t, calls[1].ResultContent)
				assert.Empty(t, calls[1].ResultEvents[0].Content)
			},
		},
		{
			name: "restore under the drop-images policy recomputes the returned call",
			calls: []db.ToolCall{
				{ToolUseID: "toolu_1", Category: "bash", ResultEvents: []db.ToolResultEvent{
					event("toolu_1", placeholder, len(placeholder)),
				}},
			},
			options: ingest.ContentOptions{
				ToolResultImages: config.ToolResultImagesDrop,
			},
			check: func(t *testing.T, calls []db.ToolCall) {
				t.Helper()
				assert.Equal(t, "full archived output", calls[0].ResultEvents[0].Content)
				assert.Equal(t, "full archived output", calls[0].ResultContent)
				assert.Equal(t, len("full archived output"), calls[0].ResultContentLength)
			},
		},
		{
			name: "restore on a blocked call keeps its pre-reconcile length",
			calls: []db.ToolCall{
				{
					ToolUseID: "toolu_1", Category: "Read",
					ResultContentLength: 777,
					ResultEvents: []db.ToolResultEvent{
						event("toolu_1", placeholder, len(placeholder)),
						{
							ToolUseID: "toolu_1", Source: "tool_result",
							Timestamp: timeutil.Format(ts.Add(time.Second)),
							Content:   "", ContentLength: 777,
						},
					},
				},
			},
			options: ingest.ContentOptions{
				BlockedResultCategories: map[string]bool{"Read": true},
			},
			check: func(t *testing.T, calls []db.ToolCall) {
				t.Helper()
				assert.Equal(t, 777, calls[0].ResultContentLength)
				assert.Empty(t, calls[0].ResultContent)
				for _, ev := range calls[0].ResultEvents {
					assert.Empty(t, ev.Content)
				}
			},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			candidate := ingest.Candidate{
				Session: db.Session{ID: "claude:session-1", Agent: string(parser.AgentClaude)},
				Messages: []db.Message{{
					Ordinal: 0, Role: "user", Timestamp: tsStr, ToolCalls: tc.calls,
				}},
				Parsed: parser.ParseResult{
					Session: parser.ParsedSession{
						ID: "session-1", Agent: parser.AgentClaude,
						File: parser.FileInfo{Path: "/synthetic/project/session-1.jsonl"},
					},
					Messages: []parser.ParsedMessage{{
						Ordinal: 0, Timestamp: ts,
						ToolResults: []parser.ParsedToolResult{flaggedResult},
					}},
				},
			}
			result, err := ingest.ReconcileProviderHistory(
				t.Context(), candidate, prior, tc.options,
			)
			require.NoError(t, err)
			tc.check(t, result.Candidate.Messages[0].ToolCalls)
		})
	}
}

func openCodeHistoryCandidate(hash, content string) ingest.Candidate {
	return ingest.Candidate{
		Session: db.Session{
			ID: "opencode:session-1", Agent: string(parser.AgentOpenCode),
		},
		Messages: []db.Message{{
			Ordinal: 0, Role: "assistant", SourceUUID: "message-1",
			Content: content, ContentLength: len(content),
		}},
		Parsed: parser.ParseResult{Session: parser.ParsedSession{
			ID: "session-1", Agent: parser.AgentOpenCode,
			File: parser.FileInfo{
				Path: "/synthetic/storage/session/session-1.json", Hash: hash,
			},
		}},
	}
}

func TestReconcileProviderHistoryTruncatedClaude(t *testing.T) {
	t.Parallel()
	const path = "/synthetic/project/session-1.jsonl"
	msg := func(ord int, role, uuid, parentUUID, claudeMsgID, ts, text string, outTokens int) db.Message {
		m := db.Message{
			SessionID:        "session-1",
			Ordinal:          ord,
			Role:             role,
			Content:          text,
			ContentLength:    len(text),
			Timestamp:        ts,
			SourceUUID:       uuid,
			SourceParentUUID: parentUUID,
			ClaudeMessageID:  claudeMsgID,
		}
		if outTokens > 0 {
			m.OutputTokens = outTokens
			m.HasOutputTokens = true
			m.Model = "claude-sonnet-4-20250514"
		}
		return m
	}

	u1 := msg(0, "user", "u1", "", "", "2026-01-01T00:00:00Z", "first", 0)
	a1 := msg(1, "assistant", "a1", "u1", "m1", "2026-01-01T00:00:01Z", "answer", 10)
	u2 := msg(2, "user", "u2", "a1", "", "2026-01-01T00:00:02Z", "second", 0)
	a2 := msg(3, "assistant", "a2", "u2", "m2", "2026-01-01T00:00:03Z", "second reply", 10)
	a1Part := msg(1, "assistant", "a1-part", "u1", "m1", "2026-01-01T00:00:01Z", "partial", 10)
	a1Full := msg(1, "assistant", "a1-full", "a1-part", "m1", "2026-01-01T00:00:02Z", "partial", 20)
	a1Longer := msg(1, "assistant", "a1-long", "a1-part", "m1", "2026-01-01T00:00:02Z", "partial and more", 20)

	priorFour := &ingest.PriorSession{
		Session: db.Session{
			ID: "session-1", Agent: string(parser.AgentClaude),
			MessageCount: 4, FileSize: new(int64(800)),
		},
		Messages: []db.Message{u1, a1, u2, a2},
	}

	projectFor := func(policy config.ArchiveContent, msgs []db.Message) []db.Message {
		_, projected := db.ProjectSessionForStoragePolicy(
			db.Session{Agent: string(parser.AgentClaude)}, msgs, policy,
		)
		return projected
	}

	a1Tool := msg(
		1, "assistant", "a1-tool", "u1", "m1", "2026-01-01T00:00:01Z",
		"Checking\n[Bash]\n$ echo secretarg", 10,
	)
	a1Tool.HasToolUse = true
	a1Tool.ToolCalls = []db.ToolCall{{
		ToolUseID: "tu1", ToolName: "Bash", Category: "Bash",
		InputJSON: `{"command":"echo secretarg"}`,
		Rendering: "[Bash]\n$ echo secretarg",
	}}
	priorTranscriptsMsgs := projectFor(
		config.ArchiveContentTranscripts, []db.Message{u1, a1Tool, u2, a2},
	)
	require.NotEqual(t, a1Tool.Content, priorTranscriptsMsgs[1].Content)

	priorUsageFourMsgs := projectFor(
		config.ArchiveContentUsage, []db.Message{u1, a1, u2, a2},
	)
	require.Empty(t, priorUsageFourMsgs[1].Content)
	require.NotEqual(t, u1.SourceType, priorUsageFourMsgs[0].SourceType)

	priorUsagePartMsgs := projectFor(
		config.ArchiveContentUsage, []db.Message{u1, a1Part},
	)

	a1ToolResultArchived := msg(
		1, "assistant", "a1-res", "u1", "", "2026-01-01T00:00:01Z",
		"[Bash]", 10,
	)
	a1ToolResultArchived.HasToolUse = true
	a1ToolResultArchived.ToolCalls = []db.ToolCall{{
		ToolUseID: "tu-res", ToolName: "Bash", Category: "Bash",
		ResultContent: "archived tool output",
	}}
	a1ToolResultMissing := msg(
		1, "assistant", "a1-res", "u1", "", "2026-01-01T00:00:01Z",
		"[Bash]", 10,
	)
	a1ToolResultMissing.HasToolUse = true
	a1ToolResultMissing.ToolCalls = []db.ToolCall{{
		ToolUseID: "tu-res", ToolName: "Bash", Category: "Bash",
	}}

	wsMsg := func(ord int, uuid, parentUUID, toolUseID, ts string, searches int) db.Message {
		m := msg(ord, "assistant", uuid, parentUUID, "m-ws", ts, "[WebSearch]", 5)
		m.HasToolUse = true
		m.ToolCalls = []db.ToolCall{{
			ToolUseID: toolUseID, ToolName: "WebSearch", Category: "Tool",
		}}
		m.TokenUsage = []byte(
			`{"input_tokens":10,"output_tokens":5,"server_tool_use":{"web_search_requests":` +
				string(rune('0'+searches)) + `}}`,
		)
		return m
	}
	a1WS5 := wsMsg(1, "a1-ws", "u1", "tu-ws1", "2026-01-01T00:00:01Z", 5)
	a2WS5 := wsMsg(2, "a2-ws", "u-res1", "tu-ws2", "2026-01-01T00:00:02Z", 5)
	a1WS2 := wsMsg(1, "a1-ws", "u1", "tu-ws1", "2026-01-01T00:00:01Z", 2)
	a2WS2 := wsMsg(2, "a2-ws", "u-res1", "tu-ws2", "2026-01-01T00:00:02Z", 2)

	tests := []struct {
		name       string
		prior      *ingest.PriorSession
		candidate  []db.Message
		fileSize   int64
		truncated  bool
		options    ingest.ContentOptions
		wantAction ingest.HistoryAction
		wantPrior  bool
	}{
		{
			name:       "preserves shorter unchanged prefix",
			prior:      priorFour,
			candidate:  []db.Message{u1, a1},
			fileSize:   420,
			truncated:  true,
			wantAction: ingest.HistoryPreserve,
			wantPrior:  true,
		},
		{
			name:       "preserves empty truncated parse over archived messages",
			prior:      priorFour,
			candidate:  nil,
			fileSize:   32,
			truncated:  true,
			wantAction: ingest.HistoryPreserve,
			wantPrior:  true,
		},
		{
			name: "preserves shorter prefix ending in earlier streaming chunk",
			prior: &ingest.PriorSession{
				Session: db.Session{
					ID: "session-1", Agent: string(parser.AgentClaude),
					MessageCount: 4, FileSize: new(int64(900)),
				},
				Messages: []db.Message{u1, a1Longer, u2, a2},
			},
			candidate:  []db.Message{u1, a1Part},
			fileSize:   350,
			truncated:  true,
			wantAction: ingest.HistoryPreserve,
			wantPrior:  true,
		},
		{
			name: "preserves equal count when truncated rewrite shrinks file mid-reply",
			prior: &ingest.PriorSession{
				Session: db.Session{
					ID: "session-1", Agent: string(parser.AgentClaude),
					MessageCount: 2, FileSize: new(int64(600)),
				},
				Messages: []db.Message{u1, a1Full},
			},
			candidate:  []db.Message{u1, a1Part},
			fileSize:   350,
			truncated:  true,
			wantAction: ingest.HistoryPreserve,
			wantPrior:  true,
		},
		{
			name: "accepts equal count when tail chunk is newer with larger file",
			prior: &ingest.PriorSession{
				Session: db.Session{
					ID: "session-1", Agent: string(parser.AgentClaude),
					MessageCount: 2, FileSize: new(int64(350)),
				},
				Messages: []db.Message{u1, a1Part},
			},
			candidate:  []db.Message{u1, a1Full},
			fileSize:   632,
			truncated:  true,
			wantAction: ingest.HistoryReplace,
			wantPrior:  false,
		},
		{
			name: "accepts equal count when tail message is identical and file grew",
			prior: &ingest.PriorSession{
				Session: db.Session{
					ID: "session-1", Agent: string(parser.AgentClaude),
					MessageCount: 2, FileSize: new(int64(400)),
				},
				Messages: []db.Message{u1, a1},
			},
			candidate:  []db.Message{u1, a1},
			fileSize:   432,
			truncated:  true,
			wantAction: ingest.HistoryReplace,
			wantPrior:  false,
		},
		{
			name: "accepts truncated parse with more messages than archive",
			prior: &ingest.PriorSession{
				Session: db.Session{
					ID: "session-1", Agent: string(parser.AgentClaude),
					MessageCount: 2, FileSize: new(int64(400)),
				},
				Messages: []db.Message{u1, a1},
			},
			candidate:  []db.Message{u1, a1, u2},
			fileSize:   632,
			truncated:  true,
			wantAction: ingest.HistoryReplace,
			wantPrior:  false,
		},
		{
			name:  "accepts truncated parse with diverged prefix",
			prior: priorFour,
			candidate: []db.Message{
				u1, a1,
				msg(2, "user", "u2-alt", "a1", "", "2026-01-01T00:00:02Z", "branched prompt", 0),
			},
			fileSize:   600,
			truncated:  true,
			wantAction: ingest.HistoryReplace,
			wantPrior:  false,
		},
		{
			name:       "accepts complete shorter edit",
			prior:      priorFour,
			candidate:  []db.Message{u1, a1},
			fileSize:   400,
			truncated:  false,
			wantAction: ingest.HistoryReplace,
			wantPrior:  false,
		},
		{
			name: "preserves truncated prefix in transcripts archive with redacted tool args",
			prior: &ingest.PriorSession{
				Session: db.Session{
					ID: "session-1", Agent: string(parser.AgentClaude),
					MessageCount: 4, FileSize: new(int64(900)),
				},
				Messages: priorTranscriptsMsgs,
			},
			candidate:  []db.Message{u1, a1Tool},
			fileSize:   420,
			truncated:  true,
			options:    ingest.ContentOptions{ArchiveContent: config.ArchiveContentTranscripts},
			wantAction: ingest.HistoryPreserve,
			wantPrior:  true,
		},
		{
			name: "accepts complete edit in transcripts archive without mutating candidate",
			prior: &ingest.PriorSession{
				Session: db.Session{
					ID: "session-1", Agent: string(parser.AgentClaude),
					MessageCount: 4, FileSize: new(int64(900)),
				},
				Messages: priorTranscriptsMsgs,
			},
			candidate:  []db.Message{u1, a1Tool},
			fileSize:   420,
			truncated:  false,
			options:    ingest.ContentOptions{ArchiveContent: config.ArchiveContentTranscripts},
			wantAction: ingest.HistoryReplace,
			wantPrior:  false,
		},
		{
			name: "preserves equal count when rewrite cuts inside final tool_result without message id",
			prior: &ingest.PriorSession{
				Session: db.Session{
					ID: "session-1", Agent: string(parser.AgentClaude),
					MessageCount: 2, FileSize: new(int64(700)),
				},
				Messages: []db.Message{u1, a1ToolResultArchived},
			},
			candidate:  []db.Message{u1, a1ToolResultMissing},
			fileSize:   450,
			truncated:  true,
			wantAction: ingest.HistoryPreserve,
			wantPrior:  true,
		},
		{
			name: "preserves split WebSearch response cut inside later search result",
			prior: &ingest.PriorSession{
				Session: db.Session{
					ID: "session-1", Agent: string(parser.AgentClaude),
					MessageCount: 3, FileSize: new(int64(900)),
				},
				Messages: []db.Message{u1, a1WS5, a2WS5},
			},
			candidate:  []db.Message{u1, a1WS2, a2WS2},
			fileSize:   650,
			truncated:  true,
			wantAction: ingest.HistoryPreserve,
			wantPrior:  true,
		},
		{
			name: "preserves split WebSearch response followed by later turns",
			prior: &ingest.PriorSession{
				Session: db.Session{
					ID: "session-1", Agent: string(parser.AgentClaude),
					MessageCount: 5, FileSize: new(int64(1200)),
				},
				Messages: []db.Message{u1, a1WS5, a2WS5, u2, a2},
			},
			candidate:  []db.Message{u1, a1WS2, a2WS2},
			fileSize:   650,
			truncated:  true,
			wantAction: ingest.HistoryPreserve,
			wantPrior:  true,
		},
		{
			name: "accepts newer higher WebSearch count on growing file",
			prior: &ingest.PriorSession{
				Session: db.Session{
					ID: "session-1", Agent: string(parser.AgentClaude),
					MessageCount: 3, FileSize: new(int64(650)),
				},
				Messages: []db.Message{u1, a1WS2, a2WS2},
			},
			candidate:  []db.Message{u1, a1WS5, a2WS5},
			fileSize:   920,
			truncated:  true,
			wantAction: ingest.HistoryReplace,
			wantPrior:  false,
		},
		{
			name: "accepts diverged higher WebSearch count on shorter prefix",
			prior: &ingest.PriorSession{
				Session: db.Session{
					ID: "session-1", Agent: string(parser.AgentClaude),
					MessageCount: 5, FileSize: new(int64(1200)),
				},
				Messages: []db.Message{u1, a1WS2, a2WS2, u2, a2},
			},
			candidate:  []db.Message{u1, a1WS5, a2WS5},
			fileSize:   650,
			truncated:  true,
			wantAction: ingest.HistoryReplace,
			wantPrior:  false,
		},
		{
			name: "preserves truncated prefix in usage-only archive",
			prior: &ingest.PriorSession{
				Session: db.Session{
					ID: "session-1", Agent: string(parser.AgentClaude),
					MessageCount: 4, FileSize: new(int64(800)),
				},
				Messages: priorUsageFourMsgs,
			},
			candidate:  []db.Message{u1, a1},
			fileSize:   420,
			truncated:  true,
			options:    ingest.ContentOptions{ArchiveContent: config.ArchiveContentUsage},
			wantAction: ingest.HistoryPreserve,
			wantPrior:  true,
		},
		{
			name: "accepts newer usage in usage-only archive",
			prior: &ingest.PriorSession{
				Session: db.Session{
					ID: "session-1", Agent: string(parser.AgentClaude),
					MessageCount: 2, FileSize: new(int64(350)),
				},
				Messages: priorUsagePartMsgs,
			},
			candidate:  []db.Message{u1, a1Full},
			fileSize:   632,
			truncated:  true,
			options:    ingest.ContentOptions{ArchiveContent: config.ArchiveContentUsage},
			wantAction: ingest.HistoryReplace,
			wantPrior:  false,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			candidate := ingest.Candidate{
				Session: db.Session{
					ID:          "session-1",
					Agent:       string(parser.AgentClaude),
					IsTruncated: tc.truncated,
					FileSize:    new(tc.fileSize),
				},
				Messages: tc.candidate,
				Parsed: parser.ParseResult{
					Session: parser.ParsedSession{
						ID:          "session-1",
						Agent:       parser.AgentClaude,
						IsTruncated: tc.truncated,
						File:        parser.FileInfo{Path: path, Size: tc.fileSize},
					},
				},
			}
			got, err := ingest.ReconcileProviderHistory(
				t.Context(), candidate, tc.prior, tc.options,
			)
			require.NoError(t, err)
			assert.Equal(t, tc.wantAction, got.Action)
			assert.Equal(t, tc.wantPrior, got.PriorContributed)
			if tc.wantAction == ingest.HistoryPreserve {
				assert.Equal(t, tc.prior.Messages, got.Candidate.Messages)
			} else {
				assert.Equal(t, tc.candidate, got.Candidate.Messages)
			}
		})
	}
}

func TestAntigravityRetainsTranscriptUsageAndMetadata(t *testing.T) {
	for _, fidelity := range []string{parser.TranscriptFidelityFull, parser.TranscriptFidelitySummary} {
		t.Run(fidelity, func(t *testing.T) {
			start, end := "2026-01-01T00:00:00Z", "2026-01-02T00:00:00Z"
			prior := &ingest.PriorSession{
				Session:     db.Session{TranscriptFidelity: fidelity, FirstMessage: new("original prompt"), StartedAt: &start, EndedAt: &end},
				Messages:    []db.Message{{Ordinal: 0, Role: "user", Content: "original prompt"}, {Ordinal: 1, Role: "assistant", Content: "same reply", Timestamp: start}, {Ordinal: 2, Role: "assistant", Content: "same reply", Timestamp: end}},
				UsageEvents: []db.UsageEvent{{DedupKey: "first", MessageOrdinal: new(1), Source: "turn", OutputTokens: 10}},
			}
			candidate := ingest.Candidate{
				Session:  db.Session{ID: "antigravity-cli:one", Agent: string(parser.AgentAntigravityCLI), SessionName: new("fresh title"), FirstMessage: new("fallback prompt"), StartedAt: new(end)},
				Messages: []db.Message{{Ordinal: 0, Role: "assistant", Content: "same reply", Timestamp: end}},
				Parsed:   parser.ParseResult{Session: parser.ParsedSession{Agent: parser.AgentAntigravityCLI, TranscriptFidelity: parser.TranscriptFidelitySummary}, UsageEvents: []parser.ParsedUsageEvent{{DedupKey: "second", MessageOrdinal: new(0), Source: "turn", OutputTokens: 20}}},
			}
			for _, missing := range []bool{false, true} {
				if missing {
					candidate.Parsed.UsageEvents = nil
				}
				got, err := ingest.ReconcileProviderHistory(t.Context(), candidate, prior, ingest.ContentOptions{})
				require.NoError(t, err)
				assert.Equal(t, ingest.HistoryMerge, got.Action)
				assert.Equal(t, prior.Messages, got.Candidate.Messages)
				assert.Equal(t, prior.Session.FirstMessage, got.Candidate.Session.FirstMessage)
				assert.Equal(t, prior.Session.StartedAt, got.Candidate.Session.StartedAt)
				assert.Equal(t, prior.Session.EndedAt, got.Candidate.Session.EndedAt)
				assert.Equal(t, new("fresh title"), got.Candidate.Session.SessionName)
				if missing {
					require.Len(t, got.Candidate.Parsed.UsageEvents, 1)
					assert.Equal(t, "first", got.Candidate.Parsed.UsageEvents[0].DedupKey)
				} else {
					require.Len(t, got.Candidate.Parsed.UsageEvents, 2)
					assert.Equal(t, new(2), got.Candidate.Parsed.UsageEvents[0].MessageOrdinal)
				}
			}
		})
	}
}

func TestAntigravityRepeatedReplyUsageOrdinals(t *testing.T) {
	prior := &ingest.PriorSession{Session: db.Session{TranscriptFidelity: parser.TranscriptFidelityFull}, Messages: []db.Message{{Ordinal: 1, Role: "assistant", Content: "same"}, {Ordinal: 3, Role: "assistant", Content: "same"}}}
	for _, count := range []int{1, 2} {
		candidate := ingest.Candidate{Parsed: parser.ParseResult{Session: parser.ParsedSession{Agent: parser.AgentAntigravityCLI, TranscriptFidelity: parser.TranscriptFidelitySummary}}}
		for i := range count {
			candidate.Messages = append(candidate.Messages, db.Message{Ordinal: i, Role: "assistant", Content: "same"})
			candidate.Parsed.UsageEvents = append(candidate.Parsed.UsageEvents, parser.ParsedUsageEvent{MessageOrdinal: new(i)})
		}
		got, err := ingest.ReconcileProviderHistory(t.Context(), candidate, prior, ingest.ContentOptions{})
		require.NoError(t, err)
		if count == 1 {
			assert.Equal(t, new(1), got.Candidate.Parsed.UsageEvents[0].MessageOrdinal)
		} else {
			assert.Equal(t, new(1), got.Candidate.Parsed.UsageEvents[0].MessageOrdinal)
			assert.Equal(t, new(3), got.Candidate.Parsed.UsageEvents[1].MessageOrdinal)
		}
	}
}

func TestAntigravitySidecarUsageWithoutDedupKeys(t *testing.T) {
	prior := &ingest.PriorSession{
		Session:     db.Session{TranscriptFidelity: parser.TranscriptFidelityFull},
		Messages:    []db.Message{{Role: "assistant", Content: "saved reply"}},
		UsageEvents: []db.UsageEvent{{Source: "sidecar", Model: "model", OccurredAt: "2026-01-01T00:00:00Z", OutputTokens: 10}, {Source: "sidecar", Model: "model", OccurredAt: "2026-01-02T00:00:00Z", OutputTokens: 20}},
	}
	candidate := ingest.Candidate{Parsed: parser.ParseResult{Session: parser.ParsedSession{Agent: parser.AgentAntigravityCLI, TranscriptFidelity: parser.TranscriptFidelitySummary}, UsageEvents: []parser.ParsedUsageEvent{{Source: "sidecar", Model: "model", OccurredAt: "2026-01-02T00:00:00Z", OutputTokens: 21}}}}
	got, err := ingest.ReconcileProviderHistory(t.Context(), candidate, prior, ingest.ContentOptions{})
	require.NoError(t, err)
	require.Len(t, got.Candidate.Parsed.UsageEvents, 2)
	assert.Equal(t, 31, got.Candidate.Session.TotalOutputTokens)
}

func TestAntigravityPartialRetainsNewTurnAndBlocksSavedResults(t *testing.T) {
	prior := &ingest.PriorSession{Session: db.Session{TranscriptFidelity: parser.TranscriptFidelityFull}, Messages: []db.Message{
		{Ordinal: 0, Role: "assistant", Content: "old", Timestamp: "2026-01-01T00:00:00Z", ToolCalls: []db.ToolCall{{Category: "bash", ResultContent: "secret", ResultEvents: []db.ToolResultEvent{{Content: "detail"}}}}},
		{Ordinal: 1, Role: "assistant", SourceUUID: "brain-artifact:task.md", Content: "artifact"},
	}}
	candidate := ingest.Candidate{Messages: []db.Message{{Role: "user", Content: "new", Timestamp: "2026-01-02T00:00:00Z"}}, Parsed: parser.ParseResult{Session: parser.ParsedSession{Agent: parser.AgentAntigravityCLI, TranscriptFidelity: parser.TranscriptFidelitySummary}}}
	got, err := ingest.ReconcileProviderHistory(t.Context(), candidate, prior, ingest.ContentOptions{BlockedResultCategories: map[string]bool{"bash": true}})
	require.NoError(t, err)
	require.Len(t, got.Candidate.Messages, 3)
	for _, msg := range got.Candidate.Messages {
		if msg.Content == "old" {
			require.Len(t, msg.ToolCalls, 1)
			assert.Empty(t, msg.ToolCalls[0].ResultContent)
			assert.Equal(t, 6, msg.ToolCalls[0].ResultContentLength)
			assert.Empty(t, msg.ToolCalls[0].ResultEvents[0].Content)
			assert.Equal(t, 6, msg.ToolCalls[0].ResultEvents[0].ContentLength)
		}
	}
}

func TestAntigravityLegacyArtifactAndUsage(t *testing.T) {
	for _, fidelity := range []string{parser.TranscriptFidelityFull, parser.TranscriptFidelitySummary} {
		t.Run(fidelity, func(t *testing.T) {
			prior := &ingest.PriorSession{
				Session:     db.Session{TranscriptFidelity: fidelity},
				Messages:    []db.Message{{Ordinal: 0, Role: "assistant", Content: "[TASK — task.md]\nnew body"}},
				UsageEvents: []db.UsageEvent{{Source: "generation", Model: "model", OccurredAt: "2026-01-01T00:00:00Z", OutputTokens: 10}, {Source: "generation", Model: "model", OccurredAt: "2026-01-02T00:00:00Z", OutputTokens: 20}},
			}
			candidate := ingest.Candidate{
				Messages: []db.Message{{Ordinal: 0, Role: "assistant", SourceUUID: "brain-artifact:task.md", Content: "[TASK — task.md]\nnew body"}},
				Parsed:   parser.ParseResult{Session: parser.ParsedSession{Agent: parser.AgentAntigravityCLI, TranscriptFidelity: parser.TranscriptFidelitySummary}, UsageEvents: []parser.ParsedUsageEvent{{Source: "generation", DedupKey: "antigravity-generation:2", Model: "model", OccurredAt: "2026-01-02T00:00:00Z", OutputTokens: 20}}},
			}
			got, err := ingest.ReconcileProviderHistory(t.Context(), candidate, prior, ingest.ContentOptions{})
			require.NoError(t, err)
			require.Len(t, got.Candidate.Messages, 2)
			assert.Equal(t, candidate.Messages[0].SourceUUID, got.Candidate.Messages[1].SourceUUID)
			require.Len(t, got.Candidate.Parsed.UsageEvents, 2)
			assert.Equal(t, 30, got.Candidate.Session.TotalOutputTokens)
		})
	}
}

func TestAntigravityPartialCombinesMessagesAndUsage(t *testing.T) {
	for _, extra := range []int{0, 1, 2} {
		t.Run(strconv.Itoa(extra), func(t *testing.T) {
			prior := &ingest.PriorSession{
				Session:     db.Session{TranscriptFidelity: parser.TranscriptFidelitySummary},
				Messages:    []db.Message{{Ordinal: 0, Role: "user", Content: "old prompt"}, {Ordinal: 1, Role: "assistant", Content: "old reply"}},
				UsageEvents: []db.UsageEvent{{Source: "generation", Model: "model", OccurredAt: "2026-01-01T00:00:00Z", OutputTokens: 10}, {Source: "generation", Model: "model", OccurredAt: "2026-01-02T00:00:00Z", OutputTokens: 20}},
			}
			candidate := ingest.Candidate{Parsed: parser.ParseResult{Session: parser.ParsedSession{Agent: parser.AgentAntigravityCLI, TranscriptFidelity: parser.TranscriptFidelitySummary}, UsageEvents: []parser.ParsedUsageEvent{{Source: "sidecar", Model: "model", OccurredAt: "2026-01-02T00:00:00Z", OutputTokens: 20}}}}
			candidate.Messages = append(candidate.Messages, db.Message{Ordinal: 0, Role: "assistant", Content: "new reply"})
			for i := range extra {
				candidate.Messages = append(candidate.Messages, db.Message{Ordinal: i + 1, Role: "user", Content: fmt.Sprintf("new prompt %d", i)})
			}
			got, err := ingest.ReconcileProviderHistory(t.Context(), candidate, prior, ingest.ContentOptions{})
			require.NoError(t, err)
			assert.Len(t, got.Candidate.Messages, 3+extra)
			assert.Equal(t, "new reply", got.Candidate.Messages[2].Content)
			require.Len(t, got.Candidate.Parsed.UsageEvents, 2)
			assert.Equal(t, 30, got.Candidate.Session.TotalOutputTokens)
		})
	}
}

func TestAntigravityRecoveryOrdersMessagesAndUsage(t *testing.T) {
	prior := &ingest.PriorSession{Session: db.Session{TranscriptFidelity: parser.TranscriptFidelitySummary}, Messages: []db.Message{{Ordinal: 0, Role: "assistant", Content: "newer", Timestamp: "2026-01-02T00:00:00Z"}}, UsageEvents: []db.UsageEvent{{DedupKey: "newer", MessageOrdinal: new(0), OutputTokens: 20}}}
	candidate := ingest.Candidate{Parsed: parser.ParseResult{Session: parser.ParsedSession{Agent: parser.AgentAntigravityCLI, TranscriptFidelity: parser.TranscriptFidelitySummary}, UsageEvents: []parser.ParsedUsageEvent{{DedupKey: "older", MessageOrdinal: new(0), OutputTokens: 10}}}, Messages: []db.Message{{Ordinal: 0, Role: "assistant", Content: "older", Timestamp: "2026-01-01T00:00:00Z"}}}
	got, err := ingest.ReconcileProviderHistory(t.Context(), candidate, prior, ingest.ContentOptions{})
	require.NoError(t, err)
	require.Len(t, got.Candidate.Messages, 2)
	assert.Equal(t, "older", got.Candidate.Messages[0].Content)
	assert.Equal(t, "newer", got.Candidate.Messages[1].Content)
	assert.Equal(t, new(0), got.Candidate.Parsed.UsageEvents[0].MessageOrdinal)
	assert.Equal(t, new(1), got.Candidate.Parsed.UsageEvents[1].MessageOrdinal)
}

func TestAntigravityGenerationIdentityIgnoresSourceTimestamp(t *testing.T) {
	prior := &ingest.PriorSession{Session: db.Session{TranscriptFidelity: parser.TranscriptFidelitySummary}, Messages: []db.Message{{Role: "assistant", Content: "reply"}}, UsageEvents: []db.UsageEvent{{DedupKey: "antigravity-generation:2", Source: "generation", OccurredAt: "2026-01-01T00:00:02Z", OutputTokens: 20}}}
	candidate := ingest.Candidate{Parsed: parser.ParseResult{Session: parser.ParsedSession{Agent: parser.AgentAntigravityCLI, TranscriptFidelity: parser.TranscriptFidelitySummary}, UsageEvents: []parser.ParsedUsageEvent{{DedupKey: "antigravity-generation:2", Source: "sidecar", OccurredAt: "2026-01-01T00:00:01Z", OutputTokens: 21}}}}
	got, err := ingest.ReconcileProviderHistory(t.Context(), candidate, prior, ingest.ContentOptions{})
	require.NoError(t, err)
	require.Len(t, got.Candidate.Parsed.UsageEvents, 1)
	assert.Equal(t, 21, got.Candidate.Session.TotalOutputTokens)
}

func TestAntigravityArtifactRefreshReplacesSavedArtifact(t *testing.T) {
	prior := &ingest.PriorSession{Session: db.Session{TranscriptFidelity: parser.TranscriptFidelitySummary}, Messages: []db.Message{{Ordinal: 0, Role: "assistant", SourceUUID: "brain-artifact:task.md", Content: "old task", Timestamp: "2026-01-01T00:00:00Z"}}}
	candidate := ingest.Candidate{Parsed: parser.ParseResult{Session: parser.ParsedSession{Agent: parser.AgentAntigravityCLI, TranscriptFidelity: parser.TranscriptFidelitySummary}}, Messages: []db.Message{{Ordinal: 0, Role: "assistant", SourceUUID: "brain-artifact:task.md", Content: "updated task", Timestamp: "2026-01-02T00:00:00Z"}}}
	got, err := ingest.ReconcileProviderHistory(t.Context(), candidate, prior, ingest.ContentOptions{})
	require.NoError(t, err)
	require.Len(t, got.Candidate.Messages, 1)
	assert.Equal(t, "updated task", got.Candidate.Messages[0].Content)
}

func TestAntigravityPreservesAmbiguousArtifactReply(t *testing.T) {
	prior := &ingest.PriorSession{Session: db.Session{TranscriptFidelity: parser.TranscriptFidelitySummary}, Messages: []db.Message{{Ordinal: 0, Role: "assistant", Content: "[TASK — task.md]\nordinary reply"}}}
	candidate := ingest.Candidate{Parsed: parser.ParseResult{Session: parser.ParsedSession{Agent: parser.AgentAntigravityCLI, TranscriptFidelity: parser.TranscriptFidelitySummary}}, Messages: []db.Message{{Ordinal: 0, Role: "assistant", SourceUUID: "brain-artifact:task.md", Content: "[TASK — task.md]\nartifact"}}}
	got, err := ingest.ReconcileProviderHistory(t.Context(), candidate, prior, ingest.ContentOptions{})
	require.NoError(t, err)
	require.Len(t, got.Candidate.Messages, 2)
	assert.Equal(t, prior.Messages[0].Content, got.Candidate.Messages[0].Content)
}

func TestAntigravityUsageReservesExactKey(t *testing.T) {
	prior := &ingest.PriorSession{Session: db.Session{TranscriptFidelity: parser.TranscriptFidelitySummary}, Messages: []db.Message{{Role: "assistant", Content: "reply"}}, UsageEvents: []db.UsageEvent{{Model: "model", OccurredAt: "2026-01-01T00:00:00Z", OutputTokens: 20}, {DedupKey: "event", Model: "model", OccurredAt: "2026-01-01T00:00:00Z", OutputTokens: 20}}}
	candidate := ingest.Candidate{Parsed: parser.ParseResult{Session: parser.ParsedSession{Agent: parser.AgentAntigravityCLI, TranscriptFidelity: parser.TranscriptFidelitySummary}, UsageEvents: []parser.ParsedUsageEvent{{DedupKey: "event", Model: "model", OccurredAt: "2026-01-01T00:00:00Z", OutputTokens: 20}}}}
	got, err := ingest.ReconcileProviderHistory(t.Context(), candidate, prior, ingest.ContentOptions{})
	require.NoError(t, err)
	require.Len(t, got.Candidate.Parsed.UsageEvents, 2)
	assert.Equal(t, "event", got.Candidate.Parsed.UsageEvents[0].DedupKey)
}

func TestAntigravityExactReconciliation(t *testing.T) {
	prior := &ingest.PriorSession{Session: db.Session{TranscriptFidelity: parser.TranscriptFidelitySummary}, Messages: []db.Message{{Ordinal: 0, Role: "assistant", Content: "old artifact"}}, UsageEvents: []db.UsageEvent{{Source: "generation", OutputTokens: 10}, {Source: "generation", DedupKey: "antigravity-generation:1", OutputTokens: 20}}}
	candidate := ingest.Candidate{Messages: []db.Message{{Ordinal: 0, Role: "assistant", SourceUUID: "brain-artifact:task.md", Content: "new artifact"}}, Parsed: parser.ParseResult{Session: parser.ParsedSession{Agent: parser.AgentAntigravityCLI, TranscriptFidelity: parser.TranscriptFidelitySummary}, UsageEvents: []parser.ParsedUsageEvent{{Source: "generation", DedupKey: "antigravity-generation:1", OutputTokens: 25}}}}
	got, err := ingest.ReconcileProviderHistory(t.Context(), candidate, prior, ingest.ContentOptions{})
	require.NoError(t, err)
	require.Len(t, got.Candidate.Messages, 2)
	require.Len(t, got.Candidate.Parsed.UsageEvents, 2)
	assert.Equal(t, 25, got.Candidate.Parsed.UsageEvents[0].OutputTokens)
	prior.Messages = got.Candidate.Messages
	got, err = ingest.ReconcileProviderHistory(t.Context(), candidate, prior, ingest.ContentOptions{})
	require.NoError(t, err)
	assert.Len(t, got.Candidate.Messages, 2)
	candidate.Parsed.UsageEvents = nil
	got, err = ingest.ReconcileProviderHistory(t.Context(), candidate, prior, ingest.ContentOptions{})
	require.NoError(t, err)
	require.Len(t, got.Candidate.Parsed.UsageEvents, 2)
	assert.Equal(t, 10, got.Candidate.Parsed.UsageEvents[0].OutputTokens)
}

func TestAntigravityPartialSanitizedRepeatedMessages(t *testing.T) {
	old := db.Message{Role: "user", Content: "hello", Timestamp: "2026-01-01T00:00:00Z"}
	prior := &ingest.PriorSession{Session: db.Session{TranscriptFidelity: parser.TranscriptFidelitySummary}, Messages: []db.Message{old, old}}
	prior.Messages[1].Ordinal = 1
	fresh := old
	fresh.Content = "hel\x00lo"
	candidate := ingest.Candidate{Parsed: parser.ParseResult{Session: parser.ParsedSession{Agent: parser.AgentAntigravityCLI, TranscriptFidelity: parser.TranscriptFidelitySummary}}, Messages: []db.Message{fresh, fresh, fresh}}
	candidate.Messages[1].Ordinal = 1
	candidate.Messages[2].Ordinal = 2
	got, err := ingest.ReconcileProviderHistory(t.Context(), candidate, prior, ingest.ContentOptions{})
	require.NoError(t, err)
	require.Len(t, got.Candidate.Messages, 3)
}

func TestAntigravityPartialArchiveRefresh(t *testing.T) {
	for _, usageOnly := range []bool{false, true} {
		t.Run(strconv.FormatBool(usageOnly), func(t *testing.T) {
			old := db.Message{Ordinal: 0, Role: "assistant", Content: "reply", Timestamp: "2026-01-01T00:00:00Z", Model: "saved-model", HasThinking: true, ThinkingText: "saved thought", ToolCalls: []db.ToolCall{{ToolUseID: "tool", ToolName: "read"}}}
			fresh := old
			fresh.Model, fresh.ThinkingText = "", ""
			fresh.ToolCalls = []db.ToolCall{{ToolUseID: "tool", ToolName: "read", ResultContent: "finished", ResultContentLength: 8}}
			options := ingest.ContentOptions{}
			if usageOnly {
				options.ArchiveContent = config.ArchiveContentUsage
				old.Content, old.ThinkingText = "", ""
			}
			prior := &ingest.PriorSession{Session: db.Session{TranscriptFidelity: parser.TranscriptFidelityFull}, Messages: []db.Message{old}}
			if usageOnly {
				prior.Session.TranscriptFidelity = parser.TranscriptFidelitySummary
			}
			candidate := ingest.Candidate{Messages: []db.Message{fresh, {Ordinal: 1, Role: "user", Content: "new prompt", Timestamp: "2026-01-02T00:00:00Z"}}, Parsed: parser.ParseResult{Session: parser.ParsedSession{Agent: parser.AgentAntigravityCLI, TranscriptFidelity: parser.TranscriptFidelitySummary}}}
			for range 2 {
				got, err := ingest.ReconcileProviderHistory(t.Context(), candidate, prior, options)
				require.NoError(t, err)
				require.Len(t, got.Candidate.Messages, 2)
				assert.Equal(t, "saved-model", got.Candidate.Messages[0].Model)
				assert.Equal(t, old.ThinkingText, got.Candidate.Messages[0].ThinkingText)
				require.Len(t, got.Candidate.Messages[0].ToolCalls, 1)
				assert.Equal(t, "finished", got.Candidate.Messages[0].ToolCalls[0].ResultContent)
				assert.Equal(t, "new prompt", got.Candidate.Messages[1].Content)
				prior.Messages = got.Candidate.Messages
			}
			assert.Empty(t, old.ToolCalls[0].ResultContent)
		})
	}
}

func TestAntigravityMatchedMessageAddsMetadata(t *testing.T) {
	old := db.Message{Role: "assistant", Content: "reply", ThinkingText: "retained", ToolCalls: []db.ToolCall{{ToolUseID: "read", ToolName: "read", InputJSON: "{}"}}}
	fresh := old
	fresh.ThinkingText, fresh.Model, fresh.ProviderID = "new thought", "new-model", "provider"
	fresh.HasThinking, fresh.HasToolUse = true, true
	fresh.ToolCalls = []db.ToolCall{{ToolUseID: "read", ToolName: "read", ResultContent: "done", ResultContentLength: 4, ResultEvents: []db.ToolResultEvent{{ToolUseID: "read", Content: "done", Status: "completed"}}}}
	candidate := ingest.Candidate{Messages: []db.Message{fresh}, Parsed: parser.ParseResult{Session: parser.ParsedSession{Agent: parser.AgentAntigravityCLI, TranscriptFidelity: parser.TranscriptFidelitySummary}}}
	prior := &ingest.PriorSession{Session: db.Session{TranscriptFidelity: parser.TranscriptFidelityFull}, Messages: []db.Message{old}}
	for range 2 {
		got, err := ingest.ReconcileProviderHistory(t.Context(), candidate, prior, ingest.ContentOptions{})
		require.NoError(t, err)
		require.Len(t, got.Candidate.Messages, 1)
		message := got.Candidate.Messages[0]
		assert.Equal(t, "new thought", message.ThinkingText)
		assert.Equal(t, "new-model", message.Model)
		assert.Equal(t, "provider", message.ProviderID)
		assert.True(t, message.HasThinking)
		assert.True(t, message.HasToolUse)
		require.Len(t, message.ToolCalls, 1)
		assert.Equal(t, "{}", message.ToolCalls[0].InputJSON)
		assert.Equal(t, "done", message.ToolCalls[0].ResultContent)
		assert.Len(t, message.ToolCalls[0].ResultEvents, 1)
		prior.Messages = got.Candidate.Messages
	}
	assert.Empty(t, old.ToolCalls[0].ResultContent)
}

func TestAntigravityUndatedLegacyUsageRefresh(t *testing.T) {
	prior := &ingest.PriorSession{UsageEvents: []db.UsageEvent{{Source: "generation", Model: "model", OutputTokens: 20}}}
	candidate := ingest.Candidate{Parsed: parser.ParseResult{Session: parser.ParsedSession{Agent: parser.AgentAntigravityCLI, TranscriptFidelity: parser.TranscriptFidelitySummary}, UsageEvents: []parser.ParsedUsageEvent{{Source: "generation", DedupKey: "antigravity-generation:2", Model: "model", OutputTokens: 20}}}}
	got, err := ingest.ReconcileProviderHistory(t.Context(), candidate, prior, ingest.ContentOptions{})
	require.NoError(t, err)
	assert.Len(t, got.Candidate.Parsed.UsageEvents, 1)
	prior.UsageEvents = append(prior.UsageEvents, prior.UsageEvents[0])
	got, err = ingest.ReconcileProviderHistory(t.Context(), candidate, prior, ingest.ContentOptions{})
	require.NoError(t, err)
	assert.Len(t, got.Candidate.Parsed.UsageEvents, 2)
}

func TestAntigravityRecoversIntermediateTurn(t *testing.T) {
	prior := &ingest.PriorSession{Session: db.Session{TranscriptFidelity: parser.TranscriptFidelityFull}, Messages: []db.Message{{Ordinal: 0, Role: "user", Content: "first", Timestamp: "2026-01-01T00:00:00Z"}, {Ordinal: 1, Role: "assistant", Content: "last", Timestamp: "2026-01-03T00:00:00Z"}}}
	candidate := ingest.Candidate{Messages: []db.Message{{Ordinal: 0, Role: "assistant", Content: "recovered", Timestamp: "2026-01-02T00:00:00Z"}}, Parsed: parser.ParseResult{Session: parser.ParsedSession{Agent: parser.AgentAntigravityCLI, TranscriptFidelity: parser.TranscriptFidelitySummary}}}
	got, err := ingest.ReconcileProviderHistory(t.Context(), candidate, prior, ingest.ContentOptions{})
	require.NoError(t, err)
	assert.Len(t, got.Candidate.Messages, 3)
	candidate.Messages[0].Timestamp = prior.Messages[1].Timestamp
	got, err = ingest.ReconcileProviderHistory(t.Context(), candidate, prior, ingest.ContentOptions{})
	require.NoError(t, err)
	assert.Len(t, got.Candidate.Messages, 2)
}
