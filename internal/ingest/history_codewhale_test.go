package ingest_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/ingest"
	"go.kenn.io/agentsview/internal/parser"
)

func TestReconcileProviderHistoryCodeWhaleCompaction(t *testing.T) {
	t.Parallel()
	user := func(text string) db.Message { return db.Message{Role: "user", Content: text} }
	reply := func(text string) db.Message { return db.Message{Role: "assistant", Content: text} }
	note := func(text string) db.Message {
		return db.Message{Role: "system", Content: text, IsSystem: true, IsCompactBoundary: true}
	}

	for _, tc := range []struct {
		name               string
		prior, fresh, want []db.Message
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
			name:  "new messages that an older version appended by position",
			prior: []db.Message{user("p1"), reply("a1"), user("p2"), reply("a2"), reply("a3"), user("p4")},
			fresh: []db.Message{user("p1"), user("p2"), note("n1"), user("p3"), reply("a3"), user("p4"), reply("a4")},
			want:  []db.Message{user("p1"), reply("a1"), user("p2"), reply("a2"), note("n1"), user("p3"), reply("a3"), user("p4"), reply("a4")},
		},
		{
			name:  "checkpoint that an older version stored as a prompt",
			prior: []db.Message{user("p1"), user("n1\n" + parser.CodeWhaleCheckpointMark), reply("a2")},
			fresh: []db.Message{user("p1"), note("n1"), reply("a2"), user("p3")},
			want:  []db.Message{user("p1"), note("n1"), reply("a2"), user("p3")},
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
				result, err := ingest.ReconcileProviderHistory(t.Context(), candidate, &ingest.PriorSession{Messages: prior}, ingest.ContentOptions{})
				require.NoError(t, err)
				got := make([]db.Message, len(result.Candidate.Messages))
				for i, m := range result.Candidate.Messages {
					got[i] = m
					got[i].Ordinal = 0
				}
				assert.Equal(t, tc.want, got)
				prior = result.Candidate.Messages
			}
		})
	}
}
