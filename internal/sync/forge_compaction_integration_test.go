package sync_test

import (
	"encoding/json/v2"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/money"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/sync"
)

const (
	forgeCompactionID = "forge:compacted"
	forgeSummaryHead  = "Use the following summary frames as the authoritative reference for all coding suggestions and decisions. Do not re-explain or revisit it unless I ask. Additional summary frames will be added as the conversation progresses.\n\n## Summary\n\n"
	forgeSummaryOne   = forgeSummaryHead + "### 1. assistant\n\nPicked the marigold bed."
	forgeSummaryTwo   = forgeSummaryHead + "### 1. assistant\n\nWatered the marigold bed."
)

// The entries below follow Forge's MessageEntry: text messages carry no ID or
// time, only replies and summaries have usage, and only a typed prompt has
// raw_content.
func forgePrompt(text string) map[string]any {
	return map[string]any{"message": map[string]any{"text": map[string]any{
		"role": "User", "content": text, "raw_content": map[string]any{"text": text}, "model": usageOnlyModel,
	}}}
}

func forgeUsage(input, output int) map[string]any {
	return map[string]any{
		"prompt_tokens": map[string]any{"actual": input}, "completion_tokens": map[string]any{"actual": output},
		"total_tokens": map[string]any{"actual": input + output}, "cached_tokens": map[string]any{"actual": 0},
	}
}

func forgeReply(text string, input, output int, calls ...map[string]any) map[string]any {
	message := map[string]any{"role": "Assistant", "content": text, "model": usageOnlyModel}
	if len(calls) > 0 {
		message["tool_calls"] = calls
	}
	return map[string]any{"message": map[string]any{"text": message}, "usage": forgeUsage(input, output)}
}

func forgeSummary(text string, input, output int) map[string]any {
	return map[string]any{
		"message": map[string]any{"text": map[string]any{"role": "User", "content": text, "model": usageOnlyModel}},
		"usage":   forgeUsage(input, output),
	}
}

func (f *forgeTestDB) saveContext(t *testing.T, updatedAt string, entries ...map[string]any) {
	t.Helper()
	raw, err := json.Marshal(map[string]any{"messages": entries})
	require.NoError(t, err)
	f.mustExec(t, "save conversation", `INSERT INTO conversations
		(conversation_id, title, workspace_id, context, created_at, updated_at, metrics)
		VALUES ('compacted', 'Garden', 1, ?, '2026-05-02 09:00:00', ?, '{}')
		ON CONFLICT(conversation_id) DO UPDATE SET context = excluded.context, updated_at = excluded.updated_at`,
		string(raw), updatedAt)
}

func forgeOutputTokens(t *testing.T, database *db.DB) int {
	t.Helper()
	usage, err := database.GetSessionUsage(t.Context(), forgeCompactionID, false)
	require.NoError(t, err)
	require.NotNil(t, usage)
	return usage.TotalOutputTokens
}

func TestForgeCompactionKeepsArchivedMessages(t *testing.T) {
	t.Parallel()
	for _, policy := range []config.ArchiveContent{config.ArchiveContentFull, config.ArchiveContentTranscripts, config.ArchiveContentUsage} {
		t.Run(string(policy), func(t *testing.T) {
			t.Parallel()
			env := setupSingleAgentTestEnv(t, parser.AgentForge)
			env.db.SetArchiveContent(policy)
			forge := createForgeDB(t, env.forgeDir)
			usageOnly := policy == config.ArchiveContentUsage

			first := forgePrompt("Where do marigolds go?")
			second := forgePrompt("continue")
			read := map[string]any{"name": "read", "call_id": "call_1", "arguments": map[string]any{"file_path": "bed.md"}}
			result := map[string]any{"message": map[string]any{"tool": map[string]any{
				"name": "read", "call_id": "call_1", "output": map[string]any{"is_error": false, "values": []map[string]any{{"text": "bed plan"}}},
			}}}
			third := forgePrompt("continue")
			replyThree := forgeReply("Watered.", 300, 30)
			forge.saveContext(t, "2026-05-02 10:00:00",
				first, forgeReply("In the sun.", 100, 10), second, forgeReply("Reading the plan.", 200, 20, read), result, third, replyThree)
			require.Equal(t, 1, env.engine.SyncAll(t.Context(), nil).Synced)
			require.Equal(t, 60, forgeOutputTokens(t, env.db))
			if !usageOnly {
				for _, m := range fetchMessages(t, env.db, forgeCompactionID) {
					if m.Role == "assistant" {
						_, err := env.db.PinMessage(t.Context(), forgeCompactionID, m.ID, &m.Content)
						require.NoError(t, err)
					}
				}
			}

			check := func(output, prompts, compactions int, want ...string) {
				t.Helper()
				assert.Equal(t, output, forgeOutputTokens(t, env.db), "each reply is counted once")
				if usageOnly {
					return
				}
				messages := fetchMessages(t, env.db, forgeCompactionID)
				pins, err := env.db.ListPinnedMessages(t.Context(), forgeCompactionID, "")
				require.NoError(t, err)
				assert.Len(t, pins, 3)
				for _, pin := range pins {
					require.NotNil(t, pin.Note)
					require.Less(t, pin.Ordinal, len(messages))
					assert.Equal(t, *pin.Note, messages[pin.Ordinal].Content, "a pin stays on its message")
				}
				got := make([]string, len(messages))
				boundaries := 0
				for i, m := range messages {
					got[i] = m.Content
					assert.Equal(t, i, m.Ordinal)
					if m.IsCompactBoundary {
						boundaries++
					}
				}
				assert.Equal(t, want, got)
				assert.Equal(t, compactions, boundaries)
				session, err := env.db.GetSession(t.Context(), forgeCompactionID)
				require.NoError(t, err)
				require.NotNil(t, session)
				assert.Equal(t, prompts, session.UserMessageCount, "a summary is not a prompt")
				assert.Equal(t, output, session.TotalOutputTokens)
			}

			// The summary replaces the first two replies and carries their usage.
			summaryOne := forgeSummary(forgeSummaryOne, 300, 30)
			forge.saveContext(t, "2026-05-02 10:01:00",
				first, summaryOne, third, replyThree, forgePrompt("Now the roses."), forgeReply("Pruned.", 400, 40))
			afterOne := []string{
				"Where do marigolds go?", "In the sun.", "continue", "Reading the plan.", forgeSummaryOne,
				"continue", "Watered.", "Now the roses.", "Pruned.",
			}
			require.Equal(t, 1, env.engine.SyncAll(t.Context(), nil).Synced)
			check(100, 4, 1, afterOne...)
			require.False(t, env.engine.ResyncAll(t.Context(), nil).Aborted)
			check(100, 4, 1, afterOne...)

			// The second summary also covers a reply of 7 tokens that no sync saw.
			forge.saveContext(t, "2026-05-02 10:02:00",
				first, summaryOne, third, forgeSummary(forgeSummaryTwo, 750, 77), forgePrompt("And the lawn?"), forgeReply("Mowed.", 50, 5))
			afterTwo := slices.Concat(afterOne, []string{forgeSummaryTwo, "And the lawn?", "Mowed."})
			require.Equal(t, 1, env.engine.SyncAll(t.Context(), nil).Synced)
			check(112, 5, 2, afterTwo...)
			require.False(t, env.engine.ResyncAll(t.Context(), nil).Aborted)
			check(112, 5, 2, afterTwo...)
		})
	}
}

func TestForgeCompactionOverTokenCapPreservesRemainder(t *testing.T) {
	t.Parallel()
	env := setupSingleAgentTestEnv(t, parser.AgentForge)
	require.NoError(t, env.db.UpsertModelPricing([]db.ModelPricing{{
		ModelPattern:     usageOnlyModel,
		InputPerMTok:     money.MustParseDollars("10"),
		CacheReadPerMTok: money.MustParseDollars("1"),
		OutputPerMTok:    money.MustParseDollars("20"),
	}}))
	forge := createForgeDB(t, env.forgeDir)

	replyWithCache := func(text string, prompt, cached, output int) map[string]any {
		return map[string]any{
			"message": map[string]any{"text": map[string]any{"role": "Assistant", "content": text, "model": usageOnlyModel}},
			"usage": map[string]any{
				"prompt_tokens": map[string]any{"actual": prompt}, "completion_tokens": map[string]any{"actual": output},
				"total_tokens": map[string]any{"actual": prompt + output}, "cached_tokens": map[string]any{"actual": cached},
			},
		}
	}
	summaryWithCache := func(text string, prompt, cached, output int) map[string]any {
		return map[string]any{
			"message": map[string]any{"text": map[string]any{"role": "User", "content": text, "model": usageOnlyModel}},
			"usage": map[string]any{
				"prompt_tokens": map[string]any{"actual": prompt}, "completion_tokens": map[string]any{"actual": output},
				"total_tokens": map[string]any{"actual": prompt + output}, "cached_tokens": map[string]any{"actual": cached},
			},
		}
	}

	first := forgePrompt("Start")
	// Two archived replies totaling 2,000,000 uncached input, 2,000,000 cache
	// read, and 2,000,000 output tokens (each individual turn within the 2M cap).
	forge.saveContext(t, "2026-05-02 10:00:00",
		first,
		replyWithCache("First reply", 2_000_000, 1_000_000, 1_000_000),
		forgePrompt("More"),
		replyWithCache("Second reply", 2_000_000, 1_000_000, 1_000_000),
	)
	require.Equal(t, 1, env.engine.SyncAll(t.Context(), nil).Synced)
	beforeUsage, err := env.db.GetSessionUsage(t.Context(), forgeCompactionID, false)
	require.NoError(t, err)
	require.NotNil(t, beforeUsage)
	require.True(t, beforeUsage.HasCost)
	require.Equal(t, int64(62_000_000), beforeUsage.Cost.Microdollars)

	// Forge compacts both archived replies plus an unsynced reply of 100k input,
	// 150k cache read, and 100k output into a single summary exceeding 2M per counter.
	forge.saveContext(t, "2026-05-02 10:01:00",
		first,
		summaryWithCache(forgeSummaryOne, 4_250_000, 2_150_000, 2_100_000),
	)
	require.Equal(t, 1, env.engine.SyncAll(t.Context(), nil).Synced)

	check := func() {
		t.Helper()
		usage, err := env.db.GetSessionUsage(t.Context(), forgeCompactionID, true)
		require.NoError(t, err)
		require.NotNil(t, usage)
		var inputTokens, cacheReadTokens, outputTokens int
		for _, row := range usage.Breakdown {
			inputTokens += row.InputTokens
			cacheReadTokens += row.CacheReadInputTokens
			outputTokens += row.OutputTokens
		}
		assert.Equal(t, 2_100_000, inputTokens)
		assert.Equal(t, 2_150_000, cacheReadTokens)
		assert.Equal(t, 2_100_000, outputTokens)
		assert.Equal(t, 2_100_000, usage.TotalOutputTokens)
		assert.True(t, usage.HasCost)
		assert.Equal(t, int64(65_150_000), usage.Cost.Microdollars)
	}
	check()
	require.False(t, env.engine.ResyncAll(t.Context(), nil).Aborted)
	check()
}

func TestForgeCompactionSwitchUsageToFullOrTranscripts(t *testing.T) {
	t.Parallel()
	for _, targetPolicy := range []config.ArchiveContent{config.ArchiveContentFull, config.ArchiveContentTranscripts} {
		t.Run(string(targetPolicy), func(t *testing.T) {
			t.Parallel()
			root := t.TempDir()
			dbPath := filepath.Join(root, "sessions.db")
			forgeDir := filepath.Join(root, "forge")
			require.NoError(t, os.MkdirAll(forgeDir, 0o755))
			forge := createForgeDB(t, forgeDir)

			first := forgePrompt("Where do marigolds go?")
			second := forgePrompt("continue")
			replyTwo := forgeReply("Watered.", 200, 20)
			forge.saveContext(t, "2026-05-02 10:00:00",
				first, forgeReply("In the sun.", 100, 10), second, replyTwo)

			usageDB, err := db.OpenIsolated(t.Context(), dbPath)
			require.NoError(t, err)
			usageEngine := sync.NewEngine(t.Context(), usageDB, sync.EngineConfig{
				AgentDirs:      map[parser.AgentType][]string{parser.AgentForge: {forgeDir}},
				Machine:        "local",
				ArchiveContent: config.ArchiveContentUsage,
			})
			require.Equal(t, 1, usageEngine.SyncAll(t.Context(), nil).Synced)
			require.Equal(t, 30, forgeOutputTokens(t, usageDB))
			usageEngine.Close()
			require.NoError(t, usageDB.Close())

			// Reopen the archive with archive_content switched from usage to
			// full/transcripts, then sync a compacted session that kept replyTwo.
			reopenedDB, err := db.OpenIsolated(t.Context(), dbPath)
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, reopenedDB.Close()) })
			reopenedEngine := sync.NewEngine(t.Context(), reopenedDB, sync.EngineConfig{
				AgentDirs:      map[parser.AgentType][]string{parser.AgentForge: {forgeDir}},
				Machine:        "local",
				ArchiveContent: targetPolicy,
			})
			t.Cleanup(reopenedEngine.Close)

			summaryOne := forgeSummary(forgeSummaryOne, 100, 10)
			forge.saveContext(t, "2026-05-02 10:01:00",
				first, summaryOne, second, replyTwo, forgePrompt("Now the roses."), forgeReply("Pruned.", 400, 40))
			require.Equal(t, 1, reopenedEngine.SyncAll(t.Context(), nil).Synced)

			check := func() {
				t.Helper()
				assert.Equal(t, 70, forgeOutputTokens(t, reopenedDB), "surviving reply must not be duplicated")
				messages := fetchMessages(t, reopenedDB, forgeCompactionID)
				got := make([]string, len(messages))
				for i, m := range messages {
					got[i] = m.Content
				}
				assert.Equal(t, []string{
					"Where do marigolds go?", "", forgeSummaryOne, "continue", "Watered.", "Now the roses.", "Pruned.",
				}, got)
			}
			check()
			require.False(t, reopenedEngine.ResyncAll(t.Context(), nil).Aborted)
			check()
		})
	}
}

func TestForgeCompactionUsageOnlyMixedSummaries(t *testing.T) {
	t.Parallel()
	env := setupSingleAgentTestEnv(t, parser.AgentForge)
	env.db.SetArchiveContent(config.ArchiveContentUsage)
	forge := createForgeDB(t, env.forgeDir)

	summaryNoUsage := func(text string) map[string]any {
		return map[string]any{
			"message": map[string]any{"text": map[string]any{"role": "User", "content": text, "model": usageOnlyModel}},
		}
	}

	first := forgePrompt("First")
	second := forgePrompt("Second")
	third := forgePrompt("Third")
	replyTwo := forgeReply("Answer two.", 200, 20)
	replyThree := forgeReply("Answer three.", 300, 30)
	forge.saveContext(t, "2026-05-02 10:00:00",
		first, forgeReply("Answer one.", 100, 10), second, replyTwo, third, replyThree)
	require.Equal(t, 1, env.engine.SyncAll(t.Context(), nil).Synced)
	require.Equal(t, 60, forgeOutputTokens(t, env.db))

	// First compaction carries no usage.
	s1 := summaryNoUsage(forgeSummaryOne)
	forge.saveContext(t, "2026-05-02 10:01:00",
		first, s1, second, replyTwo, third, replyThree)
	require.Equal(t, 1, env.engine.SyncAll(t.Context(), nil).Synced)
	assert.Equal(t, 60, forgeOutputTokens(t, env.db))

	// Second compaction carries usage for replyTwo (20) plus an unsynced 5-token reply.
	s2 := forgeSummary(forgeSummaryTwo, 250, 25)
	forge.saveContext(t, "2026-05-02 10:02:00",
		first, s1, second, s2, third, replyThree)
	require.Equal(t, 1, env.engine.SyncAll(t.Context(), nil).Synced)
	assert.Equal(t, 65, forgeOutputTokens(t, env.db), "replyTwo must not be double-counted")
	require.False(t, env.engine.ResyncAll(t.Context(), nil).Aborted)
	assert.Equal(t, 65, forgeOutputTokens(t, env.db))
}

func TestForgeCompactionWithLaterTailRewindBetweenSyncs(t *testing.T) {
	t.Parallel()
	for _, policy := range []config.ArchiveContent{config.ArchiveContentFull, config.ArchiveContentUsage} {
		t.Run(string(policy), func(t *testing.T) {
			t.Parallel()
			env := setupSingleAgentTestEnv(t, parser.AgentForge)
			env.db.SetArchiveContent(policy)
			forge := createForgeDB(t, env.forgeDir)

			first := forgePrompt("First")
			second := forgePrompt("Second")
			replyTwo := forgeReply("Answer two.", 200, 20)
			third := forgePrompt("Third")
			forge.saveContext(t, "2026-05-02 10:00:00",
				first, forgeReply("Answer one.", 100, 10), second, replyTwo, third, forgeReply("Answer three.", 300, 30))
			require.Equal(t, 1, env.engine.SyncAll(t.Context(), nil).Synced)
			require.Equal(t, 60, forgeOutputTokens(t, env.db))

			// Between syncs, Forge compacts reply one into s1, keeps turns two
			// and three, and then turn three is rewound to a shorter reply.
			s1 := forgeSummary(forgeSummaryOne, 100, 10)
			forge.saveContext(t, "2026-05-02 10:01:00",
				first, s1, second, replyTwo, third, forgeReply("Answer three rewound.", 150, 15))
			require.Equal(t, 1, env.engine.SyncAll(t.Context(), nil).Synced)

			check := func() {
				t.Helper()
				assert.Equal(t, 45, forgeOutputTokens(t, env.db), "surviving turn must not be duplicated and rewound reply must be replaced")
				if policy == config.ArchiveContentUsage {
					return
				}
				messages := fetchMessages(t, env.db, forgeCompactionID)
				got := make([]string, len(messages))
				for i, m := range messages {
					got[i] = m.Content
				}
				assert.Equal(t, []string{
					"First", "Answer one.", forgeSummaryOne, "Second", "Answer two.", "Third", "Answer three rewound.",
				}, got)
			}
			check()
			require.False(t, env.engine.ResyncAll(t.Context(), nil).Aborted)
			check()
		})
	}
}
