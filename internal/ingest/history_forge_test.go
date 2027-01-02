package ingest_test

import (
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/ingest"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/usagefacts"
)

func TestReconcileProviderHistoryForgeCompaction(t *testing.T) {
	t.Parallel()
	user := func(text string) db.Message { return db.Message{Role: "user", Content: text} }
	reply := func(text string, output int) db.Message {
		return db.Message{
			Role: "assistant", Content: text, OutputTokens: output, HasOutputTokens: true,
			TokenUsage: fmt.Appendf(nil, `{"input_tokens":%d,"output_tokens":%d}`, output*10, output),
		}
	}
	summary := func(text string, output int) db.Message {
		m := reply(text, output)
		m.Role, m.IsSystem, m.IsCompactBoundary = "system", true, true
		return m
	}
	thinking := func(m db.Message, text string) db.Message {
		m.HasThinking, m.ThinkingText = true, text
		m.Content = "[Thinking]\n" + text + "\n[/Thinking]\n" + m.Content
		return m
	}
	// Archives from before summaries were recognized hold them as prompts.
	asPrompt := func(m db.Message) db.Message {
		m.Role, m.IsSystem, m.IsCompactBoundary = "user", false, false
		return m
	}

	for _, tc := range []struct {
		name         string
		prior, fresh []db.Message
		want         []string
		output       int
	}{
		{
			name:  "no summary replaces the archive",
			prior: []db.Message{user("p1"), reply("a1", 10), user("p2"), reply("a2", 20)},
			fresh: []db.Message{user("p1"), reply("other", 5)},
			want:  []string{"p1", "other"}, output: 5,
		},
		{
			name:  "nothing kept behind the summary",
			prior: []db.Message{user("p1"), reply("a1", 10), user("p2"), reply("a2", 20)},
			fresh: []db.Message{user("p1"), summary("s1", 30)},
			want:  []string{"p1", "a1", "p2", "a2", "s1"}, output: 30,
		},
		{
			name:  "attachment removed from the kept tail",
			prior: []db.Message{user("p1"), reply("a1", 10), user("p2"), user("file"), reply("a2", 20)},
			fresh: []db.Message{user("p1"), summary("s1", 10), user("p2"), reply("a2", 20)},
			want:  []string{"p1", "a1", "p2", "file", "a2", "s1", "p2", "a2"}, output: 30,
		},
		{
			name:  "reasoning copied into the first kept reply",
			prior: []db.Message{user("p1"), thinking(reply("a1", 10), "why"), reply("a2", 20)},
			fresh: []db.Message{user("p1"), summary("s1", 10), thinking(reply("a2", 20), "why")},
			want:  []string{"p1", "[Thinking]\nwhy\n[/Thinking]\na1", "s1", "[Thinking]\nwhy\n[/Thinking]\na2"}, output: 30,
		},
		{
			name:  "two compactions between syncs",
			prior: []db.Message{user("p1"), reply("a1", 10), user("p2"), reply("a2", 20)},
			fresh: []db.Message{user("p1"), summary("s1", 10), user("p2"), summary("s2", 50), user("p3"), reply("a4", 40)},
			want:  []string{"p1", "a1", "p2", "a2", "s1", "p2", "s2", "p3", "a4"}, output: 100,
		},
		{
			name:  "first read after the compaction",
			prior: []db.Message{user("p1"), asPrompt(summary("s1", 30)), reply("a2", 20)},
			fresh: []db.Message{user("p1"), summary("s1", 30), reply("a2", 20), reply("a3", 5)},
			want:  []string{"p1", "s1", "a2", "a3"}, output: 55,
		},
		{
			name:  "summary from before Forge moved the usage",
			prior: []db.Message{user("p1"), reply("a1", 10), reply("a2", 20)},
			fresh: []db.Message{user("p1"), {Role: "system", Content: "s1", IsSystem: true, IsCompactBoundary: true}, reply("a2", 20)},
			want:  []string{"p1", "a1", "s1", "a2"}, output: 30,
		},
		{
			name:  "full compaction followed by repeated prompt keeps evicted reply",
			prior: []db.Message{user("p1"), reply("a1", 10), user("continue"), reply("a2", 20)},
			fresh: []db.Message{user("p1"), summary("s1", 30), user("continue"), reply("a3", 40)},
			want:  []string{"p1", "a1", "continue", "a2", "s1", "continue", "a3"}, output: 70,
		},
		{
			name:  "compaction and later reply rewind between syncs",
			prior: []db.Message{user("p1"), reply("a1", 10), user("p2"), reply("a2", 20), user("p3"), reply("a3", 30)},
			fresh: []db.Message{user("p1"), summary("s1", 10), user("p2"), reply("a2", 20), user("p3"), reply("a3-rewound", 15)},
			want:  []string{"p1", "a1", "p2", "a2", "p3", "a3", "s1", "p2", "a2", "p3", "a3-rewound"}, output: 60,
		},
		{
			name:  "a rewritten reply behind the summary does not count its tokens again",
			prior: []db.Message{user("p1"), reply("a1", 10), user("p2"), reply("a2", 20)},
			fresh: []db.Message{user("p1"), summary("s1", 10), user("p2"), reply("a2 again", 5)},
			want:  []string{"p1", "a1", "p2", "a2", "s1", "p2", "a2 again"}, output: 30,
		},
		{
			name:  "a repeated turn with other reasoning keeps both",
			prior: []db.Message{user("p1"), reply("a1", 10), user("continue"), thinking(reply("Done.", 20), "one")},
			fresh: []db.Message{user("p1"), summary("s1", 30), user("continue"), thinking(reply("Done.", 20), "two")},
			want:  []string{"p1", "a1", "continue", "[Thinking]\none\n[/Thinking]\nDone.", "s1", "continue", "[Thinking]\ntwo\n[/Thinking]\nDone."}, output: 50,
		},
		{
			name:  "an older copy of the source keeps the later summary",
			prior: []db.Message{user("p1"), reply("a1", 10), summary("s1", 0), user("p2"), reply("a2", 20), summary("s2", 0)},
			fresh: []db.Message{user("p1"), summary("s1", 10), user("p2")},
			want:  []string{"p1", "a1", "s1", "p2", "a2", "s2", "s1", "p2"}, output: 30,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			candidate := ingest.Candidate{
				Session:  db.Session{ID: "forge:one", Agent: "forge"},
				Messages: tc.fresh,
				Parsed:   parser.ParseResult{Session: parser.ParsedSession{Agent: parser.AgentForge}},
			}
			// Reading the same source again must not change the result.
			prior := tc.prior
			for range 2 {
				result, err := ingest.ReconcileProviderHistory(t.Context(), candidate, &ingest.PriorSession{Messages: prior}, ingest.ContentOptions{})
				require.NoError(t, err)
				var got []string
				output := 0
				for _, m := range result.Candidate.Messages {
					got = append(got, m.Content)
					output += m.OutputTokens
				}
				assert.Equal(t, tc.want, got)
				assert.Equal(t, tc.output, output)
				prior = result.Candidate.Messages
			}
		})
	}
}

func TestReconcileProviderHistoryForgeAttachmentAcrossTurnsAndRewind(t *testing.T) {
	t.Parallel()
	user := func(text string) db.Message { return db.Message{Role: "user", Content: text} }
	reply := func(text string, output int) db.Message {
		return db.Message{
			Role: "assistant", Content: text, OutputTokens: output, HasOutputTokens: true,
			TokenUsage: fmt.Appendf(nil, `{"input_tokens":%d,"output_tokens":%d}`, output*10, output),
		}
	}
	summary := func(text string, output int) db.Message {
		m := reply(text, output)
		m.Role, m.IsSystem, m.IsCompactBoundary = "system", true, true
		return m
	}
	candidate := func(msgs ...db.Message) ingest.Candidate {
		return ingest.Candidate{
			Session:  db.Session{ID: "forge:att", Agent: "forge"},
			Messages: msgs,
			Parsed:   parser.ParseResult{Session: parser.ParsedSession{Agent: parser.AgentForge}},
		}
	}
	contents := func(msgs []db.Message) []string {
		out := make([]string, len(msgs))
		for i, m := range msgs {
			out[i] = m.Content
		}
		return out
	}

	// Compaction drops user("file") from the kept tail, so the tail is not a repeat
	// and shows again.
	prior := []db.Message{user("p1"), reply("a1", 10), user("p2"), user("file"), reply("a2", 20)}
	res, err := ingest.ReconcileProviderHistory(t.Context(),
		candidate(user("p1"), summary("s1", 10), user("p2"), reply("a2", 20)),
		&ingest.PriorSession{Messages: prior}, ingest.ContentOptions{})
	require.NoError(t, err)
	assert.Equal(t, []string{"p1", "a1", "p2", "file", "a2", "s1", "p2", "a2"}, contents(res.Candidate.Messages))

	// A later turn follows.
	res, err = ingest.ReconcileProviderHistory(t.Context(),
		candidate(user("p1"), summary("s1", 10), user("p2"), reply("a2", 20), user("p3"), reply("a3", 30)),
		&ingest.PriorSession{Messages: res.Candidate.Messages}, ingest.ContentOptions{})
	require.NoError(t, err)
	assert.Equal(t, []string{"p1", "a1", "p2", "file", "a2", "s1", "p2", "a2", "p3", "a3"}, contents(res.Candidate.Messages))

	// Rewinding a later reply takes it back, and nothing in front of s1.
	rewoundSameSummary := res.Candidate.Messages
	for range 2 {
		r, err := ingest.ReconcileProviderHistory(t.Context(),
			candidate(user("p1"), summary("s1", 10), user("p2"), reply("a2", 20), user("p3"), reply("a3-rewound", 15)),
			&ingest.PriorSession{Messages: rewoundSameSummary}, ingest.ContentOptions{})
		require.NoError(t, err)
		assert.Equal(t, []string{"p1", "a1", "p2", "file", "a2", "s1", "p2", "a2", "p3", "a3-rewound"}, contents(r.Candidate.Messages))
		rewoundSameSummary = r.Candidate.Messages
	}

	// So does rewinding the later prompt and reply.
	rewoundTurn := res.Candidate.Messages
	for range 2 {
		r, err := ingest.ReconcileProviderHistory(t.Context(),
			candidate(user("p1"), summary("s1", 10), user("p2"), reply("a2", 20), user("p4"), reply("a4", 25)),
			&ingest.PriorSession{Messages: rewoundTurn}, ingest.ContentOptions{})
		require.NoError(t, err)
		assert.Equal(t, []string{"p1", "a1", "p2", "file", "a2", "s1", "p2", "a2", "p4", "a4"}, contents(r.Candidate.Messages))
		rewoundTurn = r.Candidate.Messages
	}

	// A second compaction keeps everything in front of s2.
	res, err = ingest.ReconcileProviderHistory(t.Context(),
		candidate(user("p1"), summary("s1", 10), user("p2"), summary("s2", 20), user("p3"), reply("a3", 30)),
		&ingest.PriorSession{Messages: res.Candidate.Messages}, ingest.ContentOptions{})
	require.NoError(t, err)
	assert.Equal(t, []string{"p1", "a1", "p2", "file", "a2", "s1", "p2", "a2", "s2", "p3", "a3"}, contents(res.Candidate.Messages))

	// Rewinding a reply behind s2 takes back only that reply.
	res, err = ingest.ReconcileProviderHistory(t.Context(),
		candidate(user("p1"), summary("s1", 10), user("p2"), summary("s2", 20), user("p3"), reply("a3-rewound", 15)),
		&ingest.PriorSession{Messages: res.Candidate.Messages}, ingest.ContentOptions{})
	require.NoError(t, err)
	assert.Equal(t, []string{"p1", "a1", "p2", "file", "a2", "s1", "p2", "a2", "s2", "p3", "a3-rewound"}, contents(res.Candidate.Messages))
}

func TestReconcileProviderHistoryForgeOverTokenCap(t *testing.T) {
	t.Parallel()
	reply := func(text string, input, cacheRead, output int) db.Message {
		return db.Message{
			Role: "assistant", Model: "claude-sonnet-4", Content: text,
			OutputTokens: output, HasOutputTokens: true,
			TokenUsage: fmt.Appendf(nil,
				`{"cache_read_input_tokens":%d,"input_tokens":%d,"output_tokens":%d}`,
				cacheRead, input, output),
		}
	}
	summary := func(text string, input, cacheRead, output int) db.Message {
		m := reply(text, input, cacheRead, output)
		m.Role, m.IsSystem, m.IsCompactBoundary = "system", true, true
		return m
	}

	prior := []db.Message{
		{Role: "user", Content: "p1"},
		reply("a1", 1_000_000, 1_000_000, 1_000_000),
		reply("a2", 1_000_000, 1_000_000, 1_000_000),
	}
	fresh := []db.Message{
		{Role: "user", Content: "p1"},
		summary("s1", 2_100_000, 2_150_000, 2_100_000),
	}
	candidate := ingest.Candidate{
		Session:  db.Session{ID: "forge:cap", Agent: "forge"},
		Messages: fresh,
		Parsed:   parser.ParseResult{Session: parser.ParsedSession{Agent: parser.AgentForge}},
	}

	for range 2 {
		result, err := ingest.ReconcileProviderHistory(t.Context(), candidate, &ingest.PriorSession{Messages: prior}, ingest.ContentOptions{})
		require.NoError(t, err)
		require.Len(t, result.Candidate.Messages, 4)
		sumMsg := result.Candidate.Messages[3]
		assert.True(t, sumMsg.IsCompactBoundary)
		assert.Equal(t, 100_000, sumMsg.OutputTokens)
		assert.True(t, sumMsg.HasOutputTokens)
		got := usagefacts.ParseTokenUsage(string(sumMsg.TokenUsage))
		assert.Equal(t, int64(100_000), got.InputTokens)
		assert.Equal(t, int64(150_000), got.CacheReadTokens)
		assert.Equal(t, int64(100_000), got.OutputTokens)
		assert.Equal(t, 2_100_000, result.Candidate.Session.TotalOutputTokens)
		prior = result.Candidate.Messages
	}
}

func TestReconcileProviderHistoryForgeSwitchUsageToFull(t *testing.T) {
	t.Parallel()
	user := func(text string) db.Message { return db.Message{Role: "user", Content: text} }
	reply := func(text string, input, output int) db.Message {
		return db.Message{
			Role: "assistant", Model: "claude-sonnet-4", Content: text,
			ContextTokens: input, HasContextTokens: true,
			OutputTokens: output, HasOutputTokens: true,
			TokenUsage: fmt.Appendf(nil, `{"input_tokens":%d,"output_tokens":%d}`, input, output),
		}
	}
	summary := func(text string, input, output int) db.Message {
		m := reply(text, input, output)
		m.Role, m.IsSystem, m.IsCompactBoundary = "system", true, true
		m.ContextTokens, m.HasContextTokens = 0, false
		return m
	}

	for _, policy := range []config.ArchiveContent{config.ArchiveContentFull, config.ArchiveContentTranscripts} {
		t.Run(string(policy)+"/compaction after policy switch", func(t *testing.T) {
			t.Parallel()
			session := db.Session{ID: "forge:switch", Agent: "forge"}
			_, prior := db.ProjectSessionForStoragePolicy(session, []db.Message{
				user("p1"), reply("a1", 100, 10), user("p2"), reply("a2", 200, 20),
			}, config.ArchiveContentUsage)
			fresh := []db.Message{user("p1"), summary("s1", 100, 10), user("p2"), reply("a2", 200, 20)}
			candidate := ingest.Candidate{
				Session:  session,
				Messages: fresh,
				Parsed:   parser.ParseResult{Session: parser.ParsedSession{Agent: parser.AgentForge}},
			}

			for range 2 {
				result, err := ingest.ReconcileProviderHistory(t.Context(), candidate, &ingest.PriorSession{Messages: prior}, ingest.ContentOptions{ArchiveContent: policy})
				require.NoError(t, err)
				var got []string
				output := 0
				for _, m := range result.Candidate.Messages {
					got = append(got, m.Content)
					output += m.OutputTokens
				}
				// The archived rows have no text, so a2 cannot be a repeat.
				assert.Equal(t, []string{"p1", "", "", "s1", "p2", "a2"}, got)
				assert.Equal(t, 30, output)
				_, prior = db.ProjectSessionForStoragePolicy(result.Candidate.Session, result.Candidate.Messages, policy)
			}
		})

		t.Run(string(policy)+"/compaction archived under usage then switched", func(t *testing.T) {
			t.Parallel()
			session := db.Session{ID: "forge:switch-post", Agent: "forge"}
			// Synced under usage after s1 (with 5 unsynced tokens) was already compacted.
			_, prior := db.ProjectSessionForStoragePolicy(session, []db.Message{
				user("p1"), reply("a1", 100, 10), summary("s1", 50, 5), user("p2"), reply("a2", 200, 20),
			}, config.ArchiveContentUsage)
			fresh := []db.Message{user("p1"), summary("s1", 150, 15), user("p2"), reply("a2", 200, 20)}
			candidate := ingest.Candidate{
				Session:  session,
				Messages: fresh,
				Parsed:   parser.ParseResult{Session: parser.ParsedSession{Agent: parser.AgentForge}},
			}

			for range 2 {
				result, err := ingest.ReconcileProviderHistory(t.Context(), candidate, &ingest.PriorSession{Messages: prior}, ingest.ContentOptions{ArchiveContent: policy})
				require.NoError(t, err)
				var got []string
				output := 0
				for _, m := range result.Candidate.Messages {
					got = append(got, m.Content)
					output += m.OutputTokens
				}
				assert.Equal(t, []string{"p1", "", "s1", "p2", "a2"}, got)
				assert.Equal(t, 35, output)
				_, prior = db.ProjectSessionForStoragePolicy(result.Candidate.Session, result.Candidate.Messages, policy)
			}
		})
	}
}

func TestReconcileProviderHistoryForgeUsageOnlyMixedSummaries(t *testing.T) {
	t.Parallel()
	user := func(text string) db.Message { return db.Message{Role: "user", Content: text} }
	reply := func(text string, input, output int) db.Message {
		return db.Message{
			Role: "assistant", Model: "claude-sonnet-4", Content: text,
			ContextTokens: input, HasContextTokens: true,
			OutputTokens: output, HasOutputTokens: true,
			TokenUsage: fmt.Appendf(nil, `{"input_tokens":%d,"output_tokens":%d}`, input, output),
		}
	}
	summaryNoUsage := func(text string) db.Message {
		return db.Message{Role: "system", Model: "claude-sonnet-4", Content: text, IsSystem: true, IsCompactBoundary: true}
	}
	summary := func(text string, input, output int) db.Message {
		m := reply(text, input, output)
		m.Role, m.IsSystem, m.IsCompactBoundary = "system", true, true
		m.ContextTokens, m.HasContextTokens = 0, false
		return m
	}

	opts := ingest.ContentOptions{ArchiveContent: config.ArchiveContentUsage}
	session := db.Session{ID: "forge:usage-mixed", Agent: "forge"}
	totalOutput := func(msgs []db.Message) int {
		sum := 0
		for _, m := range msgs {
			sum += m.OutputTokens
		}
		return sum
	}

	t.Run("separate syncs and replay", func(t *testing.T) {
		t.Parallel()
		_, prior := db.ProjectSessionForStoragePolicy(session, []db.Message{
			user("p1"), reply("a1", 100, 10), user("p2"), reply("a2", 200, 20), user("p3"), reply("a3", 300, 30),
		}, config.ArchiveContentUsage)

		// First sync: s1 without usage replaces a1.
		cand1 := ingest.Candidate{
			Session:  session,
			Messages: []db.Message{user("p1"), summaryNoUsage("s1"), user("p2"), reply("a2", 200, 20), user("p3"), reply("a3", 300, 30)},
			Parsed:   parser.ParseResult{Session: parser.ParsedSession{Agent: parser.AgentForge}},
		}
		res1, err := ingest.ReconcileProviderHistory(t.Context(), cand1, &ingest.PriorSession{Messages: prior}, opts)
		require.NoError(t, err)
		assert.Equal(t, 60, totalOutput(res1.Candidate.Messages))
		_, prior = db.ProjectSessionForStoragePolicy(res1.Candidate.Session, res1.Candidate.Messages, config.ArchiveContentUsage)

		// Second sync and replay: s2 with usage replaces a2 plus 5 unsynced output tokens.
		cand2 := ingest.Candidate{
			Session:  session,
			Messages: []db.Message{user("p1"), summaryNoUsage("s1"), user("p2"), summary("s2", 250, 25), user("p3"), reply("a3", 300, 30)},
			Parsed:   parser.ParseResult{Session: parser.ParsedSession{Agent: parser.AgentForge}},
		}
		for range 2 {
			res2, err := ingest.ReconcileProviderHistory(t.Context(), cand2, &ingest.PriorSession{Messages: prior}, opts)
			require.NoError(t, err)
			assert.Equal(t, 65, totalOutput(res2.Candidate.Messages))
			_, prior = db.ProjectSessionForStoragePolicy(res2.Candidate.Session, res2.Candidate.Messages, config.ArchiveContentUsage)
		}
	})
}

func TestReconcileProviderHistoryForgeKeepsReportedTotals(t *testing.T) {
	t.Parallel()
	// Forge reports session totals even when messages have no usage.
	result, err := ingest.ReconcileProviderHistory(t.Context(), ingest.Candidate{
		Session: db.Session{ID: "forge:one", Agent: "forge", TotalOutputTokens: 42, HasTotalOutputTokens: true, PeakContextTokens: 7, HasPeakContextTokens: true},
		Messages: []db.Message{
			{Role: "user", Content: "p1"},
			{Role: "system", Content: "s1", IsSystem: true, IsCompactBoundary: true},
			{Role: "assistant", Content: "a2"},
			{Role: "assistant", Content: "a3", OutputTokens: 10, HasOutputTokens: true, TokenUsage: []byte(`{"output_tokens":10}`)},
		},
		Parsed: parser.ParseResult{Session: parser.ParsedSession{Agent: parser.AgentForge}},
	}, &ingest.PriorSession{Messages: []db.Message{{Role: "user", Content: "p1"}, {Role: "assistant", Content: "a1"}}}, ingest.ContentOptions{})
	require.NoError(t, err)
	assert.Equal(t, 42, result.Candidate.Session.TotalOutputTokens)
	assert.Equal(t, 7, result.Candidate.Session.PeakContextTokens)
}

func TestReconcileProviderHistoryForgeUsageOnlyToolCallsAndFullSwitch(t *testing.T) {
	t.Parallel()
	const salt = "0123456789abcdef0123456789abcdef"
	user := func(text string) db.Message { return db.Message{Role: "user", Content: text} }
	reply := func(text, ts string, output int, calls ...db.ToolCall) db.Message {
		return db.Message{
			Role: "assistant", Model: "claude-sonnet-4", Content: text, Timestamp: ts,
			OutputTokens: output, HasOutputTokens: true,
			ContextTokens: output * 10, HasContextTokens: true,
			TokenUsage: fmt.Appendf(nil, `{"input_tokens":%d,"output_tokens":%d}`, output*10, output),
			ToolCalls:  calls,
		}
	}
	summaryNoUsage := func(text string) db.Message {
		return db.Message{Role: "system", Model: "claude-sonnet-4", Content: text, IsSystem: true, IsCompactBoundary: true}
	}
	totalOutput := func(msgs []db.Message) int {
		sum := 0
		for _, m := range msgs {
			sum += m.OutputTokens
		}
		return sum
	}

	t.Run("usage-only retains tool-bearing reply across usage-less summary without double-counting", func(t *testing.T) {
		t.Parallel()
		sess := db.Session{ID: "forge:tool-compact", Agent: "forge"}
		rawPrior := []db.Message{
			user("p1"),
			reply("r1", "2026-10-10T10:00:00Z", 100),
			user("p2"),
			reply("r2", "2026-10-10T10:01:00Z", 200, db.ToolCall{ToolUseID: "call_1", ToolName: "Bash", Category: "Bash"}),
		}
		withIDs := db.PrepareUsageTurnIdentities(rawPrior, sess.ID, salt)
		digests := db.CollectUsageTurnDigests(withIDs, sess.ID, salt)
		_, stored := db.ProjectSessionForStoragePolicy(sess, withIDs, config.ArchiveContentUsage)

		cand := ingest.Candidate{
			Session: sess,
			Messages: []db.Message{
				user("p1"),
				summaryNoUsage("s1"),
				user("p2"),
				reply("r2", "2026-10-10T10:01:00Z", 200, db.ToolCall{ToolUseID: "call_1", ToolName: "Bash", Category: "Bash"}),
			},
			Parsed: parser.ParseResult{Session: parser.ParsedSession{Agent: parser.AgentForge}},
		}
		res, err := ingest.ReconcileProviderHistory(t.Context(), cand, &ingest.PriorSession{
			Messages:         stored,
			UsageTurnDigests: digests,
		}, ingest.ContentOptions{ArchiveContent: config.ArchiveContentUsage, ArchiveSalt: salt})
		require.NoError(t, err)
		assert.Equal(t, 300, totalOutput(res.Candidate.Messages), "retained tool-bearing reply must not be double-counted")
		assert.NotEmpty(t, res.UsageTurnAliases, "retained tool-bearing reply must emit a pre->post compaction alias")
	})

	t.Run("switching usage-only to full across usage-less summary bills surviving reply once", func(t *testing.T) {
		t.Parallel()
		sess := db.Session{ID: "forge:switch-full-usage-less", Agent: "forge"}
		rawPrior := []db.Message{
			user("p1"),
			reply("r1", "2026-10-10T10:00:00Z", 100),
			user("p2"),
			reply("r2", "2026-10-10T10:01:00Z", 20),
		}
		withIDs := db.PrepareUsageTurnIdentities(rawPrior, sess.ID, salt)
		digests := db.CollectUsageTurnDigests(withIDs, sess.ID, salt)
		_, stored := db.ProjectSessionForStoragePolicy(sess, withIDs, config.ArchiveContentUsage)

		cand := ingest.Candidate{
			Session: sess,
			Messages: []db.Message{
				user("p1"),
				summaryNoUsage("s1"),
				user("p2"),
				reply("r2", "2026-10-10T10:01:00Z", 20),
			},
			Parsed: parser.ParseResult{Session: parser.ParsedSession{Agent: parser.AgentForge}},
		}
		res, err := ingest.ReconcileProviderHistory(t.Context(), cand, &ingest.PriorSession{
			Messages:         stored,
			UsageTurnDigests: digests,
		}, ingest.ContentOptions{ArchiveContent: config.ArchiveContentFull, ArchiveSalt: salt})
		require.NoError(t, err)
		assert.Equal(t, 120, totalOutput(res.Candidate.Messages), "surviving reply must not be billed on both blank stub and live full-text row")
		assert.NotEmpty(t, res.UsageTurnAliases)
	})
}
