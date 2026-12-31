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
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			for seed := range uint64(60) {
				random := rand.New(rand.NewPCG(seed, 0))
				var source, archive []db.Message
				policy := tc.policy
				seen := map[string]bool{}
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
						if tc.agent == parser.AgentDeepSeekTUI {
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
						if tc.agent == parser.AgentForge {
							if random.IntN(6) == 0 {
								text = "summary 1"
							}
							source = compactForge(random, source, text)
						} else {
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
						}
						for _, m := range archive {
							require.False(t, m.IsCompactBoundary && m.Content == "", "seed %d step %d: blank summary", seed, step)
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

func TestCompactedArchiveNamesSummaryModels(t *testing.T) {
	t.Parallel()
	named := func(m db.Message, model string) db.Message {
		m.Model = model
		return m
	}
	// The archive froze its first summary before the parser named models.
	archive := []db.Message{
		named(compactionRow("assistant", "one", 10), "m1"), compactionSummary("first", 5),
		named(compactionRow("assistant", "two", 20), "m2"), compactionSummary("second", 0),
	}
	source := []db.Message{
		named(compactionSummary("first", 15), "m1"), named(compactionSummary("second", 20), "m2"),
		named(compactionRow("assistant", "three", 30), "m3"),
	}
	result, err := ingest.ReconcileProviderHistory(t.Context(), ingest.Candidate{
		Session:  db.Session{ID: "one", Agent: string(parser.AgentForge)},
		Messages: source,
		Parsed:   parser.ParseResult{Session: parser.ParsedSession{Agent: parser.AgentForge}},
	}, &ingest.PriorSession{Messages: archive}, ingest.ContentOptions{ArchiveContent: config.ArchiveContentFull})
	require.NoError(t, err)
	var models []string
	output := 0
	for _, m := range result.Candidate.Messages {
		models = append(models, m.Model)
		output += m.OutputTokens
	}
	require.Equal(t, []string{"m1", "m1", "m2", "m2", "m3"}, models)
	require.Equal(t, 65, output)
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

func sameContents(a, b []db.Message) bool {
	return slices.EqualFunc(a, b, func(x, y db.Message) bool {
		return x.Role == y.Role && x.Content == y.Content && x.OutputTokens == y.OutputTokens
	})
}
