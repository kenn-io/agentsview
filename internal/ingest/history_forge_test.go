package ingest_test

import (
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/ingest"
	"go.kenn.io/agentsview/internal/parser"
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
			want:  []string{"p1", "a1", "s1", "p2", "a2"}, output: 30,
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
			want:  []string{"p1", "a1", "s1", "p2", "a2", "s2", "p3", "a4"}, output: 100,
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
