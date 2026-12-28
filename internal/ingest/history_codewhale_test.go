package ingest_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/ingest"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parser/deepseektui"
)

func TestReconcileProviderHistoryCodeWhaleCompaction(t *testing.T) {
	t.Parallel()
	user := func(text string) db.Message { return db.Message{Role: "user", Content: text} }
	reply := func(text string) db.Message { return db.Message{Role: "assistant", Content: text} }
	call := func(id, output string) db.Message {
		tc := db.ToolCall{
			ToolUseID:           id,
			ToolName:            "exec_shell",
			Category:            "Bash",
			ResultContent:       output,
			ResultContentLength: len(output),
		}
		if output != "" {
			tc.ResultEvents = []db.ToolResultEvent{{
				ToolUseID:     id,
				Content:       output,
				ContentLength: len(output),
			}}
		}
		return db.Message{
			Role:       "assistant",
			Content:    "[exec_shell]",
			HasToolUse: true,
			ToolCalls:  []db.ToolCall{tc},
		}
	}
	note := func(text string) db.Message {
		return db.Message{Role: "system", Content: text, IsSystem: true, IsCompactBoundary: true}
	}

	for _, tc := range []struct {
		name               string
		prior, fresh, want []db.Message
		wantUserCount      int
	}{
		{
			name:  "no checkpoint keeps the source as it is",
			prior: []db.Message{user("p1"), reply("a1"), user("p2")},
			fresh: []db.Message{user("p1"), reply("other")},
			want:  []db.Message{user("p1"), reply("other")},
		},
		{
			name:  "a repeated prompt that no sync saw",
			prior: []db.Message{user("p1"), reply("a1"), user("continue"), reply("a2")},
			fresh: []db.Message{user("p1"), user("continue"), user("continue"), reply("a3"), note("n1")},
			want:  []db.Message{user("p1"), reply("a1"), user("continue"), reply("a2"), user("continue"), reply("a3"), note("n1")},
		},
		{
			name:  "a later copy moved to the front",
			prior: []db.Message{user("p1"), reply("a1"), user("rules"), user("p2"), reply("a2")},
			fresh: []db.Message{user("rules"), user("p1"), user("p2"), reply("a2"), note("n1"), user("p3")},
			want:  []db.Message{user("p1"), reply("a1"), user("rules"), user("p2"), reply("a2"), note("n1"), user("p3")},
		},
		{
			name:  "a trailing copy moved to the front",
			prior: []db.Message{user("p1"), reply("a1"), user("p2"), reply("a2"), user("rules")},
			fresh: []db.Message{user("rules"), user("p1"), user("p2"), reply("a2"), note("n1"), user("p3")},
			want:  []db.Message{user("p1"), reply("a1"), user("p2"), reply("a2"), user("rules"), note("n1"), user("p3")},
		},
		{
			name:  "moved-to-front prompt inside a short retained tail of a longer archive",
			prior: []db.Message{user("p1"), reply("a1"), user("p2"), reply("a2"), user("p3"), user("rules"), reply("Done.")},
			fresh: []db.Message{user("rules"), user("p3"), reply("Done."), user("p4"), reply("Done."), note("n1"), user("p5")},
			want:  []db.Message{user("p1"), reply("a1"), user("p2"), reply("a2"), user("p3"), user("rules"), reply("Done."), user("p4"), reply("Done."), note("n1"), user("p5")},
		},
		{
			name:  "an archived reply omitted from copies repeats at the same ordinal in older archive",
			prior: []db.Message{user("p1"), reply("a1"), user("p2"), reply("Done.")},
			fresh: []db.Message{user("p1"), note("n1"), user("p3"), reply("Done.")},
			want:  []db.Message{user("p1"), reply("a1"), user("p2"), reply("Done."), note("n1"), user("p3"), reply("Done.")},
		},
		{
			name:  "an archived reply omitted from copies repeats at the same ordinal in current archive",
			prior: []db.Message{user("p1"), reply("a1"), user("p2"), reply("Done.")},
			fresh: []db.Message{user("p1"), note("n1"), user("p3"), reply("Done.")},
			want:  []db.Message{user("p1"), reply("a1"), user("p2"), reply("Done."), note("n1"), user("p3"), reply("Done.")},
		},
		{
			name:  "an archived reply omitted from copies repeats at a later ordinal in older archive",
			prior: []db.Message{user("p1"), reply("a1"), user("p2"), reply("Done.")},
			fresh: []db.Message{user("p1"), note("n1"), user("p3"), reply("a3"), user("p4"), reply("Done.")},
			want:  []db.Message{user("p1"), reply("a1"), user("p2"), reply("Done."), note("n1"), user("p3"), reply("a3"), user("p4"), reply("Done.")},
		},
		{
			name:  "the oldest kept prompt is cut short",
			prior: []db.Message{user("p1 is long"), reply("a1"), user("p2"), reply("a2")},
			fresh: []db.Message{user("p1 is"), user("p2"), reply("a2"), note("n1"), user("p3")},
			want:  []db.Message{user("p1 is long"), reply("a1"), user("p2"), reply("a2"), note("n1"), user("p3")},
		},
		{
			name:  "a repeated turn with other reasoning",
			prior: []db.Message{user("p1"), reply("a1"), user("continue"), {Role: "assistant", Content: "Done.", HasThinking: true, ThinkingText: "one"}},
			fresh: []db.Message{user("continue"), {Role: "assistant", Content: "Done.", HasThinking: true, ThinkingText: "two"}, note("n1")},
			want: []db.Message{
				user("p1"), reply("a1"), user("continue"),
				{Role: "assistant", Content: "Done.", HasThinking: true, ThinkingText: "one"},
				user("continue"),
				{Role: "assistant", Content: "Done.", HasThinking: true, ThinkingText: "two"},
				note("n1"),
			},
		},
		{
			name:  "a new summary with the text of an earlier one",
			prior: []db.Message{user("p1"), reply("a1"), note("n1"), user("p2"), reply("a2"), note("n2"), user("p3"), reply("a3")},
			fresh: []db.Message{user("p3"), reply("a3"), note("n1"), user("p4")},
			want:  []db.Message{user("p1"), reply("a1"), note("n1"), user("p2"), reply("a2"), note("n2"), user("p3"), reply("a3"), note("n1"), user("p4")},
		},
		{
			name:  "an archived reply omitted from copies repeats after a new summary",
			prior: []db.Message{user("p1"), reply("a1"), note("n1"), user("p2"), reply("Done.")},
			fresh: []db.Message{user("p1"), note("n2"), user("p3"), reply("Done.")},
			want:  []db.Message{user("p1"), reply("a1"), note("n1"), user("p2"), reply("Done."), note("n2"), user("p3"), reply("Done.")},
		},
		{
			name:          "earlier prompt repeating after a later matched turn in the same segment",
			prior:         []db.Message{user("p1"), user("continue"), reply("a1"), user("p2"), reply("a2")},
			fresh:         []db.Message{user("p1"), user("p2"), reply("a2"), user("continue"), reply("a3"), note("n1"), user("p3")},
			want:          []db.Message{user("p1"), user("continue"), reply("a1"), user("p2"), reply("a2"), user("continue"), reply("a3"), note("n1"), user("p3")},
			wantUserCount: 5,
		},
		{
			name:          "earlier prompt and reply repeating after an unsynced reply",
			prior:         []db.Message{user("p1"), user("continue"), reply("Done."), user("p2")},
			fresh:         []db.Message{user("p1"), user("p2"), reply("a2"), user("continue"), reply("Done."), note("n1"), user("p3")},
			want:          []db.Message{user("p1"), user("continue"), reply("Done."), user("p2"), user("p2"), reply("a2"), user("continue"), reply("Done."), note("n1"), user("p3")},
			wantUserCount: 6,
		},
		{
			name:          "earlier prompt repeated with new reply when later turns are omitted",
			prior:         []db.Message{user("p1"), user("continue"), reply("a1"), user("p2"), reply("a2")},
			fresh:         []db.Message{user("p1"), user("continue"), reply("a3"), note("n1"), user("p3")},
			want:          []db.Message{user("p1"), user("continue"), reply("a1"), user("p2"), reply("a2"), user("continue"), reply("a3"), note("n1"), user("p3")},
			wantUserCount: 5,
		},
		{
			name:          "successive summaries repeating earlier prompt and reply after matched turn",
			prior:         []db.Message{user("p1"), user("continue"), reply("Done."), note("n1"), user("p2"), reply("a2")},
			fresh:         []db.Message{user("p1"), user("p2"), reply("a2"), user("continue"), reply("Done."), note("n2"), user("p3")},
			want:          []db.Message{user("p1"), user("continue"), reply("Done."), note("n1"), user("p2"), reply("a2"), user("continue"), reply("Done."), note("n2"), user("p3")},
			wantUserCount: 5,
		},
		{
			name:          "successive summaries repeating earlier prompt and reply when current segment is omitted",
			prior:         []db.Message{user("p1"), user("continue"), reply("Done."), note("n1"), user("p2"), reply("a2")},
			fresh:         []db.Message{user("continue"), reply("Done."), note("n2"), user("p3")},
			want:          []db.Message{user("p1"), user("continue"), reply("Done."), note("n1"), user("p2"), reply("a2"), user("continue"), reply("Done."), note("n2"), user("p3")},
			wantUserCount: 5,
		},
		{
			name:          "successive summaries repeating earlier prompt before a new turn when current segment is omitted",
			prior:         []db.Message{user("p1"), user("continue"), reply("a1"), note("n1"), user("p2"), reply("a2")},
			fresh:         []db.Message{user("continue"), user("p3"), reply("a4"), note("n2"), user("p4")},
			want:          []db.Message{user("p1"), user("continue"), reply("a1"), note("n1"), user("p2"), reply("a2"), user("p3"), reply("a4"), note("n2"), user("p4")},
			wantUserCount: 5,
		},
		{
			name:  "checkpoint that an older version stored as a prompt",
			prior: []db.Message{user("p1"), user("n1\n" + deepseektui.CodeWhaleCheckpointMark), reply("a2")},
			fresh: []db.Message{user("p1"), note("n1"), reply("a2"), user("p3")},
			want:  []db.Message{user("p1"), note("n1"), reply("a2"), user("p3")},
		},
		{
			name:          "older archive with prompt checkpoint fills missing tool output and preserves history and undo",
			prior:         []db.Message{user("p1"), reply("a1"), call("dig", ""), user("n1\n" + deepseektui.CodeWhaleCheckpointMark), user("p2"), reply("a2")},
			fresh:         []db.Message{user("p1"), call("dig", "a hole"), note("n1"), user("p2 edited")},
			want:          []db.Message{user("p1"), reply("a1"), call("dig", "a hole"), note("n1"), user("p2 edited")},
			wantUserCount: 2,
		},
		{
			name:          "known checkpoint with only pre-earlier-checkpoint copies stays idempotent",
			prior:         []db.Message{user("p1"), reply("a1"), user("p2"), reply("a2"), note("n1"), user("p3"), reply("a3"), note("n2"), user("p4")},
			fresh:         []db.Message{user("p1"), user("p2"), note("n2"), user("p4"), reply("a4")},
			want:          []db.Message{user("p1"), reply("a1"), user("p2"), reply("a2"), note("n1"), user("p3"), reply("a3"), note("n2"), user("p4"), reply("a4")},
			wantUserCount: 4,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			candidate := ingest.Candidate{
				Messages: tc.fresh,
				Parsed:   parser.ParseResult{Session: parser.ParsedSession{Agent: parser.AgentDeepSeekTUI}},
			}
			prior := tc.prior
			for range 2 { // Reading the same source again must not change the result.
				result, err := ingest.ReconcileProviderHistory(
					t.Context(),
					candidate,
					&ingest.PriorSession{
						Messages: prior,
					},
					ingest.ContentOptions{},
				)
				require.NoError(t, err)
				got := make([]db.Message, len(result.Candidate.Messages))
				for i, m := range result.Candidate.Messages {
					got[i] = m
					got[i].Ordinal = 0
				}
				assert.Equal(t, tc.want, got)
				if tc.wantUserCount > 0 {
					assert.Equal(t, tc.wantUserCount, result.Candidate.Session.UserMessageCount)
				}
				prior = result.Candidate.Messages
			}
		})
	}
}
