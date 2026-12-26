package sync_test

import (
	"encoding/json/v2"
	"slices"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/parser"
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
