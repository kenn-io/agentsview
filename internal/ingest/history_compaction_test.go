package ingest_test

import (
	"fmt"
	"math/rand/v2"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/ingest"
	"go.kenn.io/agentsview/internal/parser"
)

// Conversations with random turns, compactions and syncs. Whatever happens
// between two syncs, the archive keeps every text it has seen, shows everything
// that the source holds, and counts each token once.
func TestCompactedArchiveKeepsEveryTextAndToken(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name         string
		agent        parser.AgentType
		policy       config.ArchiveContent
		switchPolicy bool // to full, halfway
	}{
		{"Forge", parser.AgentForge, config.ArchiveContentFull, false},
		{"Forge usage", parser.AgentForge, config.ArchiveContentUsage, false},
		{"Forge usage to full", parser.AgentForge, config.ArchiveContentUsage, true},
		{"CodeWhale", parser.AgentDeepSeekTUI, config.ArchiveContentFull, false},
		{"Kiro", parser.AgentKiro, config.ArchiveContentFull, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			for seed := range uint64(60) {
				random := rand.New(rand.NewPCG(seed, 0))
				var source, archive []db.Message
				policy := tc.policy
				seen := map[string]bool{}
				seenKiroSummaryTimestamps := map[string]bool{}
				spent, summaries := 0, 0
				for step := range 24 {
					switch n := random.IntN(10); {
					case n < 5: // A turn. Some prompts and replies repeat.
						prompt, answer := fmt.Sprintf("prompt %d.", step), fmt.Sprintf("reply %d.", step)
						if random.IntN(3) == 0 {
							prompt = "continue"
						} else if at := slices.IndexFunc(source, func(m db.Message) bool { return m.IsCompactBoundary }); at >= 0 && random.IntN(6) == 0 {
							prompt = source[at].Content // quotes the summary
						}
						if random.IntN(4) == 0 {
							answer = "Done."
						}
						output := 1 + random.IntN(50)
						if tc.agent == parser.AgentDeepSeekTUI || tc.agent == parser.AgentKiro {
							output = 0
						}
						spent += output
						reply := compactionRow("assistant", answer, output)
						if random.IntN(2) == 0 {
							reply.HasThinking, reply.ThinkingText = true, fmt.Sprintf("reasoning %d.", step)
						}
						source = append(source, compactionRow("user", prompt, 0), reply)
					case n < 7: // A compaction.
						summaries++
						text := fmt.Sprintf("summary %d", summaries)
						switch tc.agent {
						case parser.AgentForge:
							if random.IntN(6) == 0 {
								text = "summary 1"
							}
							source = compactForge(random, source, text)
						case parser.AgentKiro:
							if random.IntN(6) == 0 {
								text = "summary 1"
							}
							source = compactKiro(random, source, text, summaries)
						default:
							source = compactCodeWhale(random, source, text)
						}
					default: // A sync, read twice.
						if tc.switchPolicy && step > 12 {
							policy = config.ArchiveContentFull
						}
						for read := range 2 {
							result, err := ingest.ReconcileProviderHistory(t.Context(), ingest.Candidate{
								Session:  db.Session{ID: "one", Agent: string(tc.agent)},
								Messages: slices.Clone(source),
								Parsed:   parser.ParseResult{Session: parser.ParsedSession{Agent: tc.agent}},
							}, &ingest.PriorSession{Messages: archive}, ingest.ContentOptions{ArchiveContent: policy})
							require.NoError(t, err)
							_, stored := db.ProjectSessionForStoragePolicy(result.Candidate.Session, result.Candidate.Messages, policy)
							require.True(t, read == 0 || sameContents(archive, stored), "seed %d step %d: a second read changed the archive", seed, step)
							archive = stored
						}
						total, texts := 0, map[string]bool{}
						for _, m := range archive {
							total += m.OutputTokens
							texts[m.Content], texts[m.ThinkingText] = true, true
						}
						require.Equal(t, spent, total, "seed %d step %d: tokens", seed, step)
						if policy.UsageOnly() {
							continue
						}
						for _, m := range source {
							seen[m.Content] = true
							if m.ThinkingText != "" {
								seen[m.ThinkingText] = true
							}
							if tc.agent == parser.AgentKiro && m.IsCompactBoundary && m.Timestamp != "" {
								seenKiroSummaryTimestamps[m.Timestamp] = true
							}
						}
						for _, m := range archive {
							require.False(t, m.IsCompactBoundary && m.Content == "", "seed %d step %d: blank summary", seed, step)
						}
						if tc.agent == parser.AgentKiro {
							tsCounts := map[string]int{}
							for _, m := range archive {
								if m.IsCompactBoundary && m.Timestamp != "" {
									tsCounts[m.Timestamp]++
								}
							}
							for ts := range seenKiroSummaryTimestamps {
								require.Equal(t, 1, tsCounts[ts], "seed %d step %d: Kiro summary timestamp %q must survive exactly once", seed, step, ts)
							}
						}
						for text := range seen {
							// CodeWhale can cut the end off a prompt that it keeps.
							require.True(t, texts[text] || texts[text+"."], "seed %d step %d: lost %q", seed, step, text)
						}
					}
				}
			}
		})
	}
}

// A summary adds up many requests and has no model. Its usage counts once, as a
// session total, and only for what the archive has not counted.
func TestForgeSummaryUsageIsSessionTotal(t *testing.T) {
	t.Parallel()
	reply := func(text, model string, output int) db.Message {
		m := compactionRow("assistant", text, output)
		m.Model = model
		return m
	}
	archive := []db.Message{reply("one", "m1", 10), compactionSummary("first", 5), reply("two", "m2", 20)}
	source := []db.Message{
		compactionSummary("first", 15), compactionSummary("second", 300_020), reply("three", "m3", 30),
	}
	candidate := ingest.Candidate{
		Session:  db.Session{ID: "one", Agent: string(parser.AgentForge)},
		Messages: source,
		Parsed:   parser.ParseResult{Session: parser.ParsedSession{Agent: parser.AgentForge}},
	}
	options := ingest.ContentOptions{ArchiveContent: config.ArchiveContentFull}
	result, err := ingest.ReconcileProviderHistory(t.Context(), candidate, &ingest.PriorSession{Messages: archive}, options)
	require.NoError(t, err)
	prepared, err := ingest.FinalizeRows(t.Context(), result.Candidate, options)
	require.NoError(t, err)

	type usage struct {
		model         string
		input, output int
	}
	var got []usage
	for _, event := range prepared.UsageEvents {
		require.Equal(t, "session", event.Source)
		require.Nil(t, event.MessageOrdinal, "the price for one long prompt must not apply")
		got = append(got, usage{event.Model, event.InputTokens, event.OutputTokens})
	}
	// The input of a test row is ten times its output. Over two million tokens
	// are too many for one request, but not for a total.
	require.Equal(t, []usage{{"m2", 50, 5}, {"m3", 3_000_000, 300_000}}, got)
	for _, m := range prepared.Messages {
		require.False(t, m.IsCompactBoundary && m.Model != "", "a summary row must not count as well")
	}
}

// Kiro never stored compaction summaries as user prompts. An archived prompt
// whose text matches a later latest_summary must stay a normal prompt and must
// not cause intervening replies to be discarded.
func TestKiroSummaryMatchingArchivedPromptKeepsInterveningReplies(t *testing.T) {
	t.Parallel()
	archive := []db.Message{
		compactionRow("user", "Recap the plan", 0),
		compactionRow("assistant", "Step one is ready.", 0),
		compactionRow("user", "Run the build", 0),
		compactionRow("assistant", "Build succeeded.", 0),
	}
	summary := compactionSummary("Recap the plan", 0)
	summary.Timestamp = "2026-06-01T10:05:00Z"
	source := []db.Message{
		summary,
		compactionRow("user", "Ship it", 0),
	}
	result, err := ingest.ReconcileProviderHistory(t.Context(), ingest.Candidate{
		Session:  db.Session{ID: "kiro:match-prompt", Agent: string(parser.AgentKiro)},
		Messages: source,
		Parsed:   parser.ParseResult{Session: parser.ParsedSession{Agent: parser.AgentKiro}},
	}, &ingest.PriorSession{Messages: archive}, ingest.ContentOptions{ArchiveContent: config.ArchiveContentFull})
	require.NoError(t, err)
	got := make([]string, len(result.Candidate.Messages))
	for i, m := range result.Candidate.Messages {
		got[i] = m.Content
	}
	require.Equal(t, []string{
		"Recap the plan",
		"Step one is ready.",
		"Run the build",
		"Build succeeded.",
		"Recap the plan",
		"Ship it",
	}, got)
	require.False(t, result.Candidate.Messages[0].IsCompactBoundary)
	require.True(t, result.Candidate.Messages[4].IsCompactBoundary)
}

func TestKiroCompactionUsageOnlyPreservesReplyTimestampsAndUserCount(t *testing.T) {
	t.Parallel()
	reply1 := compactionRow("assistant", "", 0)
	reply1.Timestamp = "2026-06-01T10:00:02Z"
	reply2 := compactionRow("assistant", "", 0)
	reply2.Timestamp = "2026-06-01T10:01:02Z"
	priorStart := "2026-06-01T10:00:01Z"
	priorEnd := "2026-06-01T10:01:02Z"
	prior := &ingest.PriorSession{
		Session: db.Session{
			ID:               "kiro:usage-compact",
			Agent:            string(parser.AgentKiro),
			MessageCount:     4,
			UserMessageCount: 2,
			StartedAt:        &priorStart,
			EndedAt:          &priorEnd,
		},
		Messages: []db.Message{reply1, reply2},
	}

	summary := compactionSummary("Compacted summary", 0)
	summary.Timestamp = "2026-06-01T10:05:00Z"
	opts := ingest.ContentOptions{ArchiveContent: config.ArchiveContentUsage}
	result, err := ingest.ReconcileProviderHistory(t.Context(), ingest.Candidate{
		Session:  db.Session{ID: "kiro:usage-compact", Agent: string(parser.AgentKiro), MessageCount: 1, UserMessageCount: 0},
		Messages: []db.Message{summary},
		Parsed:   parser.ParseResult{Session: parser.ParsedSession{Agent: parser.AgentKiro}},
	}, prior, opts)
	require.NoError(t, err)
	require.Equal(t, ingest.HistoryMerge, result.Action)
	require.Equal(t, 2, result.Candidate.Session.UserMessageCount)
	require.GreaterOrEqual(t, result.Candidate.Session.MessageCount, 4)
	require.Len(t, result.Candidate.Messages, 3)
	require.Equal(t, "2026-06-01T10:00:02Z", result.Candidate.Messages[0].Timestamp)
	require.Equal(t, "2026-06-01T10:01:02Z", result.Candidate.Messages[1].Timestamp)
	require.True(t, result.Candidate.Messages[2].IsCompactBoundary)

	// Second sync with same source must be idempotent.
	_, stored := db.ProjectSessionForStoragePolicy(result.Candidate.Session, result.Candidate.Messages, config.ArchiveContentUsage)
	result2, err := ingest.ReconcileProviderHistory(t.Context(), ingest.Candidate{
		Session:  db.Session{ID: "kiro:usage-compact", Agent: string(parser.AgentKiro), MessageCount: 1, UserMessageCount: 0},
		Messages: []db.Message{summary},
		Parsed:   parser.ParseResult{Session: parser.ParsedSession{Agent: parser.AgentKiro}},
	}, &ingest.PriorSession{Session: result.Candidate.Session, Messages: stored}, opts)
	require.NoError(t, err)
	require.Equal(t, 2, result2.Candidate.Session.UserMessageCount)
	require.Len(t, result2.Candidate.Messages, 3)
	require.Equal(t, "2026-06-01T10:00:02Z", result2.Candidate.Messages[0].Timestamp)
	require.Equal(t, "2026-06-01T10:01:02Z", result2.Candidate.Messages[1].Timestamp)
}

func TestKiroCompactionDoesNotConflateIdenticalTurnsAtDifferentTimestamps(t *testing.T) {
	t.Parallel()
	u1 := compactionRow("user", "Status?", 0)
	u1.Timestamp = "2026-06-01T10:00:01Z"
	a1 := compactionRow("assistant", "OK", 0)
	a1.Timestamp = "2026-06-01T10:00:02Z"

	summary := compactionSummary("Earlier status check", 0)
	summary.Timestamp = "2026-06-01T10:05:00Z"
	u2 := compactionRow("user", "Status?", 0)
	u2.Timestamp = "2026-06-01T10:06:01Z"
	a2 := compactionRow("assistant", "OK", 0)
	a2.Timestamp = "2026-06-01T10:06:02Z"

	result, err := ingest.ReconcileProviderHistory(t.Context(), ingest.Candidate{
		Session:  db.Session{ID: "kiro:repeat-turn", Agent: string(parser.AgentKiro)},
		Messages: []db.Message{summary, u2, a2},
		Parsed:   parser.ParseResult{Session: parser.ParsedSession{Agent: parser.AgentKiro}},
	}, &ingest.PriorSession{Messages: []db.Message{u1, a1}}, ingest.ContentOptions{ArchiveContent: config.ArchiveContentFull})
	require.NoError(t, err)
	require.Len(t, result.Candidate.Messages, 5, "earlier turn at different timestamp must not be erased")
	require.Equal(t, "2026-06-01T10:00:01Z", result.Candidate.Messages[0].Timestamp)
	require.Equal(t, "2026-06-01T10:00:02Z", result.Candidate.Messages[1].Timestamp)
	require.True(t, result.Candidate.Messages[2].IsCompactBoundary)
	require.Equal(t, "2026-06-01T10:06:01Z", result.Candidate.Messages[3].Timestamp)
	require.Equal(t, "2026-06-01T10:06:02Z", result.Candidate.Messages[4].Timestamp)
}

func TestKiroUsageOnlyToFullPolicySwitchPreservesPromptCounts(t *testing.T) {
	t.Parallel()
	reply1 := compactionRow("assistant", "", 0)
	reply1.Timestamp = "2026-06-01T10:00:02Z"
	reply2 := compactionRow("assistant", "", 0)
	reply2.Timestamp = "2026-06-01T10:01:02Z"
	priorStart := "2026-06-01T10:00:01Z"
	priorEnd := "2026-06-01T10:01:02Z"
	prior := &ingest.PriorSession{
		Session: db.Session{
			ID:               "kiro:usage-to-full",
			Agent:            string(parser.AgentKiro),
			MessageCount:     4,
			UserMessageCount: 2,
			StartedAt:        &priorStart,
			EndedAt:          &priorEnd,
		},
		Messages: []db.Message{reply1, reply2},
	}

	summary := compactionSummary("Compacted summary", 0)
	summary.Timestamp = "2026-06-01T10:05:00Z"
	u3 := compactionRow("user", "Follow up", 0)
	u3.Timestamp = "2026-06-01T10:06:01Z"
	a3 := compactionRow("assistant", "Done.", 0)
	a3.Timestamp = "2026-06-01T10:06:02Z"

	opts := ingest.ContentOptions{ArchiveContent: config.ArchiveContentFull}
	result, err := ingest.ReconcileProviderHistory(t.Context(), ingest.Candidate{
		Session:  db.Session{ID: "kiro:usage-to-full", Agent: string(parser.AgentKiro), MessageCount: 3, UserMessageCount: 1},
		Messages: []db.Message{summary, u3, a3},
		Parsed:   parser.ParseResult{Session: parser.ParsedSession{Agent: parser.AgentKiro}},
	}, prior, opts)
	require.NoError(t, err)
	require.Equal(t, ingest.HistoryMerge, result.Action)
	require.True(t, result.Candidate.Parsed.Session.CountsAuthoritative)
	require.Equal(t, 3, result.Candidate.Session.UserMessageCount)
	require.Equal(t, 7, result.Candidate.Session.MessageCount)

	prepared, err := ingest.FinalizeRows(t.Context(), result.Candidate, opts)
	require.NoError(t, err)
	require.Equal(t, 3, prepared.Session.UserMessageCount)
	require.Equal(t, 7, prepared.Session.MessageCount)
}

func TestKiroCompactionUsageOnlyToFullUpgradeDoesNotDuplicateRetainedTurn(t *testing.T) {
	t.Parallel()
	reply1 := compactionRow("assistant", "", 0)
	reply1.Timestamp = "2026-06-01T10:00:02Z"
	reply2 := compactionRow("assistant", "", 0)
	reply2.Timestamp = "2026-06-01T10:01:02Z"
	priorStart := "2026-06-01T10:00:01Z"
	priorEnd := "2026-06-01T10:01:02Z"
	prior := &ingest.PriorSession{
		Session: db.Session{
			ID:               "kiro:usage-to-full-compact",
			Agent:            string(parser.AgentKiro),
			MessageCount:     4,
			UserMessageCount: 2,
			StartedAt:        &priorStart,
			EndedAt:          &priorEnd,
		},
		Messages: []db.Message{reply1, reply2},
	}

	summary := compactionSummary("Compacted summary", 0)
	summary.Timestamp = "2026-06-01T10:05:00Z"
	keptUser := compactionRow("user", "Second question", 0)
	keptUser.Timestamp = "2026-06-01T10:01:01Z"
	keptReply := compactionRow("assistant", "Second answer", 0)
	keptReply.Timestamp = "2026-06-01T10:01:02Z"
	opts := ingest.ContentOptions{ArchiveContent: config.ArchiveContentFull}
	result, err := ingest.ReconcileProviderHistory(t.Context(), ingest.Candidate{
		Session:  db.Session{ID: "kiro:usage-to-full-compact", Agent: string(parser.AgentKiro), MessageCount: 3, UserMessageCount: 1},
		Messages: []db.Message{summary, keptUser, keptReply},
		Parsed:   parser.ParseResult{Session: parser.ParsedSession{Agent: parser.AgentKiro}},
	}, prior, opts)
	require.NoError(t, err)
	require.Equal(t, ingest.HistoryMerge, result.Action)
	// Archived reply1 (10:00:02Z) stays before the summary; archived empty reply2
	// (10:01:02Z) must be replaced by the retained full turn 2, not duplicated.
	require.Len(t, result.Candidate.Messages, 4)
	require.Equal(t, "2026-06-01T10:00:02Z", result.Candidate.Messages[0].Timestamp)
	require.True(t, result.Candidate.Messages[1].IsCompactBoundary)
	require.Equal(t, "Second question", result.Candidate.Messages[2].Content)
	require.Equal(t, "Second answer", result.Candidate.Messages[3].Content)
	require.Equal(t, 2, result.Candidate.Session.UserMessageCount)
}

func TestReconcileCompactionKiroUsageOnlyCountsUntimestampedPostCompactionPrompt(t *testing.T) {
	t.Parallel()
	reply1 := compactionRow("assistant", "", 0)
	reply1.Timestamp = "2026-06-01T10:00:02Z"
	priorStart := "2026-06-01T10:00:01Z"
	priorEnd := "2026-06-01T10:00:02Z"
	prior := &ingest.PriorSession{
		Session: db.Session{
			ID:               "kiro:usage-only-untimestamped-prompt",
			Agent:            string(parser.AgentKiro),
			MessageCount:     2,
			UserMessageCount: 1,
			StartedAt:        &priorStart,
			EndedAt:          &priorEnd,
		},
		Messages: []db.Message{reply1},
	}

	summary := compactionSummary("Compacted summary", 0)
	summary.Timestamp = "2026-06-01T10:05:00Z"
	// Kiro user turns carry no timestamp while assistant replies carry the turn timestamp.
	newPrompt := compactionRow("user", "Follow up after compaction", 0)
	newReply := compactionRow("assistant", "Done.", 0)
	newReply.Timestamp = "2026-06-01T10:06:02Z"

	opts := ingest.ContentOptions{ArchiveContent: config.ArchiveContentUsage}
	cand := ingest.Candidate{
		Session:  db.Session{ID: "kiro:usage-only-untimestamped-prompt", Agent: string(parser.AgentKiro), MessageCount: 3, UserMessageCount: 1},
		Messages: []db.Message{summary, newPrompt, newReply},
		Parsed:   parser.ParseResult{Session: parser.ParsedSession{Agent: parser.AgentKiro}},
	}
	result, err := ingest.ReconcileProviderHistory(t.Context(), cand, prior, opts)
	require.NoError(t, err)
	require.Equal(t, ingest.HistoryMerge, result.Action)
	require.Equal(t, 2, result.Candidate.Session.UserMessageCount, "untimestamped post-compaction Kiro prompt must be counted")
	require.Equal(t, 5, result.Candidate.Session.MessageCount, "prior(2) + summary(1) + newPrompt(1) + newReply(1)")

	// Re-syncing the identical post-compaction transcript must stay idempotent.
	nextPrior := &ingest.PriorSession{
		Session:  result.Candidate.Session,
		Messages: []db.Message{reply1, summary, newReply},
	}
	repeat, err := ingest.ReconcileProviderHistory(t.Context(), cand, nextPrior, opts)
	require.NoError(t, err)
	require.Equal(t, 2, repeat.Candidate.Session.UserMessageCount)
	require.Equal(t, 5, repeat.Candidate.Session.MessageCount)
}

func TestKiroUsageOnlyPromptSpanningCompactionBoundary(t *testing.T) {
	t.Parallel()
	// Archive two turns plus a compaction summary at 10:02:30 with empty
	// post-compaction history, then receive a new turn whose prompt was
	// submitted at 10:02:20 and whose reply arrived at 10:02:45.
	priorStart := "2026-06-01T10:00:00Z"
	priorEnd := "2026-06-01T10:02:30Z"
	r1 := compactionRow("assistant", "", 0)
	r1.Timestamp = "2026-06-01T10:00:05Z"
	r2 := compactionRow("assistant", "", 0)
	r2.Timestamp = "2026-06-01T10:01:05Z"
	summary := compactionSummary("Compacted summary", 0)
	summary.Timestamp = "2026-06-01T10:02:30Z"
	prior := &ingest.PriorSession{
		Session: db.Session{
			ID:               "kiro:usage-only-spanning-prompt",
			Agent:            string(parser.AgentKiro),
			MessageCount:     5,
			UserMessageCount: 2,
			StartedAt:        &priorStart,
			EndedAt:          &priorEnd,
		},
		Messages: []db.Message{r1, r2, summary},
	}

	newPrompt := compactionRow("user", "Submitted before summary", 0)
	newPrompt.Timestamp = "2026-06-01T10:02:20Z"
	newReply := compactionRow("assistant", "Arrived after summary", 0)
	newReply.Timestamp = "2026-06-01T10:02:45Z"
	opts := ingest.ContentOptions{ArchiveContent: config.ArchiveContentUsage}
	cand := ingest.Candidate{
		Session:  db.Session{ID: "kiro:usage-only-spanning-prompt", Agent: string(parser.AgentKiro), MessageCount: 3, UserMessageCount: 1},
		Messages: []db.Message{summary, newPrompt, newReply},
		Parsed:   parser.ParseResult{Session: parser.ParsedSession{Agent: parser.AgentKiro}},
	}
	res, err := ingest.ReconcileProviderHistory(t.Context(), cand, prior, opts)
	require.NoError(t, err)
	require.Equal(t, ingest.HistoryMerge, res.Action)
	require.Equal(t, 3, res.Candidate.Session.UserMessageCount)
	require.Equal(t, 7, res.Candidate.Session.MessageCount)

	// Repeat sync must stay idempotent.
	nextPrior := &ingest.PriorSession{
		Session:  res.Candidate.Session,
		Messages: []db.Message{r1, r2, summary, newReply},
	}
	repeat, err := ingest.ReconcileProviderHistory(t.Context(), cand, nextPrior, opts)
	require.NoError(t, err)
	require.Equal(t, 3, repeat.Candidate.Session.UserMessageCount)
	require.Equal(t, 7, repeat.Candidate.Session.MessageCount)
}

func compactionRow(role, text string, output int) db.Message {
	m := db.Message{Role: role, Content: text}
	if output > 0 {
		m.OutputTokens, m.HasOutputTokens = output, true
		m.TokenUsage = fmt.Appendf(nil, `{"input_tokens":%d,"output_tokens":%d}`, output*10, output)
	}
	return m
}

func compactionSummary(text string, output int) db.Message {
	m := compactionRow("system", text, output)
	m.IsSystem, m.IsCompactBoundary = true, true
	return m
}

// compactForge replaces everything from the first reply behind the last summary
// up to a kept tail, and moves the usage of the removed replies to the summary.
func compactForge(random *rand.Rand, source []db.Message, text string) []db.Message {
	first := 0
	for i, m := range source {
		if m.IsCompactBoundary {
			first = i + 1
		}
	}
	for first < len(source) && source[first].Role != "assistant" {
		first++
	}
	if first == len(source) {
		return source
	}
	tail := first + 1 + random.IntN(len(source)-first)
	output := 0
	for _, m := range source[first:tail] {
		output += m.OutputTokens
	}
	return slices.Concat(source[:first], []db.Message{compactionSummary(text, output)}, source[tail:])
}

// compactCodeWhale keeps some older prompts and a recent tail in front of one
// summary, which takes the place of the earlier one.
func compactCodeWhale(random *rand.Rand, source []db.Message, text string) []db.Message {
	messages := slices.DeleteFunc(slices.Clone(source), func(m db.Message) bool { return m.IsCompactBoundary })
	if len(messages) == 0 {
		return source
	}
	source = messages
	tail := random.IntN(len(source) + 1)
	copies := slices.DeleteFunc(slices.Clone(source[:tail]), func(m db.Message) bool {
		return m.Role != "user" || random.IntN(2) == 0
	})
	if len(copies) > 0 && random.IntN(2) == 0 {
		copies[0].Content = strings.TrimSuffix(copies[0].Content, ".")
	}
	return slices.Concat(copies, source[tail:], []db.Message{compactionSummary(text, 0)})
}

// compactKiro replaces the previous latest_summary with one new summary in
// front of any kept recent tail of history (possibly empty), carrying its
// RequestMetadata timestamp.
func compactKiro(random *rand.Rand, source []db.Message, text string, seq int) []db.Message {
	messages := slices.DeleteFunc(slices.Clone(source), func(m db.Message) bool { return m.IsCompactBoundary })
	if len(messages) == 0 {
		return source
	}
	tail := random.IntN(len(messages) + 1)
	sum := compactionSummary(text, 0)
	sum.Timestamp = fmt.Sprintf("2026-06-01T10:%02d:00Z", seq)
	return slices.Concat([]db.Message{sum}, messages[tail:])
}

func sameContents(a, b []db.Message) bool {
	return slices.EqualFunc(a, b, func(x, y db.Message) bool {
		return x.Role == y.Role && x.Content == y.Content && x.OutputTokens == y.OutputTokens
	})
}
